/*
 * Copyright 2024 the urpc project
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *      https://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package uhttp

import (
	"bytes"
	"io"
	"math/bits"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/urpc/uio"
	"github.com/urpc/uio/internal/peeraddr"
	"github.com/urpc/uio/internal/readcontrol"
)

type connState int

const (
	stateHead     connState = iota // accumulating the request head
	stateBody                      // waiting for the body to be fully inbound
	stateAsync                     // async handler running; turn streams its body
	stateDeferred                  // deferred response: handler parked it; writes arrive off-turn
)

// httpConn is one connection's HTTP state machine, reused across keep-alive
// requests. It runs entirely on the connection's turns (no goroutine). Once
// the connection closes it goes back to connPool, buffers and header arrays
// included, unless it is retained.
type httpConn struct {
	srv  *Server
	conn uio.Conn

	state          connState
	head           []byte // pooled head accumulation buffer
	pendingDiscard int    // zero-copy request bytes (head, plus inline body if inlineReady) awaiting Discard after ServeHTTP
	inlineBody     []byte // zero-copy body slice aliasing the inbound chunk while ServeHTTP runs
	inlineReady    bool   // true when body is served directly from inlineBody
	// trailerBuf holds an inline chunked body's trailer fields, copied out of
	// inbound so they outlive the read that ends the body.
	trailerBuf []byte
	req        Request
	rw         responseWriter
	respBuf    []byte // pooled response head buffer
	body       bodyReader
	chunks     chunkScan // how far a chunked body's arrival has been walked
	lim        limits
	maxBody    int64
	remote     netip.AddrPort
	key        uint32 // executor shard key, stable for the connection's life
	closed     bool
	lingering  bool        // error reply sent; draining inbound before close (avoid RST)
	idle       atomic.Bool // keep-alive waiting (no request in flight)
	async      *asyncState // non-nil while an async handler runs
	// gate holds async handlers' writes for room; built by the first async
	// dispatch. Atomic: the write observer reads it on any goroutine.
	gate atomic.Pointer[writeGate]
	// ahead holds input while a response is pending and the client pipelines
	// beyond it; built on the first such turn. Atomic: the handler's goroutine
	// and a deferred completer release it.
	ahead atomic.Pointer[readcontrol.Pause]

	lastActive atomic.Int64 // unix nano the connection opened or last ended a response; the idle clock counts from it
	// wakeArmedDue is the wake deadline currently armed on the connection (0:
	// none). scheduleWake arms only when the desired deadline is EARLIER than
	// the one pending, so a busy keep-alive connection arms nothing per
	// request; the earlier timer fires, sees the state not expired, and re-arms
	// itself for the true deadline. All of these run on the connection's
	// turns, so plain fields need no lock.
	wakeArmedDue int64
	headSince    int64 // unix nano a pending head's clock started: the open for the first head, its first byte for later ones (0: none)
	bodySince    int64 // unix nano of the turn that left a body incomplete (0: none)
	// deferDone publishes a deferred response's completion: the handler's
	// resume func stores it and wakes the connection, and the turn that sees
	// it finalizes the response. Atomic: resume runs on any goroutine.
	deferDone atomic.Bool
	// resumeFn caches hc.deferResume on the first Defer call so repeated
	// deferred requests on a keep-alive connection hand out the same closure
	// without allocating a method value per request.
	resumeFn func()

	// wdAt is when the write deadline was last set (0: none), so a fully
	// flushed response (the common case) never touches the timer at all.
	// Atomic: an async handler's writes flush off-turn and report through
	// onBytesWritten there, beside the turn's own bookkeeping. wdMu orders
	// arming against clearing; see noteWriteProgress.
	wdMu sync.Mutex
	wdAt atomic.Int64

	// retained marks state that code outliving the connection may still
	// reach — a Defer resume func, an async handler, the driver of a hijacked
	// or tunneled connection — so its close leaves it to the garbage
	// collector rather than to connPool.
	retained bool

	// prev, next and registered place the connection in its shard of the
	// server's registry while it serves HTTP; see connRegistry.
	prev, next *httpConn
	registered bool

	// Per-turn request/response counts accumulated during onRead and flushed
	// to the local stats stripe once per turn, avoiding per-request atomic
	// updates across pipelined batches.
	turnReqs  uint64
	turnResps uint64

	// selfBox points to the immutable any(hc) header co-allocated in
	// pooledHTTPConn so onOpen publishes userdata without boxing per connection.
	selfBox *any
}

// pooledHTTPConn co-allocates an immutable userdata box alongside httpConn.
// Keeping box outside httpConn ensures recycle()'s struct reset never writes
// to the box, so concurrent readers of Conn.Userdata never race with recycle.
type pooledHTTPConn struct {
	box  any
	conn httpConn
}

// connPool recycles connection state between connections. OnClose is a
// connection's final callback — uio runs nothing of it afterwards, its
// observer's reports included — so the state its close releases is free.
var connPool = sync.Pool{New: func() any {
	p := &pooledHTTPConn{
		conn: httpConn{
			head:    make([]byte, 0, 1024),
			respBuf: make([]byte, 0, 512),
			req:     Request{Header: Header{kv: make([]headerKV, 0, 8)}},
			rw:      responseWriter{header: Header{kv: make([]headerKV, 0, 4)}},
		},
	}
	p.box = &p.conn
	p.conn.selfBox = &p.box
	return &p.conn
}}

// maxPooledBuffer bounds the head and response buffers a recycled connection
// keeps: one that grew past it for a large head goes, so the pool does not
// hold onto its peak.
const maxPooledBuffer = 64 << 10

func connKey(hc *httpConn) uint32 {
	// Mix the heap address with a 64-bit golden-ratio multiplier so allocator
	// size-class alignment spreads evenly across registry and executor shards
	// without a shared atomic counter.
	p := uint64(uintptr(unsafe.Pointer(hc)))
	return uint32(((p >> 6) * 0x9e3779b97f4a7c15) >> 32)
}

func newHTTPConn(srv *Server, c uio.Conn) *httpConn {
	hc := connPool.Get().(*httpConn)
	hc.srv, hc.conn = srv, c
	hc.lim = srv.opts.limits()
	hc.maxBody = srv.opts.maxBodyBytes()
	hc.key = connKey(hc)
	if ap, ok := peeraddr.RemoteAddrPort(c); ok {
		hc.remote = ap
	} else if ta, ok := c.RemoteAddr().(*net.TCPAddr); ok {
		hc.remote = ta.AddrPort()
	}
	// The first head is bounded by the header timeout from the connection's
	// start, so a connection that never sends a byte is cut too. A later
	// head's clock starts with its first byte; the idle clock covers the wait
	// before it (awaitNext), so a timer per request is never needed.
	headerTimeout := hc.srv.opts.headerTimeout()
	idleTimeout := hc.srv.opts.idleTimeout()
	var nowNano int64
	if (headerTimeout <= 0 || headerTimeout >= time.Second) && (idleTimeout <= 0 || idleTimeout >= time.Second) {
		nowNano = coarseNowNano()
	} else {
		nowNano = time.Now().UnixNano()
	}
	hc.headSince = nowNano
	if headerTimeout > 0 {
		due := nowNano + int64(headerTimeout)
		hc.wakeArmedDue = due
		_ = hc.conn.SetWakeDeadline(time.Unix(0, due))
	}
	hc.idle.Store(true)
	hc.lastActive.Store(nowNano)
	return hc
}

// wakeDue is the deadline the connection's wake timer should hold next: the
// header timeout while a head is pending, the body timeout while a body is
// incomplete or an async handler's streamed body stalls, the idle timeout
// otherwise. Zero means no wake deadline applies (closed, lingering, deferred,
// or the timeouts disabled).
func (hc *httpConn) wakeDue() int64 {
	if hc.closed || hc.lingering || hc.state == stateDeferred {
		return 0
	}
	if hc.state == stateAsync {
		return hc.async.bodyDue(hc.srv.opts.bodyTimeout())
	}
	if hc.state == stateHead && hc.headSince != 0 {
		if d := hc.srv.opts.headerTimeout(); d > 0 {
			return hc.headSince + int64(d)
		}
	}
	if hc.state == stateBody {
		if since := hc.bodySince; since != 0 {
			if d := hc.srv.opts.bodyTimeout(); d > 0 {
				return since + int64(d)
			}
		}
	}
	if d := hc.srv.opts.idleTimeout(); d > 0 {
		return hc.lastActive.Load() + int64(d)
	}
	return 0
}

// scheduleWake makes sure the connection holds a wake deadline no later than
// the one its state calls for. An earlier pending deadline is left alone: when
// it fires, onTimer re-evaluates and re-arms for the then-current deadline, so
// the steady state of a busy connection costs no timer work at all.
func (hc *httpConn) scheduleWake() {
	due := hc.wakeDue()
	if due == 0 {
		if hc.wakeArmedDue != 0 {
			hc.wakeArmedDue = 0
			_ = hc.conn.SetWakeDeadline(time.Time{})
		}
		return
	}
	if hc.wakeArmedDue != 0 && hc.wakeArmedDue <= due {
		return
	}
	hc.wakeArmedDue = due
	_ = hc.conn.SetWakeDeadline(time.Unix(0, due))
}

// armLingerWake bounds the drain after an error reply; the lingering state is
// ended only by the timer or the peer's close.
func (hc *httpConn) armLingerWake() {
	due := time.Now().Add(lingerTimeout)
	hc.wakeArmedDue = due.UnixNano()
	_ = hc.conn.SetWakeDeadline(due)
}

// onRead drives the state machine while inbound data is available. Every
// protocol error is answered by replyError (which enters lingering); onRead
// then returns nil so uio does not close the connection out from under the
// lingering drain.
func (hc *httpConn) onRead() error {
	if hc.lingering {
		return hc.linger()
	}
	err := hc.onReadLoop()
	if hc.turnReqs != 0 || hc.turnResps != 0 {
		st := hc.srv.stats.local()
		if hc.turnReqs != 0 {
			st.totalRequests.Add(hc.turnReqs)
			hc.turnReqs = 0
		}
		if hc.turnResps != 0 {
			st.totalResponses.Add(hc.turnResps)
			hc.turnResps = 0
		}
	}
	return err
}

func (hc *httpConn) onReadLoop() error {
	for !hc.closed && !hc.lingering {
		switch hc.state {
		case stateHead:
			if len(hc.head) == 0 && hc.srv.opts.Executor == nil {
				chunk := hc.conn.PeekChunk()
				if len(chunk) == 0 {
					hc.scheduleWake()
					return nil
				}
				// Fast zero-copy single-pass parse when the head starts in a
				// fresh inbound chunk: skips the CRLFCRLF pre-scan and hc.head
				// copy. Bodyless requests, complete fixed-length bodies, and
				// complete single-chunk bodies without trailers all stay
				// zero-copy through ServeHTTP and discard in one call after.
				if hc.deferDone.Load() {
					hc.deferDone.Store(false)
				}
				hc.req.reset(hc.remote)
				consumed, complete, err := tryParseHead(chunk, &hc.req, hc.lim)
				if err != nil {
					hc.handleParseError(err)
					return nil
				}
				if complete {
					hc.headSince = 0
					if hc.req.Method != MethodConnect {
						if !hc.req.hasBody() {
							hc.req.head = chunk[:consumed]
							hc.pendingDiscard = consumed
							hc.turnReqs++
							if err := hc.dispatch(); err != nil {
								return nil
							}
							continue
						}
						if !hc.req.ExpectContinue {
							if !hc.req.Chunked {
								if hc.req.ContentLength <= hc.maxBody && int64(len(chunk)-consumed) >= hc.req.ContentLength {
									total := consumed + int(hc.req.ContentLength)
									hc.req.head = chunk[:consumed]
									hc.pendingDiscard = total
									hc.inlineBody = chunk[consumed:total]
									hc.inlineReady = true
									hc.turnReqs++
									if err := hc.dispatch(); err != nil {
										return nil
									}
									continue
								}
							} else if payload, bodyLen, ok := trySingleChunkNoTrailer(chunk[consumed:], hc.maxBody); ok {
								hc.req.head = chunk[:consumed]
								hc.pendingDiscard = consumed + bodyLen
								hc.inlineBody = payload
								hc.inlineReady = true
								hc.turnReqs++
								if err := hc.dispatch(); err != nil {
									return nil
								}
								continue
							}
						}
					}
					// Split/multi-chunk/trailer/100-continue/CONNECT/oversize:
					// copy the head into owned hc.head and re-parse so Request
					// fields never alias the borrowed inbound chunk across turns.
					hc.head = append(hc.head[:0], chunk[:consumed]...)
					_, _ = hc.conn.Discard(consumed)
					if err := hc.startRequest(); err != nil {
						return nil
					}
					continue
				}
			}
			done, err := hc.accumulateHead()
			if err != nil || !done {
				if err == nil && hc.headSince == 0 && hc.lenHead() > 0 {
					// A head's first bytes start its clock. A turn that
					// brought none leaves the connection to the idle clock.
					if d := hc.srv.opts.headerTimeout(); d >= time.Second {
						hc.headSince = coarseNowNano()
					} else {
						hc.headSince = time.Now().UnixNano()
					}
				}
				hc.scheduleWake() // errored (lingering) or need more head bytes
				return nil
			}
			hc.headSince = 0
			if err := hc.startRequest(); err != nil {
				return nil
			}
		case stateBody:
			ready, err := hc.bodyReady()
			if err != nil || !ready {
				if err == nil && hc.bodySince == 0 {
					if d := hc.srv.opts.bodyTimeout(); d >= time.Second {
						hc.bodySince = coarseNowNano()
					} else {
						hc.bodySince = time.Now().UnixNano()
					}
				}
				hc.scheduleWake() // errored (lingering) or need more body bytes
				return nil
			}
			hc.bodySince = 0
			if err := hc.dispatch(); err != nil {
				return nil
			}
		case stateAsync:
			if err := hc.onAsyncRead(); err != nil {
				return nil
			}
			if hc.state == stateAsync {
				return nil // handler still in flight; wait for the next turn
			}
			if hc.lingering {
				return hc.linger()
			}
			// Finalized to stateHead: loop to parse a pipelined request that
			// is already inbound (otherwise it stalls until the next byte).
		case stateDeferred:
			if !hc.deferDone.Load() {
				// Parked: the resume func wakes the connection. Bytes pipelined
				// behind it wait under the read-ahead bound.
				hc.holdReadAhead(hc.deferDone.Load)
				return nil
			}
			if err := hc.finalizeDeferred(); err != nil {
				return nil
			}
			// Finalized to stateHead: parse a pipelined request already inbound.
		}
	}
	return nil
}

// accumulateHead copies inbound head bytes into hc.head until CRLFCRLF,
// discarding only the head bytes from inbound (body bytes that share a chunk
// stay). It scans each chunk for the terminator before copying, so a large read
// chunk full of pipelined requests is not re-appended per request and a small
// head sharing a big chunk is not spuriously rejected as oversize.
func (hc *httpConn) accumulateHead() (bool, error) {
	for {
		chunk := hc.conn.PeekChunk()
		if len(chunk) == 0 {
			return false, nil
		}
		var n int
		if len(hc.head) == 0 {
			if idx := bytes.Index(chunk, crlf2); idx >= 0 {
				n = idx + 4
			} else {
				n = -1
			}
		} else {
			// The prior head holds no terminator; its last <=3 bytes may
			// complete a CRLFCRLF that spans into this chunk.
			overlap := hc.head
			if len(overlap) > 3 {
				overlap = overlap[len(overlap)-3:]
			}
			n = indexHeadEnd(overlap, chunk)
		}
		if n >= 0 {
			if len(hc.head)+n > hc.lim.maxHeaderBytes {
				hc.replyError(StatusHeaderTooLarge)
				return false, ErrHeaderTooLarge
			}
			hc.head = append(hc.head, chunk[:n]...)
			_, _ = hc.conn.Discard(n)
			return true, nil
		}
		// No terminator yet: accumulate the whole chunk, bounded by the cap.
		if len(hc.head)+len(chunk) > hc.lim.maxHeaderBytes {
			hc.replyError(StatusHeaderTooLarge)
			return false, ErrHeaderTooLarge
		}
		hc.head = append(hc.head, chunk...)
		_, _ = hc.conn.Discard(len(chunk))
	}
}

// indexHeadEnd returns the number of chunk bytes through the first CRLFCRLF in
// overlap+chunk (overlap is the prior head's last <=3 bytes, itself terminator
// free), or -1 when no terminator completes in this chunk.
func indexHeadEnd(overlap, chunk []byte) int {
	for k := 1; k <= 3 && k <= len(overlap); k++ {
		need := 4 - k
		if len(chunk) < need {
			continue
		}
		if bytes.Equal(overlap[len(overlap)-k:], crlf2[:k]) && bytes.Equal(chunk[:need], crlf2[k:]) {
			return need
		}
	}
	if idx := bytes.Index(chunk, crlf2); idx >= 0 {
		return idx + 4
	}
	return -1
}

var crlf2 = []byte("\r\n\r\n")
var respContinue = []byte("HTTP/1.1 100 Continue\r\n\r\n")

func (hc *httpConn) flushPendingDiscard() {
	if hc.pendingDiscard > 0 {
		_, _ = hc.conn.Discard(hc.pendingDiscard)
		hc.pendingDiscard = 0
	}
	if hc.inlineReady {
		hc.inlineReady = false
		hc.inlineBody = nil
		hc.body.inline = nil
		hc.body.done = true
	}
}

// preservePendingHead copies a zero-copy head into hc.head and re-points
// hc.req before discarding the consumed bytes from inbound, so callers that
// inspect r.RawHead() or r.Header after Hijack/SwitchProtocols never read
// recycled inbound memory and any unconsumed bytes after the head stay on the
// socket.
func (hc *httpConn) preservePendingHead() {
	if hc.pendingDiscard == 0 {
		return
	}
	discard := len(hc.req.head)
	if hc.inlineReady {
		if hc.req.Chunked {
			if hc.body.done {
				// Complete single-chunk body already consumed by the handler:
				// discard the framed chunked body bytes too so they do not
				// leak into the hijacked stream.
				discard = hc.pendingDiscard
			}
		} else if hc.body.total > 0 {
			discard += int(hc.body.total)
		}
	}
	// Preserve any ServeMux path parameters bound before Hijack/SwitchProtocols/
	// Defer by recording their byte range inside the old URI.Path and re-basing
	// them onto the reparsed hc.head copy.
	type savedParam struct {
		name  string
		value []byte
		start int // >= 0 when value aliased oldPath[start:end]
		end   int
	}
	var savedParams []savedParam
	if n := hc.req.paramCount(); n > 0 {
		oldPath := hc.req.URI.Path
		base := uintptr(unsafe.Pointer(unsafe.SliceData(oldPath)))
		limit := base + uintptr(len(oldPath))
		savedParams = make([]savedParam, 0, n)
		capture := func(p pathParam) {
			sp := savedParam{name: p.name, value: p.value, start: -1}
			if len(oldPath) > 0 && len(p.value) <= len(oldPath) {
				ptr := uintptr(unsafe.Pointer(unsafe.SliceData(p.value)))
				if ptr >= base && ptr+uintptr(len(p.value)) <= limit {
					sp.start = int(ptr - base)
					sp.end = sp.start + len(p.value)
				}
			}
			savedParams = append(savedParams, sp)
		}
		for i := uint8(0); i < hc.req.nparams; i++ {
			capture(hc.req.params[i])
		}
		for _, p := range hc.req.extraParams {
			capture(p)
		}
	}
	hc.head = append(hc.head[:0], hc.req.head...)
	_, _ = hc.conn.Discard(discard)
	hc.pendingDiscard = 0
	hc.inlineReady = false
	hc.inlineBody = nil
	hc.body.inline = nil
	hc.body.inlineMode = false
	hc.body.done = true
	hc.req.reset(hc.remote)
	_ = parseHead(hc.head, &hc.req, hc.lim)
	hc.req.head = hc.head
	if len(savedParams) > 0 {
		newPath := hc.req.URI.Path
		for _, sp := range savedParams {
			if sp.start >= 0 && sp.end <= len(newPath) {
				hc.req.addPathParam(sp.name, newPath[sp.start:sp.end])
			} else {
				hc.req.addPathParam(sp.name, sp.value)
			}
		}
	}
}

func (hc *httpConn) handleParseError(err error) {
	st := hc.srv.stats.local()
	st.protocolErrors.Add(1)
	status := StatusBadRequest
	switch err {
	case ErrHeaderTooLarge, ErrTooManyHeaders:
		status = StatusHeaderTooLarge
		st.rejected.Add(1)
	case ErrURITooLong:
		status = StatusURITooLong
	case ErrBodyTooLarge:
		status = StatusContentTooLarge
		st.rejected.Add(1)
	case ErrExpectationFailed:
		status = StatusExpectationFailed
	case ErrUnsupported:
		status = StatusNotImplemented
	}
	hc.replyError(status)
}

// startRequest parses the completed head and transitions to body wait or
// dispatch.
func (hc *httpConn) startRequest() error {
	if hc.deferDone.Load() {
		hc.deferDone.Store(false) // a stale completion must not finalize this request
	}
	hc.req.reset(hc.remote)
	if err := parseHead(hc.head, &hc.req, hc.lim); err != nil {
		hc.handleParseError(err)
		return err
	}
	hc.req.head = hc.head // zero-copy raw head for a protocol handoff
	hc.turnReqs++

	// Reject an oversized declared body before acknowledging 100-continue, so a
	// known 413 is not preceded by a wasted 100 Continue.
	if !hc.req.Chunked && hc.req.ContentLength > hc.maxBody {
		hc.srv.stats.local().rejected.Add(1)
		hc.replyError(StatusContentTooLarge)
		return ErrBodyTooLarge
	}

	async := hc.srv.opts.Executor != nil

	// 100-continue (RFC 9110 §10.1.1).
	if hc.req.ExpectContinue && hc.req.hasBody() {
		if async {
			// Async: dispatch now and send 100 lazily on the handler's first
			// body read, so the handler can reject (401/413/417) before the
			// client transmits the body.
			return hc.dispatch()
		}
		// Sync: acknowledge before waiting for the body so the client sends it.
		_, _ = hc.conn.Write(respContinue)
	}

	// An async handler takes a body larger than the stream window as it
	// arrives. A smaller one usually arrives with the head, and waiting for it
	// whole keeps a slow client from holding an executor worker. A chunked body
	// has no declared length, so it always streams from the head.
	if async && (hc.req.Chunked || hc.req.ContentLength > streamWindow) {
		return hc.dispatch()
	}

	if hc.req.Chunked {
		hc.state = stateBody
		hc.chunks = chunkScan{}
		return nil
	}
	if hc.req.ContentLength > 0 {
		hc.state = stateBody
		// When a multi-chunk fixed-length body is already streaming in, pre-size
		// the inbound delivery buffer (adding one 16 KiB record of headroom for
		// layered decoders like utls) so arriving chunks land in place instead
		// of stepping through repeated doubling copies. Guarded by at least
		// 8 KiB of buffered body and 16 KiB of total received request bytes
		// (header + body) so an unbacked Content-Length cannot force
		// pre-allocation while a single 16 KiB TLS plaintext record still
		// qualifies.
		if !async && hc.req.ContentLength > 16<<10 {
			if buffered := hc.conn.InboundBuffered(); buffered >= 8<<10 && buffered+len(hc.head) >= 16<<10 && int64(buffered) < hc.req.ContentLength {
				const maxPreReserve = 256 << 10
				hint := int(min(hc.req.ContentLength, int64(maxPreReserve-16<<10))) + 16<<10
				_ = hc.conn.ReserveInbound(hint)
			}
		}
		return nil
	}
	// No body: dispatch directly.
	return hc.dispatch()
}

// releaseDeadlines clears uhttp's write deadline when a connection is hijacked:
// a sticky write deadline left armed would force-close the hijacked connection
// at WriteTimeout (e.g. a WebSocket dropped after 30s under default options).
// The wake deadline is left alone: the driver may already have armed its own
// (uws heartbeat) by replacing it, and clearing it here would cancel that timer.
// A leftover uhttp wake timer fires at most once into the driver's OnTimer (a
// no-op), since the connection's userdata is now the driver.
func (hc *httpConn) releaseDeadlines() {
	hc.dropWriteDeadline()
}

// armWriteDeadline starts the write deadline unless one stands or nothing is
// queued. It runs in a gated async writer before it waits, since a stalled
// flush may report nothing — a send that finds the socket full, or a blocking
// stdio piece that stalls before completing, reports no bytes. Waiting
// is not progress, so it never pushes a standing deadline back.
// wdMu orders it against clearing; both recheck the queue under it, so the
// deadline follows the queue as it stands, not as a caller last saw it.
func (hc *httpConn) armWriteDeadline() {
	d := hc.srv.opts.writeTimeout()
	if d <= 0 {
		return
	}
	hc.wdMu.Lock()
	if hc.wdAt.Load() == 0 {
		now := time.Now()
		// Publish activeWriteDeadlines and wdAt before rechecking
		// OutboundBuffered: an observer that just drained the queue reads both
		// after updating OutboundBuffered, so either it sees them non-zero and
		// clears under wdMu, or we see 0 and roll back.
		hc.srv.activeWriteDeadlines.Add(1)
		hc.wdAt.Store(now.UnixNano())
		if hc.conn.OutboundBuffered() > 0 {
			_ = hc.conn.SetWriteDeadline(now.Add(d))
		} else {
			hc.wdAt.Store(0)
			hc.srv.activeWriteDeadlines.Add(-1)
		}
	}
	hc.wdMu.Unlock()
}

// holdReadAhead pauses input while a response is pending and the client has
// pipelined more than a head's worth beyond the need bytes the request still
// takes. Those bytes wait for the response; reading them all would let a
// client hold MaxInboundBuffered per connection. done reports the response's
// completion, checked again after the pause: a completion that came first has
// already released it, and a paused turn runs no OnRead to finalize.
func (hc *httpConn) holdReadAhead(done func() bool) {
	if hc.conn.InboundBuffered() <= hc.lim.maxHeaderBytes {
		return
	}
	p := hc.ahead.Load()
	if p == nil {
		p = readcontrol.NewPause(hc.conn)
		hc.ahead.Store(p)
	}
	if hook := testHookReadAhead.Load(); hook != nil {
		(*hook)()
	}
	_ = p.Pause()
	if done() {
		_ = p.Resume()
	}
}

// releaseReadAhead lets input flow again once the response completes. It runs
// before the completion's Wake, on the handler's goroutine or a deferred
// completer's, so the turn that finalizes is not held.
func (hc *httpConn) releaseReadAhead() {
	if p := hc.ahead.Load(); p != nil {
		_ = p.Resume()
	}
}

// testHookReadAhead runs on the turn between finding read-ahead over the bound
// and pausing for it. Tests use it to complete the response inside that gap.
var testHookReadAhead atomic.Pointer[func()]

// armIfQueued starts the write deadline at the end of a turn that left output
// queued. A flush that stalls without sending anything reports nothing, so the
// write observer alone cannot arm it: a handler slower than the socket keeps
// draining the queue between reports, and the piece that finally blocks brings
// no report at all. One queue check per turn, not per write.
func (hc *httpConn) armIfQueued(c uio.Conn) error {
	// A hijacked or closing connection no longer belongs to HTTP: its driver
	// owns the deadlines now (handOver set closed), so leave them alone.
	if hc.closed {
		return nil
	}
	if hc.srv.opts.writeTimeout() <= 0 || hc.wdAt.Load() != 0 || c.OutboundBuffered() == 0 {
		return nil
	}
	// On a native turn, writes produced during OnRead/OnTimer stay corked until
	// the turn flushes; flushing here sends the batch before checking the queue,
	// so a response that drains in one send never arms and immediately cancels
	// the write deadline timer.
	if err := c.Flush(); err != nil {
		return err
	}
	if hc.wdAt.Load() == 0 && c.OutboundBuffered() > 0 {
		hc.armWriteDeadline()
	}
	return nil
}

// noteWriteProgress runs on every report of bytes written while output is
// still queued. WriteTimeout bounds a stall, not the whole flush: progress
// pushes the deadline back, so a client that keeps reading receives a response
// of any length, and one that stops is cut within a timeout of its last byte.
// Re-arming is rate-limited to once per eighth of the timeout — a busy
// connection touches the timer at most eight times per timeout, and each
// stdio SetWriteDeadline allocates a timer.
func (hc *httpConn) noteWriteProgress() {
	d := hc.srv.opts.writeTimeout()
	if d <= 0 {
		return
	}
	now := time.Now()
	if at := hc.wdAt.Load(); at != 0 && now.Sub(time.Unix(0, at)) < d/8 {
		return
	}
	hc.wdMu.Lock()
	if at := hc.wdAt.Load(); at == 0 || now.Sub(time.Unix(0, at)) >= d/8 {
		if at == 0 {
			hc.srv.activeWriteDeadlines.Add(1)
		}
		hc.wdAt.Store(now.UnixNano())
		if hc.conn.OutboundBuffered() > 0 {
			_ = hc.conn.SetWriteDeadline(now.Add(d))
		} else {
			hc.wdAt.Store(0)
			hc.srv.activeWriteDeadlines.Add(-1)
			if at != 0 {
				_ = hc.conn.SetWriteDeadline(time.Time{})
			}
		}
	}
	hc.wdMu.Unlock()
}

// clearWriteDeadline drops the write deadline once the queue has drained.
// armWriteDeadline publishes wdAt before rechecking OutboundBuffered, so a
// draining observer never misses an arming deadline.
func (hc *httpConn) clearWriteDeadline() {
	hc.wdMu.Lock()
	if hc.wdAt.Load() != 0 && hc.conn.OutboundBuffered() == 0 {
		hc.wdAt.Store(0)
		hc.srv.activeWriteDeadlines.Add(-1)
		_ = hc.conn.SetWriteDeadline(time.Time{})
	}
	hc.wdMu.Unlock()
}

// dropWriteDeadline clears the deadline whatever the queue holds: the
// connection is leaving HTTP's hands (hijacked, or closing after its reply).
func (hc *httpConn) dropWriteDeadline() {
	hc.wdMu.Lock()
	if hc.wdAt.Swap(0) != 0 {
		hc.srv.activeWriteDeadlines.Add(-1)
	}
	_ = hc.conn.SetWriteDeadline(time.Time{})
	hc.wdMu.Unlock()
}

// bodyReady reports whether the full body is inbound.
func (hc *httpConn) bodyReady() (bool, error) {
	if hc.req.Chunked {
		n := hc.conn.InboundBuffered()
		if n == 0 {
			return false, nil
		}
		if int64(n) > hc.maxBody {
			hc.srv.stats.local().rejected.Add(1)
			hc.replyError(StatusContentTooLarge)
			return false, ErrBodyTooLarge
		}
		buf := hc.conn.PeekChunk()
		if len(buf) < n {
			// Reserve room in power-of-two steps only when the buffered bytes
			// actually span multiple inbound blocks: a body that already sits
			// contiguously in one chunk needs no Gather allocation or copy.
			room := min(1<<bits.Len(uint(n-1)), int(hc.maxBody)+hc.lim.maxHeaderBytes)
			if err := hc.conn.ReserveInbound(room); err != nil {
				return false, nil // wait for room
			}
			buf = hc.conn.PeekChunk()
		}
		end, done, err := hc.chunks.advance(buf, hc.lim.maxHeaderBytes)
		switch {
		case err == ErrHeaderTooLarge:
			hc.srv.stats.local().rejected.Add(1)
			hc.replyError(StatusHeaderTooLarge)
			return false, err
		case err != nil:
			hc.srv.stats.local().protocolErrors.Add(1)
			hc.replyError(StatusBadRequest)
			return false, err
		case !done:
			return false, nil
		}
		if !validTrailerSection(buf[hc.chunks.trailers:end]) {
			hc.replyError(StatusBadRequest)
			return false, ErrBadRequest
		}
		return true, nil
	}
	if int64(hc.conn.InboundBuffered()) >= hc.req.ContentLength {
		return true, nil
	}
	return false, nil
}

// dispatch runs the handler for a complete request, finishes the response,
// drains any unread body, and resets for keep-alive or closes.
func (hc *httpConn) dispatch() error {
	if hc.idle.Load() {
		hc.idle.Store(false)
	}
	// CONNECT establishes a tunnel rather than a request/response exchange.
	if hc.req.Method == MethodConnect {
		if hc.req.hasBody() {
			hc.replyError(StatusBadRequest) // CONNECT content has no defined semantics
			return ErrBadRequest
		}
		return hc.handleConnect()
	}
	// Async dispatch: run the handler off-turn so it may block (streaming a
	// large body, slow I/O). Chunked requests stay on the sync path (P1).
	if hc.srv.opts.Executor != nil {
		return hc.dispatchAsync()
	}
	// Body reader over inbound (skip initialization for bodyless requests).
	if hc.inlineReady {
		hc.body = bodyReader{
			inline:     hc.inlineBody,
			inlineMode: true,
			done:       len(hc.inlineBody) == 0,
			maxBody:    hc.maxBody,
		}
		hc.req.Body = &hc.body
	} else if hc.req.hasBody() {
		hc.body = bodyReader{
			conn:       hc.conn,
			remaining:  hc.req.ContentLength,
			chunked:    hc.req.Chunked,
			trailer:    &hc.req.Trailer,
			trailerBuf: &hc.trailerBuf,
			maxBody:    hc.maxBody,
		}
		hc.req.Body = &hc.body
	} else {
		hc.req.Body = noBody
	}

	hc.rw.reset(hc.conn, &hc.req, hc.respBuf)
	hc.rw.hc = hc
	hc.rw.asyncDispatch = false

	handler := hc.srv.handler()
	if handler == nil {
		hc.rw.WriteHeader(StatusNotFound)
		_, _ = hc.rw.WriteString("not found\n")
	} else {
		handler.ServeHTTP(&hc.rw, &hc.req)
	}
	// Release zero-copy head bytes now that ServeHTTP has returned and no
	// longer reads Request fields aliasing the inbound chunk.
	hc.flushPendingDiscard()
	if hc.rw.deferred {
		// The response is parked. Its writes arrive from the handler's own
		// completion, so the turn ends here without finishing; the resume
		// func wakes the connection and finalizeDeferred completes it. The
		// write deadline already follows those off-turn flushes.
		hc.state = stateDeferred
		return nil
	}
	finishErr := hc.rw.finish()
	hc.respBuf = hc.rw.buf
	hc.turnResps++

	hijacked := hc.rw.hijacked
	if hijacked {
		hc.handOver()      // the handoff driver owns the connection and its timers
		_ = hc.conn.Wake() // drain bytes buffered after the handoff
		return nil
	}
	// Drain unread body so the next request parses cleanly (bounded).
	drainErr := hc.drainBody()
	closeConn := hc.req.Close || finishErr != nil || drainErr != nil || hc.srv.shuttingDown.Load()
	if closeConn {
		hc.closed = true
		_ = hc.conn.Close()
		return nil
	}
	// Keep-alive: the write deadline bounded the response flush; idle time
	// belongs to the idle wake timer.
	hc.awaitNext()
	return nil
}

// awaitNext resets the connection for its next request once a response has
// ended. The idle clock starts now, so a response that took longer than
// IdleTimeout still leaves the client the whole idle period; the next head's
// clock starts with its first byte.
func (hc *httpConn) awaitNext() {
	hc.state = stateHead
	hc.head = hc.head[:0]
	hc.headSince, hc.bodySince = 0, 0
	hc.req.Trailer.reset()
	if hc.conn.InboundBuffered() > 0 {
		// Pipelined bytes are already waiting: stay non-idle and defer the
		// idle clock/wake update until the pipeline drains.
		return
	}
	if d := hc.srv.opts.idleTimeout(); d >= time.Second {
		hc.lastActive.Store(coarseNowNano())
	} else if d > 0 {
		hc.lastActive.Store(time.Now().UnixNano())
	}
	hc.scheduleWake()
	hc.idle.Store(true)
}

// drainBody consumes any body the handler left unread, bounded by maxBody.
func (hc *httpConn) drainBody() error {
	if !hc.req.hasBody() {
		return nil
	}
	if hc.body.done {
		return nil
	}
	if hc.req.Chunked {
		_, err := io.Copy(io.Discard, &hc.body)
		return err
	}
	// Fixed length: discard the remainder directly.
	rem := hc.body.remaining
	if rem > 0 {
		if rem > hc.maxBody {
			return ErrBodyTooLarge
		}
		_, _ = hc.conn.Discard(int(rem))
		hc.body.remaining = 0
		hc.body.done = true
	}
	return nil
}

// replyError writes a minimal Content-Length error response in a single write
// and closes the connection.
func (hc *httpConn) replyError(status int) {
	reason := statusText(status)
	buf := hc.respBuf[:0]
	buf = append(buf, "HTTP/1.1 "...)
	buf = strconv.AppendInt(buf, int64(status), 10)
	buf = append(buf, ' ')
	buf = append(buf, reason...)
	buf = append(buf, "\r\nConnection: close\r\nContent-Length: "...)
	buf = strconv.AppendInt(buf, int64(len(reason)+1), 10)
	buf = append(buf, "\r\n\r\n"...)
	buf = append(buf, reason...)
	buf = append(buf, '\n')
	_, _ = hc.conn.Write(buf)
	hc.respBuf = buf
	// Linger: half-close so the reply is delivered (FIN after the response),
	// then drain inbound until the peer closes. Closing with unread inbound
	// would RST and the peer would discard the reply it already received.
	_ = hc.conn.CloseWrite()
	hc.lingering = true
	hc.drainInbound()
	if hc.conn.State()&uio.StateReadEnded != 0 {
		hc.finishClose()
	} else {
		hc.armLingerWake()
	}
}

const lingerTimeout = 2 * time.Second

// linger drains inbound after an error reply until the peer closes or the
// linger deadline fires, so the final close does not RST away the reply.
func (hc *httpConn) linger() error {
	hc.drainInbound()
	if hc.conn.State()&uio.StateReadEnded != 0 {
		hc.finishClose()
	}
	return nil
}

func (hc *httpConn) drainInbound() {
	if n := hc.conn.InboundBuffered(); n > 0 {
		_, _ = hc.conn.Discard(n)
	}
}

func (hc *httpConn) finishClose() {
	hc.closed = true
	hc.lingering = false
	_ = hc.conn.Close()
}

// onTimer cuts a stalled head/body/idle phase, or ends a linger. The wake
// deadline is armed once per idle window (scheduleWake), so a firing timer
// first re-checks the state's own deadline: not expired means an earlier
// placeholder fired while the connection stayed busy, and the timer re-arms
// for the true deadline.
func (hc *httpConn) onTimer() error {
	hc.wakeArmedDue = 0
	if hc.closed {
		return nil
	}
	if hc.lingering {
		hc.finishClose()
		return nil
	}
	if hc.state == stateDeferred {
		// The handler parked the response; its timing is bounded by the write
		// deadline, not the inbound-phase wake timer.
		return nil
	}
	due := hc.wakeDue()
	if due == 0 {
		return nil // nothing pending: timeouts disabled or no phase deadline
	}
	if time.Now().UnixNano() < due {
		hc.wakeArmedDue = due
		_ = hc.conn.SetWakeDeadline(time.Unix(0, due))
		return nil
	}
	hc.srv.stats.local().timeouts.Add(1)
	if hc.state == stateAsync {
		// The handler owns the response: its body read fails, and the
		// connection closes once it returns (the body was not read whole).
		hc.failBody(ErrBodyTimeout)
		return nil
	}
	if hc.state == stateHead && hc.lenHead() == 0 {
		// Idle keep-alive expired.
		hc.closed = true
		_ = hc.conn.Close()
		return nil
	}
	hc.replyError(StatusRequestTimeout)
	return nil
}

func (hc *httpConn) lenHead() int { return len(hc.head) }

// recycle returns a closed connection's state to connPool. It keeps what a
// connection otherwise allocates to open — the head and response buffers and
// the header arrays — and drops every reference to the connection itself.
func (hc *httpConn) recycle() {
	head, resp := hc.head[:0], hc.respBuf[:0]
	if cap(head) > maxPooledBuffer {
		head = make([]byte, 0, 1024)
	}
	if cap(resp) > maxPooledBuffer {
		resp = make([]byte, 0, 512)
	}
	header, trailer, respHeader := hc.req.Header, hc.req.Trailer, hc.rw.header
	header.release()
	trailer.release()
	respHeader.release()
	selfBox := hc.selfBox
	*hc = httpConn{
		head:    head,
		respBuf: resp,
		req:     Request{Header: header, Trailer: trailer},
		rw:      responseWriter{header: respHeader},
		selfBox: selfBox,
	}
	connPool.Put(hc)
}

// handOver ends HTTP on a connection a handler hijacked or a CONNECT tunnels:
// the new driver ends the connection from now on, not Shutdown, and may still
// hold the request when it closes, so the state is retained.
func (hc *httpConn) handOver() {
	hc.srv.hasDrivers.Store(true)
	hc.closed = true
	hc.retained = true
	hc.srv.registry.remove(hc)
	hc.releaseDeadlines()
}

func (hc *httpConn) onClose() {
	hc.closed = true
	if hc.turnReqs != 0 || hc.turnResps != 0 {
		st := hc.srv.stats.local()
		if hc.turnReqs != 0 {
			st.totalRequests.Add(hc.turnReqs)
			hc.turnReqs = 0
		}
		if hc.turnResps != 0 {
			st.totalResponses.Add(hc.turnResps)
			hc.turnResps = 0
		}
	}
	if hc.wdAt.Load() != 0 {
		hc.wdMu.Lock()
		if hc.wdAt.Swap(0) != 0 {
			hc.srv.activeWriteDeadlines.Add(-1)
		}
		hc.wdMu.Unlock()
	}
	hc.srv.stats.local().activeConns.Add(-1)
	// Unblock an async handler parked on the body: the turn will not run
	// again, so it would otherwise never be released (a goroutine +
	// window-buffer leak, triggerable by any client that hangs up).
	if a := hc.async; a != nil && a.body != nil {
		a.body.fail(net.ErrClosed)
	}
	if g := hc.gate.Load(); g != nil {
		g.end()
	}
}
