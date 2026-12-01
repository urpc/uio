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
	"sync/atomic"
	"time"

	"github.com/urpc/uio"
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
