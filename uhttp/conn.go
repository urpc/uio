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
	"context"
	"io"
	"math/bits"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/internal/readcontrol"
	"github.com/urpc/uio/ubridge"
)

type connState int

const (
	stateHead     connState = iota // accumulating the request head
	stateBody                      // waiting for the body to be fully inbound
	stateAsync                     // async handler running; turn streams its body
	stateDeferred                  // deferred response: handler parked it; writes arrive off-turn
)

// asyncState carries one off-turn handler invocation. It owns its own Request
// and responseWriter so the handler goroutine and the connection turn do not
// share them.
type asyncState struct {
	body      *streamBody  // nil for a request without a body
	dec       *chunkStream // nil unless the body is chunked; decodes framing on the turn
	remaining int64        // content-length bytes left to produce
	finished  bool         // body fully produced
	held      bool         // the turn paused reads for a full window; the handler is behind, not the client
	failed    bool         // the body will not arrive whole (timeout, oversize, bad framing); reads held
	broken    bool         // the response did not end cleanly (finish failed); set before done closes
	done      chan struct{}
	req       Request
	rw        responseWriter
	respBuf   []byte
	consumed  atomic.Bool // handler read the whole body (keep-alive is safe)

	// progressAt is the unix nano the body last made progress — bytes
	// produced, or reads resumed after a full window — and the body timeout
	// counts from it. Zero while a 100 Continue is still owed: the client
	// waits for it before sending. Atomic: the handler sends that 100.
	progressAt atomic.Int64
}

// httpConn is one connection's HTTP state machine, reused across keep-alive
// requests. It runs entirely on the connection's turns (no goroutine). Once
// the connection closes it goes back to connPool, buffers and header arrays
// included, unless it is retained.
type httpConn struct {
	srv  *Server
	conn uio.Conn

	state connState
	head  []byte // pooled head accumulation buffer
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
}

// connPool recycles connection state between connections. OnClose is a
// connection's final callback — uio runs nothing of it afterwards, its
// observer's reports included — so the state its close releases is free.
var connPool = sync.Pool{New: func() any {
	return &httpConn{head: make([]byte, 0, 1024), respBuf: make([]byte, 0, 512)}
}}

// maxPooledBuffer bounds the head and response buffers a recycled connection
// keeps: one that grew past it for a large head goes, so the pool does not
// hold onto its peak.
const maxPooledBuffer = 64 << 10

func newHTTPConn(srv *Server, c uio.Conn) *httpConn {
	hc := connPool.Get().(*httpConn)
	hc.srv, hc.conn = srv, c
	hc.lim = srv.opts.limits()
	hc.maxBody = srv.opts.maxBodyBytes()
	hc.key = srv.nextKey.Add(1)
	if ta, ok := c.RemoteAddr().(*net.TCPAddr); ok {
		hc.remote = ta.AddrPort()
	}
	// The first head is bounded by the header timeout from the connection's
	// start, so a connection that never sends a byte is cut too. A later
	// head's clock starts with its first byte; the idle clock covers the wait
	// before it (awaitNext), so a timer per request is never needed.
	now := time.Now()
	hc.headSince = now.UnixNano()
	if d := hc.srv.opts.headerTimeout(); d > 0 {
		due := now.Add(d)
		hc.wakeArmedDue = due.UnixNano()
		_ = hc.conn.SetWakeDeadline(due)
	}
	hc.idle.Store(true)
	hc.lastActive.Store(now.UnixNano())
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
	for !hc.closed && !hc.lingering {
		switch hc.state {
		case stateHead:
			done, err := hc.accumulateHead()
			if err != nil || !done {
				if err == nil && hc.headSince == 0 && hc.lenHead() > 0 {
					// A head's first bytes start its clock. A turn that
					// brought none leaves the connection to the idle clock.
					hc.headSince = time.Now().UnixNano()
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
					hc.bodySince = time.Now().UnixNano()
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
		// The prior head holds no terminator; its last <=3 bytes may complete a
		// CRLFCRLF that spans into this chunk.
		overlap := hc.head
		if len(overlap) > 3 {
			overlap = overlap[len(overlap)-3:]
		}
		if n := indexHeadEnd(overlap, chunk); n >= 0 {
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

// startRequest parses the completed head and transitions to body wait or
// dispatch.
func (hc *httpConn) startRequest() error {
	hc.deferDone.Store(false) // a stale completion must not finalize this request
	// Reuse the Header/Trailer backing arrays across requests (parseHead resets
	// them to [:0]); a fresh Request would drop the capacity and re-allocate.
	hc.req = Request{
		ctx:        context.Background(),
		Header:     hc.req.Header,
		Trailer:    hc.req.Trailer,
		RemoteAddr: hc.remote,
	}
	if err := parseHead(hc.head, &hc.req, hc.lim); err != nil {
		st := hc.srv.stats.stripe(hc.key)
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
		return err
	}
	hc.req.head = hc.head // zero-copy raw head for a protocol handoff
	hc.srv.stats.stripe(hc.key).totalRequests.Add(1)

	// Reject an oversized declared body before acknowledging 100-continue, so a
	// known 413 is not preceded by a wasted 100 Continue.
	if !hc.req.Chunked && hc.req.ContentLength > hc.maxBody {
		hc.srv.stats.stripe(hc.key).rejected.Add(1)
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
		// Publish wdAt before rechecking OutboundBuffered: an observer that just
		// drained the queue reads wdAt after updating OutboundBuffered, so
		// either it sees wdAt != 0 and clears under wdMu, or we see 0 and skip.
		hc.wdAt.Store(now.UnixNano())
		if hc.conn.OutboundBuffered() > 0 {
			_ = hc.conn.SetWriteDeadline(now.Add(d))
		} else {
			hc.wdAt.Store(0)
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
		hc.wdAt.Store(now.UnixNano())
		if hc.conn.OutboundBuffered() > 0 {
			_ = hc.conn.SetWriteDeadline(now.Add(d))
		} else {
			hc.wdAt.Store(0)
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
		_ = hc.conn.SetWriteDeadline(time.Time{})
	}
	hc.wdMu.Unlock()
}

// dropWriteDeadline clears the deadline whatever the queue holds: the
// connection is leaving HTTP's hands (hijacked, or closing after its reply).
func (hc *httpConn) dropWriteDeadline() {
	hc.wdMu.Lock()
	hc.wdAt.Store(0)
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
			hc.srv.stats.stripe(hc.key).rejected.Add(1)
			hc.replyError(StatusContentTooLarge)
			return false, ErrBodyTooLarge
		}
		// Reserve room in power-of-two steps, not exactly what arrived: the
		// gathered block then keeps headroom for many reads, each of which
		// only appends its bytes into it, instead of copying the whole body
		// again on every arrival. A body past the pooled block size is
		// allocated anew only when it crosses a step. The room never exceeds
		// what the body may hold anyway.
		room := min(1<<bits.Len(uint(n-1)), int(hc.maxBody)+hc.lim.maxHeaderBytes)
		if err := hc.conn.ReserveInbound(room); err != nil {
			return false, nil // wait for room
		}
		buf := hc.conn.PeekChunk()
		end, done, err := hc.chunks.advance(buf, hc.lim.maxHeaderBytes)
		switch {
		case err == ErrHeaderTooLarge:
			hc.srv.stats.stripe(hc.key).rejected.Add(1)
			hc.replyError(StatusHeaderTooLarge)
			return false, err
		case err != nil:
			hc.srv.stats.stripe(hc.key).protocolErrors.Add(1)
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
	hc.idle.Store(false)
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
	// Body reader over inbound.
	hc.body = bodyReader{
		conn:       hc.conn,
		remaining:  hc.req.ContentLength,
		chunked:    hc.req.Chunked,
		trailer:    &hc.req.Trailer,
		trailerBuf: &hc.trailerBuf,
		maxBody:    hc.maxBody,
	}
	if hc.req.hasBody() {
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
	if hc.rw.deferred {
		// The response is parked. Its writes arrive from the handler's own
		// completion, so the turn ends here without finishing; the resume
		// func wakes the connection and finalizeDeferred completes it. The
		// write deadline already follows those off-turn flushes.
		hc.state = stateDeferred
		hc.idle.Store(false)
		return nil
	}
	finishErr := hc.rw.finish()
	hc.respBuf = hc.rw.buf
	hc.srv.stats.stripe(hc.key).totalResponses.Add(1)

	// Drain unread body so the next request parses cleanly (bounded).
	drainErr := hc.drainBody()

	hijacked := hc.rw.hijacked
	closeConn := hc.req.Close || hc.rw.req.Close || finishErr != nil || drainErr != nil || hijacked || hc.srv.shuttingDown.Load()

	if hijacked {
		hc.handOver()      // the handoff driver owns the connection and its timers
		_ = hc.conn.Wake() // drain bytes buffered after the handoff
		return nil
	}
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
	hc.lastActive.Store(time.Now().UnixNano())
	hc.scheduleWake()
	// Idle only when no pipelined request is already waiting.
	hc.idle.Store(hc.conn.InboundBuffered() == 0)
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
	hc.srv.stats.stripe(hc.key).timeouts.Add(1)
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
	*hc = httpConn{
		head:    head,
		respBuf: resp,
		req:     Request{Header: header, Trailer: trailer},
		rw:      responseWriter{header: respHeader},
	}
	connPool.Put(hc)
}

// handOver ends HTTP on a connection a handler hijacked or a CONNECT tunnels:
// the new driver ends the connection from now on, not Shutdown, and may still
// hold the request when it closes, so the state is retained.
func (hc *httpConn) handOver() {
	hc.closed = true
	hc.retained = true
	hc.srv.registry.remove(hc)
	hc.releaseDeadlines()
}

func (hc *httpConn) onClose() {
	hc.closed = true
	hc.srv.stats.stripe(hc.key).activeConns.Add(-1)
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

// dispatchAsync runs the handler as a task on the configured Executor; the turn
// streams the request body to it via a bounded window (backpressure) and
// finalizes on done.
func (hc *httpConn) dispatchAsync() error {
	// The handler's task, its body window and its 100-continue reach hc from
	// the Executor, possibly after the connection closed.
	hc.retained = true
	a := &asyncState{
		remaining: hc.req.ContentLength,
		done:      make(chan struct{}),
		req:       hc.req,
		respBuf:   make([]byte, 0, 512),
	}
	hc.async = a
	hc.state = stateAsync
	switch {
	case hc.req.Chunked:
		a.remaining = -1 // length unknown; the decoder finds the end
		a.dec = &chunkStream{max: hc.maxBody, maxTrail: hc.lim.maxHeaderBytes, trailer: &a.req.Trailer}
		a.body = newStreamBody(hc.conn, func() { _ = hc.conn.Wake() })
		if !a.req.ExpectContinue {
			a.progressAt.Store(time.Now().UnixNano())
		}
	case a.remaining == 0:
		a.finished = true // no body, so no window
	default:
		a.body = newStreamBody(hc.conn, func() { _ = hc.conn.Wake() })
		if !a.req.ExpectContinue && int64(hc.conn.InboundBuffered()) < a.remaining {
			// Still arriving: the body timeout counts from here. A body
			// already inbound whole is produced on this turn and needs no
			// clock.
			a.progressAt.Store(time.Now().UnixNano())
		}
	}
	// The inbound-phase (header/body) wake deadline must not fire while the
	// handler runs off-turn: the request head is received, and a stale wake
	// timer firing here would inject a 408 into the response. What remains is
	// the streamed body's own timeout, which fails the handler's read instead.
	hc.wakeArmedDue = 0
	_ = hc.conn.SetWakeDeadline(time.Time{})
	hc.scheduleWake()
	gate := hc.gate.Load()
	if gate == nil {
		gate = newWriteGate(hc.srv.ev.MaxOutboundBuffered, hc.armWriteDeadline)
		hc.gate.Store(gate)
	}
	handler := hc.srv.handler()
	run := func() {
		if a.req.hasBody() {
			ab := &asyncBody{src: a.body, remaining: a.req.ContentLength, consumed: &a.consumed}
			if a.req.ExpectContinue {
				ab.send100 = func() {
					_, _ = hc.conn.Write(respContinue)
					// The client sends from now on: start the body clock,
					// and wake the turn to arm the timeout.
					a.progressAt.Store(time.Now().UnixNano())
					_ = hc.conn.Wake()
				}
			}
			a.req.Body = ab
		} else {
			a.req.Body = noBody
		}
		a.rw.reset(hc.conn, &a.req, a.respBuf)
		a.rw.hc = hc
		a.rw.asyncDispatch = true
		a.rw.gate = gate
		if handler == nil {
			a.rw.WriteHeader(StatusNotFound)
			_, _ = a.rw.WriteString("not found\n")
		} else {
			handler.ServeHTTP(&a.rw, &a.req)
		}
		a.broken = a.rw.finish() != nil
		hc.srv.stats.stripe(hc.key).totalResponses.Add(1)
		// Signal done BEFORE Wake: a turn that runs between Wake and close(done)
		// would otherwise miss the completion and stall until the next byte.
		// Release the window's pause between them: a paused turn runs no
		// OnRead, so the Wake would not reach the finalize.
		close(a.done)
		if a.body != nil {
			a.body.release()
		}
		hc.releaseReadAhead()
		_ = hc.conn.Wake()
	}
	if !hc.srv.opts.Executor.Submit(&handlerTask{run: run, key: hc.key}) {
		// The executor refused the handler: release the async state and answer
		// 503, like uio closing a connection whose turn was refused.
		hc.async = nil
		hc.replyError(StatusServiceUnavailable)
		return ErrUnsupported
	}
	return nil
}

// onAsyncRead runs on the turn while an async handler is in flight: it feeds
// body bytes into the window, holds the connection's reads while the window is
// full, and finalizes once the handler signals done.
func (hc *httpConn) onAsyncRead() error {
	a := hc.async
	if a == nil {
		return nil
	}
	if a.handlerDone() {
		// Nothing reads the window any more: finalize rather than refill it.
		return hc.finalizeAsync()
	}
	if !a.finished && !a.failed {
		if a.held {
			// The handler drained the window and resumed reads: the time the
			// window was full does not count against the client.
			a.held = false
			a.progressAt.Store(time.Now().UnixNano())
		}
		full, progressed := false, false
		if a.dec != nil {
			progressed, full = a.dec.feed(hc.conn, a.body)
		} else {
			for a.remaining > 0 {
				chunk := hc.conn.PeekChunk()
				if len(chunk) == 0 {
					break
				}
				if int64(len(chunk)) > a.remaining {
					chunk = chunk[:a.remaining]
				}
				n, isFull := a.body.produce(chunk)
				if n > 0 {
					_, _ = hc.conn.Discard(n)
					a.remaining -= int64(n)
					progressed = true
				}
				if isFull {
					full = true // leave the rest inbound; the hold stops the socket reads
					break
				}
			}
		}
		if progressed {
			a.progressAt.Store(time.Now().UnixNano())
		}
		ended := a.remaining == 0
		if a.dec != nil {
			ended = a.dec.done
			if a.dec.err != nil {
				hc.failBody(a.dec.err)
			}
		}
		switch {
		case a.failed:
			// failBody held the reads; nothing more to produce.
		case ended:
			a.body.finish()
			a.finished = true
		case full && !a.handlerDone():
			// The handler's release comes after its done: checked here, a
			// release still to come undoes this pause, and one that came
			// already took the intent back, which holdTurn rechecks.
			if hook := testHookAsyncHold.Load(); hook != nil {
				(*hook)()
			}
			a.held = true
			a.body.holdTurn()
		}
	}
	hc.scheduleWake()
	if a.handlerDone() {
		return hc.finalizeAsync()
	}
	// Once the body is delivered, bytes still arriving are pipelined behind the
	// pending response: they wait under the read-ahead bound. While the body is
	// still streaming the turn must keep running to decode it, so the window's
	// own pause is what bounds input then.
	if a.finished {
		hc.holdReadAhead(a.handlerDone)
	}
	return nil
}

// testHookAsyncHold runs on the turn between finding the window full and
// pausing the connection's reads. Tests use it to let the handler drain the
// window inside that gap.
var testHookAsyncHold atomic.Pointer[func()]

// handlerDone reports whether the handler has returned.
func (a *asyncState) handlerDone() bool {
	select {
	case <-a.done:
		return true
	default:
		return false
	}
}

// bodyDue is when a streamed body that stopped arriving times out: timeout
// after its last progress, while it is incomplete and not held for a full
// window — then the handler, not the client, is behind. Zero when nothing is
// pending.
func (a *asyncState) bodyDue(timeout time.Duration) int64 {
	if a == nil || a.finished || a.failed || a.held || timeout <= 0 {
		return 0
	}
	since := a.progressAt.Load()
	if since == 0 {
		return 0 // a 100 Continue is still owed: the client waits for it
	}
	return since + int64(timeout)
}

// failBody ends a streamed body that will not arrive whole — a stall past
// BodyTimeout, an oversize body, malformed framing: the handler's read reports
// err once the bytes already delivered are read, and the connection's reads
// stay paused until the handler returns, as the body will not be read whole.
func (hc *httpConn) failBody(err error) {
	a := hc.async
	a.failed = true
	a.body.fail(err)
	a.body.holdFailed()
}

// finalizeAsync completes an async request after its handler finished.
func (hc *httpConn) finalizeAsync() error {
	a := hc.async
	hc.async = nil
	if a.rw.hijacked {
		hc.handOver()
		_ = hc.conn.Wake() // drain bytes buffered after the handoff
		return nil
	}
	// An unread request body must not be left to be parsed as the next request
	// (request smuggling). Half-close so the response is delivered, then
	// linger-drain inbound until the peer closes, like replyError.
	if a.req.hasBody() && !a.consumed.Load() {
		hc.dropWriteDeadline()
		_ = hc.conn.CloseWrite()
		hc.lingering = true
		hc.drainInbound()
		if hc.conn.State()&uio.StateReadEnded != 0 {
			hc.finishClose()
		} else {
			hc.armLingerWake()
		}
		return nil
	}
	if a.broken || a.req.Close || a.rw.req.Close || hc.srv.shuttingDown.Load() {
		hc.closed = true
		_ = hc.conn.Close()
		return nil
	}
	hc.awaitNext()
	return nil
}

// finalizeDeferred completes a parked response on the connection's turn, once
// the resume func published completion: the handler's writes through the parked
// writer are already queued, so this finishes the response, drains any body it
// left unread, and resets for keep-alive exactly as the sync dispatch tail does.
func (hc *httpConn) finalizeDeferred() error {
	finishErr := hc.rw.finish()
	hc.respBuf = hc.rw.buf
	hc.srv.stats.stripe(hc.key).totalResponses.Add(1)
	drainErr := hc.drainBody()
	if hc.rw.hijacked {
		hc.handOver()
		_ = hc.conn.Wake()
		return nil
	}
	if hc.req.Close || hc.rw.req.Close || finishErr != nil || drainErr != nil || hc.srv.shuttingDown.Load() {
		hc.closed = true
		_ = hc.conn.Close()
		return nil
	}
	hc.awaitNext()
	return nil
}

// deferResume is the resume func Defer hands out: publishing completion and
// waking the connection's turn is the same for every deferred response, and a
// closure per request would allocate on the very path Defer exists to keep
// allocation-free. Safe to call after the connection closed: the wake is
// refused and nothing else runs.
func (hc *httpConn) deferResume() {
	hc.deferDone.Store(true)
	hc.releaseReadAhead()
	_ = hc.conn.Wake()
}

// handleConnect answers a CONNECT request (RFC 9110 §9.3.6): dial the requested
// authority, reply 200, then relay the two legs bidirectionally. The connection
// is hijacked for the tunnel's lifetime (no keep-alive afterwards).
func (hc *httpConn) handleConnect() error {
	dial := hc.srv.opts.ConnectDial
	if dial == nil {
		hc.rw.reset(hc.conn, &hc.req, hc.respBuf)
		hc.rw.hc = hc
		hc.rw.WriteHeader(StatusNotImplemented)
		_, _ = hc.rw.WriteString("CONNECT not supported\n")
		_ = hc.rw.finish()
		hc.closed = true
		_ = hc.conn.Close()
		return nil
	}
	target := string(hc.req.URI.Host)
	if !validConnectAuthority(target) {
		hc.rw.reset(hc.conn, &hc.req, hc.respBuf)
		hc.rw.hc = hc
		hc.rw.asyncDispatch = false
		hc.rw.WriteHeader(StatusBadRequest)
		_, _ = hc.rw.WriteString("invalid CONNECT authority\n")
		_ = hc.rw.finish()
		hc.closed = true
		_ = hc.conn.Close()
		return nil
	}
	conn := hc.conn
	timeout := hc.srv.opts.ConnectTimeout
	hc.handOver() // the tunnel goroutines own the connection
	hc.srv.stats.stripe(hc.key).totalResponses.Add(1)
	go func() {
		ctx := context.Background()
		var cancel context.CancelFunc
		if timeout > 0 {
			ctx, cancel = context.WithTimeout(ctx, timeout)
		}
		targetConn, err := dial(ctx, target)
		if cancel != nil {
			cancel()
		}
		if err != nil {
			_, _ = conn.Write([]byte("HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
			_ = conn.Close()
			return
		}
		if _, err := conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
			_ = targetConn.Close()
			_ = conn.Close()
			return
		}
		closeBoth := func() { _ = targetConn.Close(); _ = conn.Close() }

		// The relay bridge drives both legs through the userdata handler the
		// hijacked connection delegates to: native splice where the platform
		// allows, end-to-end backpressure otherwise. Its observer feeds the
		// idle watchdog.
		var last atomic.Int64
		last.Store(time.Now().UnixNano())
		touch := func() { last.Store(time.Now().UnixNano()) }
		bridge := &ubridge.Bridge{
			Observer: uio.FuncHandler{
				BytesRead:    func(uio.Conn, int) { touch() },
				BytesWritten: func(uio.Conn, int) { touch() },
			},
		}
		if idle := hc.srv.opts.connectIdleTimeout(); idle > 0 {
			go func() {
				t := time.NewTicker(idle / 2)
				defer t.Stop()
				for range t.C {
					if bridge.Stats().ActivePairs == 0 {
						return // the tunnel ended
					}
					if time.Since(time.Unix(0, last.Load())) >= idle {
						closeBoth()
						return
					}
				}
			}()
		}

		targetLeg, err := hc.srv.ev.AdoptContext(context.Background(), targetConn, uio.WithUserdata(bridge))
		if err != nil {
			closeBoth()
			return
		}
		conn.SetUserdata(bridge)
		if err := bridge.Pair(conn, targetLeg); err != nil {
			closeBoth()
		}
	}()
	return nil
}

// validConnectAuthority reports a CONNECT authority-form target: host:port with
// a numeric port and no userinfo (RFC 9112 §3.2.1).
func validConnectAuthority(target string) bool {
	host, port, err := net.SplitHostPort(target)
	if err != nil || host == "" || port == "" {
		return false
	}
	if bytes.IndexByte(s2b(host), '@') >= 0 {
		return false
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return false
		}
	}
	return true
}
