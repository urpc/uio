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
	"crypto/tls"
	"net"
	"net/http"
	"net/netip"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/urpc/uio"
	"github.com/urpc/uio/internal/peeraddr"
	"github.com/urpc/uio/internal/readcontrol"
	"github.com/urpc/uio/internal/writecontrol"
)

// rescueEpoch is the monotonic origin passed to shardpool.Pool.Rescue.
var rescueEpoch = time.Now()

type connState int

const (
	stateHead  connState = iota // accumulating the request head
	stateBody                   // waiting for a small fixed-length body (<= streamWindow) to be fully inbound
	stateAsync                  // async handler running; turn streams its body
)

// httpConn is one connection's HTTP state machine, reused across keep-alive
// requests. Framing and I/O run on the connection's turns while each handler
// invocation runs asynchronously on the server's Executor. Once the connection
// closes and no worker is active, it returns to connPool unless retained by a
// protocol handoff.
type httpConn struct {
	srv      *Server
	conn     uio.Conn
	direct   writecontrol.DirectSender // non-nil on native sockets and single-layer DirectLayerWriter stacks (e.g. utls)
	layered  bool                      // true when conn wraps a layer stack (16 KiB TLS record coalescing)
	useOwned bool                      // true only on plain stdio connections where WriteOwned avoids a copy

	state     connState
	head      []byte // pooled head accumulation buffer
	req       Request
	respBuf   []byte // lazy error-reply buffer (only allocated on replyError)
	lim       limits
	maxBody   int64
	remote    netip.AddrPort
	key       uint32 // executor shard key, stable for the connection's life
	closed        bool
	lingering     bool        // error reply sent; draining inbound before close (avoid RST)
	lingerDrained int         // inbound bytes discarded while lingering
	lingerLimit   int         // byte cap for lingering drain (0 = time-bounded only)
	// Hot completion fields touched together at the end of asyncState.run(),
	// kept contiguous right before asyncBuf to minimize L3 cache misses at
	// 32k+ concurrent connections.
	idle         atomic.Bool  // keep-alive waiting (no request in flight)
	workerActive atomic.Int32 // 1 while an async worker runs asyncBuf.run(), 0 otherwise
	lastActive   atomic.Int64 // unix nano the connection opened or last ended a response
	wakeArmedDue atomic.Int64 // unix nano of the currently armed wake deadline (0: none)
	wdAt         atomic.Int64 // when write deadline was last set (0: none)
	async        *asyncState  // non-nil while an async handler runs
	asyncBuf     asyncState   // embedded reusable asyncState for keep-alive requests
	// gate holds async handlers' writes for room; built by the first async
	// dispatch. Atomic: the write observer reads it on any goroutine.
	gate atomic.Pointer[writeGate]
	// ahead holds input while a response is pending and the client pipelines
	// beyond it; built on the first such turn. Atomic: the handler's goroutine
	// releases it.
	ahead atomic.Pointer[readcontrol.Pause]

	headSince int64 // unix nano a pending head's clock started: the open for the first head, its first byte for later ones (0: none)
	bodySince int64 // unix nano of the turn that left a body incomplete (0: none)

	// wdMu orders arming against clearing wdAt; see noteWriteProgress.
	wdMu sync.Mutex

	// retained marks state that code outliving the connection may still
	// reach — the driver of a hijacked or tunneled connection — so its close
	// leaves it to the garbage collector rather than to connPool. Atomic:
	// Hijack/SwitchProtocols set it from the handler goroutine.
	retained    atomic.Bool
	customWD    atomic.Bool // true while an active handler holds a custom SetWriteDeadline
	poolKeyed   atomic.Bool // true while counted in srv.pool via AddKey
	gateWatched atomic.Bool // true once writecontrol.Watch is bound for layered writeGate wakeups

	// prev, next and registered place the connection in its shard of the
	// server's registry while it serves HTTP; see connRegistry.
	prev, next *httpConn
	registered bool

	// Per-turn request count accumulated during onRead and flushed to the
	// local stats stripe once per turn, avoiding per-request atomic updates.
	turnReqs uint64

	// selfBox points to the immutable any(hc) header co-allocated in
	// pooledHTTPConn so onOpen publishes userdata without boxing per connection.
	selfBox *any

	// tlsState caches the settled TLS ConnectionState when c carries a TLS layer
	// (e.g. utls), resolved once on open; nil for plain connections.
	tlsState *tls.ConnectionState
	// connCtx holds the connection-scoped base context produced by
	// Options.ConnContext once on open; nil when ConnContext is unset.
	connCtx context.Context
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
// observer's reports included — so once workerActive is 0, the state is free.
var connPool = sync.Pool{New: func() any {
	p := &pooledHTTPConn{
		conn: httpConn{
			head: make([]byte, 0, 1024),
			req:  Request{Header: Header{kv: make([]headerKV, 0, 8)}},
			asyncBuf: asyncState{
				respBuf: make([]byte, 0, 512),
				rw:      responseWriter{header: Header{kv: make([]headerKV, 0, 4)}},
			},
		},
	}
	p.box = &p.conn
	p.conn.selfBox = &p.box
	p.conn.asyncBuf.hc = &p.conn
	p.conn.req.async = &p.conn.asyncBuf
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
	hc.direct = writecontrol.DirectSenderOf(c)
	_, hc.layered = c.(interface{ Unwrap() uio.Conn })
	if hc.layered {
		if tl, ok := uio.FindLayer[interface{ State() tls.ConnectionState }](c); ok {
			cs := tl.State()
			hc.tlsState = &cs
		}
	}
	if srv.opts.ConnContext != nil {
		base := context.Background()
		if srv.opts.BaseContext != nil {
			if b := srv.opts.BaseContext(); b != nil {
				base = b
			}
		}
		if cc := srv.opts.ConnContext(base, c); cc != nil {
			hc.connCtx = cc
		} else {
			hc.connCtx = base
		}
	}
	hc.useOwned = hc.direct == nil && !hc.layered
	hc.asyncBuf.rw.hc = hc
	hc.asyncBuf.rw.conn = c
	hc.asyncBuf.rw.req = &hc.req
	hc.asyncBuf.rw.direct = hc.direct
	hc.asyncBuf.rw.layered = hc.layered
	hc.asyncBuf.rw.useOwned = hc.useOwned
	hc.lim = srv.opts.limits()
	hc.maxBody = srv.opts.maxBodyBytes()
	if sk, ok := c.(interface{ ShardKey() uint32 }); ok {
		if k := sk.ShardKey(); k != 0 {
			hc.key = k
		} else {
			hc.key = connKey(hc)
		}
	} else {
		hc.key = connKey(hc)
	}
	if srv.pool != nil {
		srv.pool.AddKey()
		hc.poolKeyed.Store(true)
	}
	if g := hc.gate.Load(); g != nil {
		g.window = gateWindow(srv.ev.MaxOutboundBuffered)
	}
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
	hc.idle.Store(true)
	hc.lastActive.Store(nowNano)
	if headerTimeout > 0 {
		due := nowNano + int64(headerTimeout) + hc.wakeJitter(headerTimeout)
		hc.wakeArmedDue.Store(due)
		_ = hc.conn.SetWakeDeadline(time.Unix(0, due))
	} else if idleTimeout > 0 {
		due := nowNano + int64(idleTimeout) + hc.wakeJitter(idleTimeout)
		hc.wakeArmedDue.Store(due)
		_ = hc.conn.SetWakeDeadline(time.Unix(0, due))
	}
	return hc
}

// wakeJitter spreads multi-second wake deadlines across 128 × 4ms timewheel
// slots (0..508ms) so connections accepted within the same 100ms coarse clock
// tick do not pile into one bucket and contend on the wheel lock when re-arming.
// Sub-5s timeouts receive zero jitter.
func (hc *httpConn) wakeJitter(d time.Duration) int64 {
	if d < 5*time.Second {
		return 0
	}
	return int64(hc.key&0x7F) * int64(4*time.Millisecond)
}

// wakeDue is the deadline the connection's wake timer should hold next: the
// header timeout while a head is pending, the body timeout while a body is
// incomplete or an async handler's streamed body stalls, the idle timeout
// otherwise. Zero means no wake deadline applies (closed, lingering, or the
// timeouts disabled).
func (hc *httpConn) wakeDue() int64 {
	if hc.closed || hc.lingering {
		return 0
	}
	if hc.state == stateAsync {
		return hc.async.bodyDue(hc.srv.opts.bodyTimeout())
	}
	if hc.state == stateHead && hc.headSince != 0 {
		if d := hc.srv.opts.headerTimeout(); d > 0 {
			return hc.headSince + int64(d) + hc.wakeJitter(d)
		}
	}
	if hc.state == stateBody {
		if since := hc.bodySince; since != 0 {
			if d := hc.srv.opts.bodyTimeout(); d > 0 {
				return since + int64(d) + hc.wakeJitter(d)
			}
		}
	}
	if d := hc.srv.opts.idleTimeout(); d > 0 {
		return hc.lastActive.Load() + int64(d) + hc.wakeJitter(d)
	}
	return 0
}

// scheduleWake makes sure the connection holds a wake deadline no later than
// the one its state calls for. An earlier pending deadline is left alone: when
// it fires, onTimer re-evaluates and re-arms for the then-current deadline, so
// the steady state of a busy connection costs no timer work at all.
func (hc *httpConn) scheduleWake() {
	due := hc.wakeDue()
	armed := hc.wakeArmedDue.Load()
	if due == 0 {
		if armed != 0 {
			hc.wakeArmedDue.Store(0)
			_ = hc.conn.SetWakeDeadline(time.Time{})
		}
		return
	}
	if armed != 0 && armed <= due {
		return
	}
	hc.wakeArmedDue.Store(due)
	_ = hc.conn.SetWakeDeadline(time.Unix(0, due))
}

// armLingerWake bounds the drain after an error reply; the lingering state is
// ended only by the timer or the peer's close.
func (hc *httpConn) armLingerWake() {
	due := time.Now().Add(lingerTimeout)
	hc.wakeArmedDue.Store(due.UnixNano())
	_ = hc.conn.SetWakeDeadline(due)
}

// onRead drives the state machine while inbound data is available. Every
// protocol error is answered by replyError (which enters lingering); onRead
// then returns nil so uio does not close the connection out from under the
// lingering drain.
func (hc *httpConn) onRead() error {
	if hc.closed || hc.retained.Load() {
		return nil
	}
	if hc.lingering {
		return hc.linger()
	}
	err := hc.onReadLoop()
	if n := hc.turnReqs; n != 0 {
		total := hc.srv.stats.local().totalRequests.Add(n)
		hc.turnReqs = 0
		if (total-n)>>8 != total>>8 && hc.srv.pool != nil {
			if hc.srv.pool.Rescue(int64(time.Since(rescueEpoch))) {
				runtime.Gosched()
			}
		}
	}
	return err
}

func (hc *httpConn) onReadLoop() error {
	for !hc.closed && !hc.lingering {
		switch hc.state {
		case stateHead:
			if len(hc.head) == 0 {
				chunk := hc.conn.PeekChunk()
				if len(chunk) == 0 {
					hc.scheduleWake()
					return nil
				}
				if len(chunk) <= min(2048, hc.lim.maxHeaderBytes) {
					// Single-pass owned parse when the inbound chunk is small:
					// copies once into hc.head and parses in one scan, avoiding
					// the CRLFCRLF pre-scan + second parse pass.
					hc.head = append(hc.head[:0], chunk...)
					hc.req.reset(hc.remote)
					consumed, complete, err := tryParseHead(hc.head, &hc.req, hc.lim)
					if err != nil {
						hc.head = hc.head[:0]
						hc.handleParseError(err)
						return nil
					}
					if complete {
						hc.head = hc.head[:consumed]
						_, _ = hc.conn.Discard(consumed)
						hc.headSince = 0
						if err := hc.finishStartRequest(); err != nil {
							return nil
						}
						continue
					}
					// Incomplete head: discard the bytes now owned in hc.head and
					// let accumulateHead gather the rest on future reads.
					_, _ = hc.conn.Discard(len(chunk))
				}
			}
			done, err := hc.accumulateHead()
			if err != nil || !done {
				if err == nil && hc.headSince == 0 && hc.lenHead() > 0 {
					// A head's first bytes start its clock. A turn that
					// brought none leaves the connection to the idle clock.
					hc.headSince = nowNanoFor(hc.srv.opts.headerTimeout())
				}
				hc.scheduleWake() // errored (lingering) or need more head bytes
				return nil
			}
			hc.headSince = 0
			if err := hc.startRequest(); err != nil {
				return nil
			}
		case stateBody:
			if !hc.bodyReady() {
				if hc.bodySince == 0 {
					hc.bodySince = nowNanoFor(hc.srv.opts.bodyTimeout())
				}
				hc.scheduleWake() // need more body bytes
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
	case ErrHTTPVersionNotSupported:
		status = StatusHTTPVersionNotSup
	}
	hc.replyError(status)
}

// startRequest parses the completed head and transitions to body wait or
// dispatch.
func (hc *httpConn) startRequest() error {
	hc.req.reset(hc.remote)
	if err := parseHead(hc.head, &hc.req, hc.lim); err != nil {
		hc.handleParseError(err)
		return err
	}
	return hc.finishStartRequest()
}

func (hc *httpConn) finishStartRequest() error {
	hc.req.head = hc.head // zero-copy raw head for a protocol handoff
	hc.turnReqs++

	// Reject an oversized declared body before acknowledging 100-continue, so a
	// known 413 is not preceded by a wasted 100 Continue.
	if !hc.req.Chunked && hc.req.ContentLength > hc.maxBody {
		hc.srv.stats.local().rejected.Add(1)
		hc.replyError(StatusContentTooLarge)
		return ErrBodyTooLarge
	}

	// 100-continue (RFC 9110 §10.1.1): dispatch now and send 100 lazily on the
	// handler's first body read, so the handler can reject (401/413/417) before
	// the client transmits the body.
	if hc.req.ExpectContinue && hc.req.hasBody() {
		return hc.dispatch()
	}

	// Stream bodies larger than the stream window and all chunked bodies from
	// the head. Smaller fixed-length bodies usually arrive with the head, and
	// waiting for them whole keeps a slow client from holding an executor worker.
	if hc.req.Chunked || hc.req.ContentLength > streamWindow {
		return hc.dispatch()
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
	if hc.retained.Load() || hc.customWD.Load() {
		hc.wdMu.Unlock()
		return
	}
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
// before the completion's Wake on the handler's goroutine, so the turn that
// finalizes is not held.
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
	// owns the deadlines now (Hijack/SwitchProtocols set retained; handOver sets
	// closed), so leave them alone.
	if hc.closed || hc.retained.Load() || hc.customWD.Load() {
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
	if hc.retained.Load() || hc.customWD.Load() {
		hc.wdMu.Unlock()
		return
	}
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
	if !hc.customWD.Load() && hc.wdAt.Load() != 0 && hc.conn.OutboundBuffered() == 0 {
		hc.wdAt.Store(0)
		hc.srv.activeWriteDeadlines.Add(-1)
		_ = hc.conn.SetWriteDeadline(time.Time{})
	}
	hc.wdMu.Unlock()
}

func (hc *httpConn) setCustomWriteDeadline(deadline time.Time) error {
	hc.wdMu.Lock()
	defer hc.wdMu.Unlock()
	if hc.retained.Load() {
		return http.ErrNotSupported
	}
	if hc.wdAt.Swap(0) != 0 {
		hc.srv.activeWriteDeadlines.Add(-1)
	}
	// Keep Server.WriteTimeout suppressed for the remainder of this request
	// even when deadline is zero (the standard net/http pattern to disable
	// WriteTimeout for SSE/streaming). clearCustomWriteDeadline restores it at
	// finish().
	hc.customWD.Store(true)
	return hc.conn.SetWriteDeadline(deadline)
}

func (hc *httpConn) clearCustomWriteDeadline() {
	hc.wdMu.Lock()
	defer hc.wdMu.Unlock()
	if hc.retained.Load() {
		return
	}
	hc.customWD.Store(false)
	if hc.wdAt.Swap(0) != 0 {
		hc.srv.activeWriteDeadlines.Add(-1)
	}
	_ = hc.conn.SetWriteDeadline(time.Time{})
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

// bodyReady reports whether a small fixed-length body (<= streamWindow) is
// fully inbound.
func (hc *httpConn) bodyReady() bool {
	return int64(hc.conn.InboundBuffered()) >= hc.req.ContentLength
}

// dispatch hands a ready request to handleConnect (for CONNECT) or the server's
// Executor via dispatchAsync.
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
	return hc.dispatchAsync()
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
	if d := hc.srv.opts.idleTimeout(); d > 0 {
		hc.lastActive.Store(nowNanoFor(d))
	}
	hc.scheduleWake()
	hc.idle.Store(true)
	if hc.srv.shuttingDown.Load() {
		// Dekker check paired with Shutdown's registry.idle() scan: if Shutdown
		// ran before idle became true, close immediately rather than stalling
		// until IdleTimeout.
		hc.idle.Store(false)
		_ = hc.conn.Close()
	}
}

// replyError writes a minimal Content-Length error response in a single write
// and closes the connection.
func (hc *httpConn) replyError(status int) {
	hc.replyErrorBody(status, "")
}

func (hc *httpConn) replyErrorBody(status int, body string) {
	reason := statusText(status)
	buf := hc.respBuf[:0]
	buf = append(buf, "HTTP/1.1 "...)
	buf = strconv.AppendInt(buf, int64(status), 10)
	buf = append(buf, ' ')
	buf = append(buf, reason...)
	buf = append(buf, "\r\nConnection: close\r\nContent-Length: "...)
	if body == "" {
		buf = strconv.AppendInt(buf, int64(len(reason)+1), 10)
		buf = append(buf, "\r\n\r\n"...)
		buf = append(buf, reason...)
		buf = append(buf, '\n')
	} else {
		buf = strconv.AppendInt(buf, int64(len(body)), 10)
		buf = append(buf, "\r\n\r\n"...)
		buf = append(buf, body...)
	}
	_, _ = hc.conn.Write(buf)
	hc.respBuf = buf
	// Linger: half-close so the reply is delivered (FIN after the response),
	// then drain inbound until the peer closes. Closing with unread inbound
	// would RST and the peer would discard the reply it already received.
	// Protocol/limit rejections also cap the drained byte budget so a flooding
	// peer cannot keep the server draining for the full lingerTimeout.
	hc.beginLinger(maxErrorLingerBytes)
}

const (
	lingerTimeout       = 2 * time.Second
	maxErrorLingerBytes = 256 << 10 // cap lingering drain after protocol/limit errors
)

func (hc *httpConn) beginLinger(maxBytes int) {
	_ = hc.conn.CloseWrite()
	hc.lingering = true
	hc.lingerDrained = 0
	hc.lingerLimit = maxBytes
	hc.drainInbound()
	if hc.conn.State()&uio.StateReadEnded != 0 || (hc.lingerLimit > 0 && hc.lingerDrained >= hc.lingerLimit) {
		hc.finishClose()
	} else {
		hc.armLingerWake()
	}
}

// linger drains inbound after an error reply until the peer closes, the
// drained byte budget (if any) is exhausted, or the linger deadline fires,
// so the final close does not RST away the reply for well-behaved clients.
func (hc *httpConn) linger() error {
	hc.drainInbound()
	if hc.conn.State()&uio.StateReadEnded != 0 || (hc.lingerLimit > 0 && hc.lingerDrained >= hc.lingerLimit) {
		hc.finishClose()
	}
	return nil
}

func (hc *httpConn) drainInbound() {
	if n := hc.conn.InboundBuffered(); n > 0 {
		hc.lingerDrained += n
		_, _ = hc.conn.Discard(n)
	}
}

func (hc *httpConn) finishClose() {
	hc.closed = true
	hc.lingering = false
	// Pause inbound reads while the graceful close drains any queued error
	// reply, so a flooding peer cannot keep pumping bytes through native
	// readRound or stdio readLoop before the socket closes.
	_ = readcontrol.NewPause(hc.conn).Pause()
	_ = hc.conn.Close()
}

// onTimer cuts a stalled head/body/idle phase, or ends a linger. The wake
// deadline is armed once per idle window (scheduleWake), so a firing timer
// first re-checks the state's own deadline: not expired means an earlier
// placeholder fired while the connection stayed busy, and the timer re-arms
// for the true deadline.
func (hc *httpConn) onTimer() error {
	hc.wakeArmedDue.Store(0)
	if hc.closed || hc.retained.Load() {
		return nil
	}
	if hc.lingering {
		hc.finishClose()
		return nil
	}
	if hc.state == stateAsync && hc.async != nil && hc.async.handlerDone() {
		// An idle async request skipped Wake() on completion; finalize it here
		// before evaluating IdleTimeout against hc.lastActive.
		if err := hc.finalizeAsync(); err != nil || hc.closed || hc.lingering {
			return err
		}
	}
	due := hc.wakeDue()
	if due == 0 {
		return nil // nothing pending: timeouts disabled or no phase deadline
	}
	if time.Now().UnixNano() < due {
		hc.scheduleWake()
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
	head := hc.head[:0]
	if cap(head) > maxPooledBuffer {
		head = make([]byte, 0, 1024)
	}
	var errResp []byte
	if cap(hc.respBuf) > 0 && cap(hc.respBuf) <= maxPooledBuffer {
		errResp = hc.respBuf[:0]
	}
	header, trailer := hc.req.Header, hc.req.Trailer
	header.release()
	trailer.release()
	hc.asyncBuf.rw.releaseOwned()
	resp := hc.asyncBuf.respBuf[:0]
	if cap(resp) > maxPooledBuffer {
		resp = make([]byte, 0, 512)
	}
	respHeader := hc.asyncBuf.rw.header
	respHeader.release()
	smallBody := hc.asyncBuf.smallBody[:0]
	if cap(smallBody) > maxPooledBuffer {
		smallBody = nil
	}
	gate := hc.gate.Load()
	if gate != nil {
		select {
		case <-gate.kick:
		default:
		}
	}
	selfBox := hc.selfBox
	*hc = httpConn{
		head:    head,
		respBuf: errResp,
		req:     Request{Header: header, Trailer: trailer, async: &hc.asyncBuf},
		asyncBuf: asyncState{
			hc:        hc,
			respBuf:   resp,
			rw:        responseWriter{header: respHeader},
			smallBody: smallBody,
		},
		selfBox: selfBox,
	}
	if gate != nil {
		hc.gate.Store(gate)
	}
	connPool.Put(hc)
}

func (hc *httpConn) releasePoolKey() {
	if hc.srv != nil && hc.srv.pool != nil && hc.poolKeyed.CompareAndSwap(true, false) {
		hc.srv.pool.RemoveKey()
	}
}

// detachForHandoff detaches hc from HTTP ownership before handing the raw
// uio.Conn to another protocol driver (Hijack, SwitchProtocols, or CONNECT):
// mark retained so recycle leaves hc to GC, flag hasDrivers for Shutdown,
// remove from Shutdown's HTTP registry, release the executor pool key, and
// clear any sticky HTTP write deadline. Safe to call off-turn from a handler
// goroutine (does not touch turn-only fields such as hc.closed).
func (hc *httpConn) detachForHandoff() {
	hc.retained.Store(true)
	hc.srv.hasDrivers.Store(true)
	hc.srv.registry.remove(hc)
	hc.releasePoolKey()
	hc.releaseDeadlines()
}

// handOver ends HTTP on a connection from its own turn (CONNECT tunneling):
// marks the HTTP state closed and detaches ownership for the tunnel driver.
func (hc *httpConn) handOver() {
	hc.closed = true
	hc.detachForHandoff()
}

// onClose runs on the connection's final turn and reports whether hc is free to
// return to connPool (not retained by a handoff and no async worker active).
func (hc *httpConn) onClose() bool {
	hc.closed = true
	hc.releasePoolKey()
	if hc.turnReqs != 0 {
		hc.srv.stats.local().totalRequests.Add(hc.turnReqs)
		hc.turnReqs = 0
	}
	if hc.wdAt.Load() != 0 {
		hc.wdMu.Lock()
		if hc.wdAt.Swap(0) != 0 {
			hc.srv.activeWriteDeadlines.Add(-1)
		}
		hc.wdMu.Unlock()
	}
	hc.srv.stats.local().activeConns.Add(-1)
	// Read workerActive once: if a worker is still running, unblock it and
	// leave hc to GC; if 0, no worker can ever touch hc or its writeGate again,
	// so gate.done stays open and both hc and gate can be safely recycled.
	busy := hc.workerActive.Load() != 0
	if busy {
		if prev := hc.asyncBuf.reqCtx.Swap(closedReqCtx); prev != nil && prev != closedReqCtx {
			prev.cancel()
		}
		if a := hc.async; a != nil && a.body != nil {
			a.body.fail(net.ErrClosed)
		}
		if g := hc.gate.Load(); g != nil {
			g.end()
		}
	}
	return !hc.retained.Load() && !busy
}
