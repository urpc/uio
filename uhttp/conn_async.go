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
	"log"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/internal/readcontrol"
)

const (
	asyncRunning  uint32 = iota // handler running; turn has not seen pipelined inbound bytes
	asyncNeedWake               // turn saw pipelined bytes or streaming body; worker must Wake()
	asyncDone                   // handler finished; turn may finalize and reuse asyncState
)

// asyncState carries one off-turn handler invocation and is embedded in
// httpConn for reuse across sequential keep-alive requests. While stateAsync
// is active, the connection turn leaves hc.req alone (except appending chunked
// trailers before finishing the body stream), so the handler reads &hc.req
// directly without copying Request per request.
type asyncState struct {
	// Hot per-request fields packed into the first two cache lines so
	// asyncState.run() touches minimal lines at 32k+ concurrent connections.
	hc           *httpConn   // owning connection (immutable after allocation)
	handler      Handler
	body         *streamBody // nil unless streaming a body through the window
	gate         *writeGate
	bodyBuf      *uio.Buffer // optional detached pooled inbound buffer backing bodyView
	reqCtx       atomic.Pointer[reqContext]
	phase        atomic.Uint32
	key          uint32 // executor shard key
	hasSmallBody bool
	broken       bool // the response did not end cleanly (finish failed); set before phase becomes asyncDone
	finished     bool // body fully produced (or no/inline body)
	held         bool // the turn paused reads for a full window; the handler is behind, not the client
	failed       bool // the body will not arrive whole (timeout, oversize, bad framing); reads held
	consumed     atomic.Bool
	respBuf      []byte

	// Cold / streaming-body / large embedded state.
	dec        *chunkStream // nil unless the body is chunked; decodes framing on the turn
	remaining  int64        // content-length bytes left to produce
	progressAt atomic.Int64 // unix nano body last made progress (or 0 while 100-continue owed)
	smallBody  []byte       // reusable buffer for complete fixed-length bodies <= streamWindow
	bodyView   []byte       // active slice handed to smallReader (smallBody or bodyBuf view)
	smallReader bytes.Reader
	rw         responseWriter
}

func (a *asyncState) requestContext() context.Context {
	if rc := a.reqCtx.Load(); rc != nil {
		if rc == closedReqCtx {
			return a.closedBaseContext()
		}
		return rc
	}
	parent := a.parentBaseContext()
	fresh := &reqContext{parent: parent}
	if a.reqCtx.CompareAndSwap(nil, fresh) {
		fresh.attachParentCancel()
		return fresh
	}
	if rc := a.reqCtx.Load(); rc != nil {
		if rc == closedReqCtx {
			return a.closedBaseContext()
		}
		return rc
	}
	return a.closedBaseContext()
}

func (a *asyncState) parentBaseContext() context.Context {
	if cc := a.hc.connCtx; cc != nil {
		return cc
	}
	if fn := a.hc.srv.opts.BaseContext; fn != nil {
		return fn()
	}
	return nil
}

//go:noinline
func (a *asyncState) closedBaseContext() context.Context {
	parent := a.parentBaseContext()
	if parent == nil {
		return closedReqCtx
	}
	c := &reqContext{parent: parent, done: closedCtxChan}
	cause := parent.Err()
	if cause == nil {
		cause = context.Canceled
	}
	c.err.Store(&cause)
	return c
}

func (a *asyncState) cancelReqCtx() {
	if rc := a.reqCtx.Load(); rc != nil && rc != closedReqCtx {
		if prev := a.reqCtx.Swap(nil); prev != nil && prev != closedReqCtx {
			prev.cancel()
		}
	}
}

func (a *asyncState) RunTask()         { a.run() }
func (a *asyncState) ShardKey() uint32 { return a.key }

func (a *asyncState) recoverRun(finished *bool) {
	if *finished {
		return
	}
	a.abortRun(recover())
}

//go:noinline
func (a *asyncState) abortRun(recovered any) {
	// Per-request panic isolation (matching net/http): log stack trace unless
	// ErrAbortHandler was used, cancel the request context, release pooled
	// buffers and read holds, publish completion, and close the connection
	// (unless already hijacked) so one panicking handler never crashes the
	// process or stalls Shutdown.
	hc := a.hc
	if recovered != nil && recovered != ErrAbortHandler {
		const size = 64 << 10
		buf := make([]byte, size)
		buf = buf[:runtime.Stack(buf, false)]
		log.Printf("uhttp: panic serving %v: %v\n%s", hc.remote, recovered, buf)
	}
	a.cancelReqCtx()
	a.rw.releaseOwned()
	if b := a.bodyBuf; b != nil {
		a.bodyBuf = nil
		a.bodyView = nil
		a.smallReader.Reset(nil)
		uio.ReleaseBuffer(b)
	}
	conn := hc.conn
	hijacked := a.rw.hijacked
	body := a.body
	a.broken = true
	a.phase.Store(asyncDone)
	if body != nil {
		body.release()
	}
	hc.releaseReadAhead()
	hc.workerActive.Add(-1)
	if hijacked {
		_ = conn.Wake()
		return
	}
	_ = conn.Close()
}

//go:noinline
func (a *asyncState) setupBody(req *Request) *asyncBody {
	if a.hasSmallBody {
		a.smallReader.Reset(a.bodyView)
		req.Body = &a.smallReader
		return nil
	}
	ab := &asyncBody{src: a.body, remaining: req.ContentLength, consumed: &a.consumed}
	if req.ExpectContinue {
		conn := a.hc.conn
		ab.send100 = func() {
			_, _ = conn.Write(respContinue)
			// The client sends from now on: start the body clock,
			// and wake the turn to arm the timeout.
			a.progressAt.Store(time.Now().UnixNano())
			_ = conn.Wake()
		}
	}
	req.Body = ab
	return ab
}

// maxPostHandlerReadBytes matches net/http's post-handler drain budget: up to
// 256 KiB of an unread streamed body (chunked or split-packet fixed-length) is
// drained after ServeHTTP returns so the HTTP/1.1 keep-alive connection can be
// reused. Larger unread bodies close the connection instead of draining.
const maxPostHandlerReadBytes = 256 << 10

//go:noinline
func (a *asyncState) drainUnreadBody(req *Request, ab *asyncBody) {
	if ab == nil || a.consumed.Load() || a.rw.hijacked || req.Close || a.hc.srv.shuttingDown.Load() {
		return
	}
	if req.ExpectContinue {
		// Never send a speculative 100-continue or wait on an unconfirmed body
		// after the handler already decided to finish (matches net/http).
		req.Close = true
		return
	}
	if ab.remaining > maxPostHandlerReadBytes {
		req.Close = true
		return
	}
	if ab.remaining == 0 {
		a.consumed.Store(true)
		return
	}
	var scratch [4 << 10]byte
	left := int64(maxPostHandlerReadBytes)
	if ab.remaining > 0 && ab.remaining < left {
		left = ab.remaining
	}
	for {
		buf := scratch[:]
		if ab.remaining < 0 && left == 0 {
			// Exact 256 KiB boundary on chunked: probe 1 byte for EOF vs overflow.
			buf = scratch[:1]
		} else if int64(len(buf)) > left {
			buf = buf[:left]
		}
		n, err := ab.Read(buf)
		if a.consumed.Load() {
			return
		}
		if err != nil {
			req.Close = true
			return
		}
		left -= int64(n)
		if left < 0 {
			req.Close = true
			return
		}
	}
}

//go:noinline
func (a *asyncState) completeSlow(hc *httpConn, req *Request, finished *bool) {
	// Slow completion: signal asyncDone BEFORE releasing pauses/workerActive
	// so a resumed turn sees asyncDone and onClose can recycle hc once woken.
	// When the connection must close cleanly (Connection: close, broken write,
	// or shutdown) with no unread body or hijack, close directly to skip an
	// extra Wake turn before teardown.
	conn := hc.conn
	body := a.body
	directClose := body == nil && !a.rw.hijacked && !(req.hasBody() && !a.consumed.Load()) &&
		(a.broken || req.Close || hc.srv.shuttingDown.Load())
	if directClose && a.rw.buf != nil && cap(a.rw.buf) <= maxPooledBuffer {
		a.respBuf = a.rw.buf[:0]
		a.rw.buf = nil
	}
	a.phase.Store(asyncDone)
	if body != nil {
		body.release()
	}
	hc.releaseReadAhead()
	*finished = true
	hc.workerActive.Add(-1)
	if directClose {
		_ = conn.Close()
		return
	}
	_ = conn.Wake()
}

func (a *asyncState) run() {
	hc := a.hc
	req := &hc.req
	var finished bool
	defer a.recoverRun(&finished)

	var ab *asyncBody
	if a.hasSmallBody || req.hasBody() {
		ab = a.setupBody(req)
	} else {
		req.Body = noBody
	}
	a.rw.resetAsync(a.respBuf, a.gate)
	if a.handler == nil {
		a.rw.WriteHeader(StatusNotFound)
		_, _ = a.rw.WriteString("not found\n")
	} else {
		a.handler.ServeHTTP(&a.rw, req)
	}
	a.cancelReqCtx()
	if ab != nil {
		a.drainUnreadBody(req, ab)
	}
	a.broken = a.rw.finish() != nil
	if a.rw.ownedBuf != nil {
		a.rw.releaseOwned()
	}
	if b := a.bodyBuf; b != nil {
		a.bodyBuf = nil
		a.bodyView = nil
		a.smallReader.Reset(nil)
		uio.ReleaseBuffer(b)
	}
	// A response smaller than gate.window can still leave bytes queued on
	// EAGAIN with zero written bytes (no onBytesWritten report). Arm the write
	// deadline here so fast keep-alive completion (which skips Wake) and
	// directClose still enforce WriteTimeout.
	if !a.rw.hijacked && hc.srv.opts.writeTimeout() > 0 && hc.wdAt.Load() == 0 && hc.conn.OutboundBuffered() > 0 {
		hc.armWriteDeadline()
	}
	hc.srv.stats.local().totalResponses.Add(1)

	// Fast keep-alive completion: when no close/hijack/unread-body/shutdown
	// action is pending and no pipelined bytes arrived while the handler ran,
	// publish asyncDone and skip Wake() completely. The next incoming request
	// (or idle onTimer) finalizes lazily on its own turn, eliminating a full
	// Wake round-trip and EAGAIN Recv per request.
	if a.body == nil && !a.rw.hijacked && !a.broken && !req.Close &&
		(!req.hasBody() || a.consumed.Load()) && !hc.srv.shuttingDown.Load() &&
		a.phase.Load() == asyncRunning {
		var due int64
		if d := hc.srv.opts.idleTimeout(); d > 0 {
			now := nowNanoFor(d)
			hc.lastActive.Store(now)
			due = now + int64(d) + hc.wakeJitter(d)
		}
		hc.idle.Store(true)
		if hc.srv.shuttingDown.Load() {
			// Shutdown raced with idle.Store(true): force Wake so finalizeAsync
			// closes the connection even if Shutdown already scanned registry.
			hc.idle.Store(false)
		} else if conn := hc.conn; a.phase.CompareAndSwap(asyncRunning, asyncDone) {
			// After publishing asyncDone, touch only locals (hc, conn): the turn
			// may immediately finalize and reuse a, and once workerActive drops
			// to 0 a concurrent onClose may recycle hc into connPool. Dekker
			// check against onTimer clearing wakeArmedDue (and against a
			// standing timer later than our idle deadline, e.g. IdleTimeout <
			// HeaderTimeout).
			needTimerWake := due != 0 && (hc.wakeArmedDue.Load() == 0 || hc.wakeArmedDue.Load() > due)
			// Release workerActive before any Wake so onClose sees 0 and can
			// recycle hc into connPool without leaving it to GC.
			finished = true
			hc.workerActive.Add(-1)
			if needTimerWake {
				_ = conn.Wake()
			}
			return
		} else {
			// A pipelined request arrived on the turn (phase became asyncNeedWake).
			hc.idle.Store(false)
		}
	}
	a.completeSlow(hc, req, &finished)
}

// dispatchAsync runs the handler as a task on the server's Executor; the turn
// streams the request body to it via a bounded window (backpressure) and
// finalizes on done.
func (hc *httpConn) dispatchAsync() error {
	gate := hc.gate.Load()
	if gate == nil {
		gate = newWriteGate(hc, hc.srv.ev.MaxOutboundBuffered)
		hc.gate.Store(gate)
	}
	a := &hc.asyncBuf
	if a.rw.req == nil {
		a.rw.hc = hc
		a.rw.conn = hc.conn
		a.rw.req = &hc.req
		a.rw.direct = hc.direct
		a.rw.layered = hc.layered
		a.rw.useOwned = hc.useOwned
	}
	a.key = hc.key
	a.gate = gate
	a.handler = hc.srv.handler()
	a.body = nil
	a.dec = nil
	a.remaining = hc.req.ContentLength
	a.finished = false
	a.held = false
	a.failed = false
	a.broken = false
	a.hasSmallBody = false
	a.consumed.Store(false)
	a.progressAt.Store(0)

	hc.async = a
	hc.state = stateAsync
	switch {
	case hc.req.Chunked:
		a.remaining = -1 // length unknown; the decoder finds the end
		a.dec = &chunkStream{max: hc.maxBody, maxTrail: hc.lim.maxHeaderBytes, trailer: &hc.req.Trailer}
		a.body = newStreamBody(hc.conn, func() { _ = hc.conn.Wake() })
		if !hc.req.ExpectContinue {
			a.progressAt.Store(time.Now().UnixNano())
		}
	case a.remaining == 0:
		a.finished = true // no body, so no window
	case !hc.req.ExpectContinue && a.remaining <= streamWindow && int64(hc.conn.InboundBuffered()) >= a.remaining:
		// Small fixed-length body already buffered whole in stateBody: detach
		// the pooled inbound buffer zero-copy when supported (e.g. TLS), or
		// copy into reusable smallBody, skipping streamBody/mutex/condvar.
		need := int(a.remaining)
		if det, ok := hc.conn.(readcontrol.InboundDetacher); ok {
			if buf, view, detached := det.DetachInbound(need); detached {
				a.bodyBuf = buf
				a.bodyView = view
				a.remaining = 0
				a.finished = true
				a.hasSmallBody = true
				a.consumed.Store(true)
				break
			}
		}
		if cap(a.smallBody) < need {
			a.smallBody = make([]byte, 0, need)
		} else {
			a.smallBody = a.smallBody[:0]
		}
		for rem := need; rem > 0; {
			chunk := hc.conn.PeekChunk()
			if len(chunk) == 0 {
				break
			}
			if len(chunk) > rem {
				chunk = chunk[:rem]
			}
			a.smallBody = append(a.smallBody, chunk...)
			_, _ = hc.conn.Discard(len(chunk))
			rem -= len(chunk)
		}
		a.bodyView = a.smallBody
		a.remaining = 0
		a.finished = true
		a.hasSmallBody = true
		a.consumed.Store(true)
	default:
		a.body = newStreamBody(hc.conn, func() { _ = hc.conn.Wake() })
		if !hc.req.ExpectContinue && int64(hc.conn.InboundBuffered()) < a.remaining {
			// Still arriving: the body timeout counts from here. A body
			// already inbound whole is produced on this turn and needs no
			// clock.
			a.progressAt.Store(time.Now().UnixNano())
		}
	}
	if !a.finished || hc.conn.InboundBuffered() > 0 {
		a.phase.Store(asyncNeedWake)
	} else {
		a.phase.Store(asyncRunning)
	}
	// Only update the wake timer when a body is actively streaming and needs
	// BodyTimeout. Leaving an existing keep-alive/header wake timer armed when
	// a.finished is true avoids cancel+rearm churn per request: if it fires
	// while stateAsync, onTimer sees wakeDue()==0 and returns without a 408.
	if !a.finished {
		hc.scheduleWake()
	}
	hc.workerActive.Add(1)
	if hc.srv.pool != nil {
		hc.srv.pool.Submit(a)
		return nil
	}
	if !hc.srv.exec.Submit(a) {
		// The executor refused the handler: release the async state and answer
		// 503, like uio closing a connection whose turn was refused.
		if b := a.bodyBuf; b != nil {
			a.bodyBuf = nil
			a.bodyView = nil
			uio.ReleaseBuffer(b)
		}
		hc.workerActive.Add(-1)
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
	if !a.finished && !a.failed && !a.held && !hc.retained.Load() {
		hc.scheduleWake()
	}
	if a.handlerDone() {
		return hc.finalizeAsync()
	}
	// Once the body is delivered, bytes still arriving are pipelined behind the
	// pending response: mark asyncNeedWake so the worker wakes us on completion
	// (if it already finished in the race window, finalize right away), and
	// pause reads if pipelining passes the read-ahead bound.
	if a.finished && !hc.retained.Load() {
		if hc.conn.InboundBuffered() > 0 && !a.phase.CompareAndSwap(asyncRunning, asyncNeedWake) && a.handlerDone() {
			return hc.finalizeAsync()
		}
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
	return a.phase.Load() == asyncDone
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
		// Hijack/SwitchProtocols already marked retained, left Shutdown's
		// registry, and cleared HTTP deadlines before returning conn to the
		// driver; do not clear deadlines again after the driver may have set
		// its own.
		hc.closed = true
		_ = hc.conn.Wake() // drain bytes buffered after the handoff
		return nil
	}
	// Preserve reusable buffers bounded by maxPooledBuffer and drop per-request
	// references before returning to idle keep-alive.
	if a.rw.buf != nil {
		if cap(a.rw.buf) <= maxPooledBuffer {
			a.respBuf = a.rw.buf[:0]
		} else {
			a.respBuf = make([]byte, 0, 512)
		}
		a.rw.buf = nil
	}
	a.rw.baseBuf = nil
	a.rw.req = nil
	if cap(a.smallBody) > maxPooledBuffer {
		a.smallBody = nil
	} else {
		a.smallBody = a.smallBody[:0]
	}
	a.smallReader.Reset(nil)
	a.bodyView = nil
	a.body = nil
	a.dec = nil
	a.handler = nil
	hc.req.Body = nil
	hc.req.resetPathParams()

	// An unread request body must not be left to be parsed as the next request
	// (request smuggling). Half-close so the response is delivered, then
	// linger-drain inbound until the peer closes, like replyError.
	if hc.req.hasBody() && !a.consumed.Load() {
		hc.dropWriteDeadline()
		hc.beginLinger(0)
		return nil
	}
	if a.broken || hc.req.Close || hc.srv.shuttingDown.Load() {
		hc.closed = true
		_ = hc.conn.Close()
		return nil
	}
	if hc.idle.Load() {
		// Fast keep-alive completion already recorded hc.lastActive when the
		// response ended; reset to stateHead without restarting the idle clock
		// so a lazy finalize from onTimer honors the true IdleTimeout.
		hc.state = stateHead
		hc.head = hc.head[:0]
		hc.headSince, hc.bodySince = 0, 0
		hc.req.Trailer.reset()
		if hc.conn.InboundBuffered() == 0 {
			hc.scheduleWake()
		}
		return nil
	}
	hc.awaitNext()
	return nil
}
