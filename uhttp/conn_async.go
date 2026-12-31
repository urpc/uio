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
	"errors"
	"io"
	"log"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/internal/plocal"
	"github.com/urpc/uio/internal/readcontrol"
)

const (
	asyncIdle     uint32 = iota // no async handler running (worker released asyncState)
	asyncRunning                // handler running; turn has not seen pipelined inbound bytes
	asyncNeedWake               // turn saw pipelined bytes or streaming body; worker must Wake()
	asyncDone                   // handler finished on slow/stream path; turn must finalize
)

const (
	outcomeKeepAlive uint32 = iota
	outcomeClose
	outcomeHijack
	outcomeLingerUnread
	outcomeLingerHalfClose
)

const (
	deferPhaseBits = 3
	deferPhaseMask = (1 << deferPhaseBits) - 1
	// Match timerState's 59-bit generation width (64 - timerGenShift) so
	// deferState and timerState always wrap at the exact same generation.
	deferGenMask = (1 << (64 - timerGenShift)) - 1
)

const (
	deferIdle       uint64 = iota // 0: not deferred, or finalized (must be zero value)
	deferArmed                    // 1: Defer(w) called; ServeHTTP has not returned yet
	deferWaiting                  // 2: ServeHTTP returned; worker freed, waiting for Deferred.Complete
	deferCalled                   // 3: Deferred.Complete called before ServeHTTP returned
	deferFinalizing               // 4: completion/abort claimed; running OnDefer hooks (rejects Defer/OnDefer)
)

// Deferred is a zero-allocation completion handle returned by [Defer].
// Once [Defer] succeeds, the caller MUST call Complete on every exit path —
// including after errors, client disconnect (r.Context().Done()), Hijack, or
// SwitchProtocols — otherwise the request's deferred state, middleware
// wrappers, and keep-alive/Shutdown progression remain held indefinitely.
// Duplicate or stale Complete calls are safe no-ops.
type Deferred struct {
	a   *asyncState
	gen uint64
}

// Defer detaches the current request's completion from ServeHTTP so the handler
// can return immediately — releasing its executor worker — and write/finish the
// response later from a timer or callback.
//
// Ownership contract:
//   - Once Defer returns a nil error, the caller MUST invoke d.Complete() on
//     all paths (including error paths, client disconnect, Hijack, and
//     SwitchProtocols); uhttp will never auto-complete a deferred request.
//   - Until Complete is called, w, r, their pooled buffers, and middleware
//     cleanups registered via [OnDefer] stay owned by the caller and will not
//     be finalized or returned to pools.
//   - Any custom ResponseWriter wrapper must implement Unwrap() ResponseWriter;
//     only one goroutine may touch w at a time.
//
// Returns ErrUnsupported inside a pipelined batch, after Hijack or
// SwitchProtocols (including failed handoff), during OnDefer finalization, or
// if Defer was already called on w.
func Defer(w ResponseWriter) (Deferred, error) {
	rw := responseWriterOf(w)
	if rw == nil || rw.req == nil || rw.req.async == nil {
		return Deferred{}, ErrUnsupported
	}
	a := rw.req.async
	// Check atomic deferState and hc.retained before reading non-atomic
	// rw.hijacked/rw.batch: during post-Defer panic teardown (abortRun), an
	// OnDefer(false) hook calling Defer(w) may run concurrently with a spawned
	// goroutine executing Hijack/SwitchProtocols (which sets rw.hijacked).
	s := a.deferState.Load()
	if s&deferPhaseMask != deferIdle {
		return Deferred{}, ErrUnsupported
	}
	if (rw.hc != nil && rw.hc.retained.Load()) || rw.hijacked || rw.batch != nil {
		return Deferred{}, ErrUnsupported
	}
	gen := ((s >> deferPhaseBits) + 1) & deferGenMask
	if gen == 0 {
		gen = 1
	}
	a.deferHooks = a.deferHooks[:0]
	a.timerFn = nil
	a.timerShard = nil
	if rw.hc != nil {
		a.timerSrv = rw.hc.srv
	} else {
		a.timerSrv = nil
	}
	a.timerState.Store((gen << timerGenShift) | timerInServeBit | timerIdle)
	a.deferState.Store((gen << deferPhaseBits) | deferArmed)
	return Deferred{a: a, gen: gen}, nil
}

// IsDeferred reports whether [Defer] has been called on w for the current
// request and completion has not yet been claimed. Middleware (both
// ResponseWriter wrappers and non-wrapping middlewares mutating Request state)
// can call IsDeferred in a defer block without allocating on non-deferred
// requests. It is safe to call from any goroutine holding w before completion.
func IsDeferred(w ResponseWriter) bool {
	rw := responseWriterOf(w)
	if rw == nil || rw.req == nil || rw.req.async == nil {
		return false
	}
	phase := rw.req.async.deferState.Load() & deferPhaseMask
	return phase >= deferArmed && phase <= deferCalled
}

// OnDefer registers fn to run when a deferred request's [Deferred.Complete]
// finishes (completed=true) or if ServeHTTP panics before returning
// (completed=false).
//
// Both ResponseWriter-wrapping and non-wrapping middleware should call OnDefer
// from their defer block after next.ServeHTTP returns:
//
//	defer func() {
//		if uhttp.IsDeferred(w) && uhttp.OnDefer(w, cleanup) {
//			return
//		}
//		cleanup(completed)
//	}()
//
// When completed is false (panic after Defer), a goroutine spawned prior to
// the panic may still reference pooled wrappers; hooks should retire pooled
// wrappers to GC rather than mutating or returning them to a pool. Hooks run
// in registration order (innermost middleware to outermost) right before
// response finalization. OnDefer must only be called synchronously on the
// ServeHTTP goroutine before ServeHTTP returns (and hooks must not call Defer);
// it returns false if the request was not deferred, fn is nil, or ServeHTTP has
// already returned.
func OnDefer(w ResponseWriter, fn func(completed bool)) bool {
	if fn == nil {
		return false
	}
	rw := responseWriterOf(w)
	if rw == nil || rw.req == nil || rw.req.async == nil {
		return false
	}
	a := rw.req.async
	phase := a.deferState.Load() & deferPhaseMask
	if phase != deferArmed && phase != deferCalled {
		return false
	}
	a.deferHooks = append(a.deferHooks, fn)
	return true
}

// After schedules fn to run when the current request finishes: if [Defer] was
// called on w, fn is registered via [OnDefer] and runs right before response
// finalization (completed=true) or panic teardown (completed=false); otherwise
// fn runs synchronously right now with completed=true.
//
// Call After immediately after next.ServeHTTP(w, r) for normal-completion work
// (such as access logging, which naturally skips on panic), or directly via
// defer uhttp.After(w, fn) for cleanup that must run even on panic (such as
// ending a tracing span). When completed is false, a goroutine spawned prior to
// a post-Defer panic may still own w and r, so fn must not read or write them
// or return pooled wrappers.
//
// Passing a closure to After allocates on non-deferred requests; zero-allocation
// hot-path middleware should guard [OnDefer] with [IsDeferred] instead.
func After(w ResponseWriter, fn func(completed bool)) {
	if fn == nil {
		return
	}
	if OnDefer(w, fn) {
		return
	}
	fn(true)
}

// Complete finishes a deferred response, flushing any buffered headers/body and
// returning the connection to keep-alive (or closing it). It is safe to call
// concurrently with ServeHTTP returning, and duplicate or stale calls are no-ops.
func (d Deferred) Complete() {
	a := d.a
	if a == nil || d.gen == 0 {
		return
	}
	for {
		s := a.deferState.Load()
		if s>>deferPhaseBits != d.gen {
			return
		}
		switch s & deferPhaseMask {
		case deferArmed:
			if a.deferState.CompareAndSwap(s, (d.gen<<deferPhaseBits)|deferCalled) {
				return
			}
		case deferWaiting:
			if a.deferState.CompareAndSwap(s, (d.gen<<deferPhaseBits)|deferFinalizing) {
				var finished bool
				defer a.recoverRun(&finished)
				a.finishRequest(a.deferAB, &finished)
				return
			}
		default:
			return
		}
	}
}

// maxPipelineBatch caps consecutive bodyless HTTP/1.1 keep-alive requests
// folded into a single async task so pipelined bursts amortize goroutine
// dispatch and socket writes without starving other connections on the shard.
const maxPipelineBatch = 32

// asyncState carries one off-turn HTTP request/response lifecycle and is pooled
// in asyncPool so idle keep-alive connections retain zero per-request buffers
// or Request/responseWriter structs.
type asyncState struct {
	// Hot per-request fields packed into the first two cache lines so
	// asyncState.run() touches minimal lines at 32k+ concurrent connections.
	hc              *httpConn // owning connection for this request
	handler         Handler
	body            *streamBody // nil unless streaming a body through the window
	bodyBuf         *uio.Buffer // optional detached pooled inbound buffer backing smallReader
	key             uint32      // executor shard key
	inlineBody      bool        // small fixed-length or chunked body already captured in onReadLoop
	window          int         // outbound backpressure window for responseWriter
	batchCount      int         // batched pipelined requests in this task (<=1: single request)
	batchServed     int         // batched requests completed so far in runBatch (for accurate stats on panic)
	hasSmallBody    bool
	broken          bool // the response did not end cleanly (finish failed)
	finished        bool // body fully produced (or no/inline body)
	held            bool // the turn paused reads for a full window; the handler is behind, not the client
	failed          bool // the body will not arrive whole (timeout, oversize, bad framing); reads held
	abortedDeferred bool // ServeHTTP panicked after Defer(w); retire asyncState to GC instead of pooling
	pipelineCapped  bool // unidled pipeline cap reached: close final request via Connection: close + linger
	consumed        atomic.Bool
	deferState      atomic.Uint64 // (gen<<3)|phase; gen is monotonic across recycles; hot-checked on every request
	timerState      atomic.Uint64 // (gen<<5)|inServeBit|timerPhase for Deferred.AfterFunc
	head            []byte        // pooled head accumulation buffer
	respBuf         []byte        // pooled response serialization buffer

	// Embedded hot request+response state directly after header fields so
	// non-pipelined requests never span cold pipeline/streaming fields.
	req Request
	rw  responseWriter

	// Cold / streaming-body / pipeline-batch fields (untouched on single GET).
	dec         *chunkStream // nil unless the body is chunked; decodes framing on the turn
	remaining   int64        // content-length bytes left to produce
	progressAt  atomic.Int64 // unix nano body last made progress (or 0 while 100-continue owed)
	smallBody   []byte // reusable buffer for complete fixed-length bodies <= streamWindow
	smallReader inlineBodyReader
	ab          asyncBody // embedded streaming body reader (avoids per-request heap alloc)
	deferAB     *asyncBody               // active ab saved across deferred ServeHTTP return
	deferHooks  []func(completed bool)   // wrapper finalize/recycle hooks run on Deferred.Complete
	batchOut    []byte                   // coalesced response buffer (allocated only when batchCount > 1)
	probeKV     []headerKV               // lazy header scratch for pipeline batch probing (zero-alloc)
	batchEnds   [maxPipelineBatch]uint32 // cumulative byte end offsets in head for batched requests
	timerFn     func()                   // active Deferred.AfterFunc callback
	timerShard  *deferTimerShard         // owning timer shard while armed
	timerSrv    *Server                  // owning Server snapshotted at Defer(w)
	timerEntry  deferTimerEntry
}

// inlineBodyReader embeds bytes.Reader over an in-memory request body slice so
// standard io.Reader, io.WriterTo (io.Copy), io.ReaderAt, and io.Seeker calls
// work identically to *bytes.Reader while subpackages such as uhttp/ujson can
// drain the remaining unread slice in O(1) without copying.
type inlineBodyReader struct {
	bytes.Reader
	raw []byte
}

func (r *inlineBodyReader) Reset(b []byte) {
	r.raw = b
	r.Reader.Reset(b)
}

// DrainUnread returns the remaining unread slice (capacity-capped so callers
// cannot overwrite trailing scratch capacity in asyncState.head) and advances
// the reader cursor to EOF.
func (r *inlineBodyReader) DrainUnread() []byte {
	rem := r.Reader.Len()
	if rem <= 0 {
		return nil
	}
	b := r.raw[len(r.raw)-rem : len(r.raw) : len(r.raw)]
	_, _ = r.Reader.Seek(0, io.SeekEnd)
	return b
}

var asyncPool plocal.Cache[*asyncState]

func init() {
	asyncPool.Init(func() *asyncState {
		a := &asyncState{
			head:    make([]byte, 0, 1024),
			respBuf: make([]byte, 0, 512),
			req:     Request{Header: Header{kv: make([]headerKV, 0, 8)}},
			rw:      responseWriter{header: Header{kv: make([]headerKV, 0, 4)}},
		}
		a.req.async = a
		a.rw.req = &a.req
		return a
	})
}

func acquireAsyncState(hc *httpConn) *asyncState {
	a := asyncPool.Get()
	a.hc = hc
	a.head = a.head[:0]
	a.inlineBody = false
	a.rw.hc = hc
	a.rw.conn = hc.conn
	a.rw.req = &a.req
	a.rw.direct = hc.direct
	a.rw.layered = hc.layered
	a.rw.useOwned = hc.useOwned
	return a
}

// hotKeepAliveWindow is the maximum inter-request gap for a keep-alive
// connection to retain its asyncState in hc.cached instead of returning it to
// asyncPool. Busy connections (hundreds of req/s) skip per-request pool churn
// and cross-P cache-line migration, while cold/1M idle connections immediately
// detach their buffers.
const hotKeepAliveWindow = int64(250 * time.Millisecond)

func (a *asyncState) cacheOrRecycle(hc *httpConn, now int64) {
	if a.abortedDeferred {
		a.retireForHijack()
		return
	}
	if now == 0 {
		now = coarseNowNano()
	}
	prev := hc.prevReqNano
	hc.prevReqNano = now
	if prev != 0 && now-prev <= hotKeepAliveWindow &&
		cap(a.head) <= maxPooledBuffer &&
		cap(a.respBuf) <= maxPooledBuffer &&
		cap(a.rw.buf) <= maxPooledBuffer &&
		(!a.hasSmallBody || cap(a.smallBody) <= maxPooledBuffer) &&
		(a.batchCount <= 1 || cap(a.batchOut) <= maxPooledBuffer) &&
		cap(a.req.Header.kv) <= 32 &&
		cap(a.rw.header.kv) <= 16 &&
		!hc.closedFlag.Load() {
		if a.rw.buf != nil {
			a.respBuf = a.rw.buf[:0]
		}
		if a.hasSmallBody {
			a.smallReader.Reset(nil)
			a.hasSmallBody = false
		}
		a.batchCount = 0
		a.batchServed = 0
		a.inlineBody = false
		a.abortedDeferred = false
		a.pipelineCapped = false
		a.deferAB = nil
		a.handler = nil
		a.req.Body = nil
		a.req.head = nil
		a.req.ctx = nil
		a.req.Trailer.reset()
		a.rw.batch = nil
		a.rw.batchTrailing = nil
		a.rw.vec = [4][]byte{}
		a.rw.writeErr = nil
		hc.cached = a
		return
	}
	a.recycleToPool()
}

func (a *asyncState) recycleToPool() {
	if a.abortedDeferred {
		a.retireForHijack()
		return
	}
	if a.rw.ownedBuf != nil {
		a.rw.releaseOwned()
	}
	if b := a.bodyBuf; b != nil {
		a.bodyBuf = nil
		uio.ReleaseBuffer(b)
	}
	if a.rw.buf != nil {
		if cap(a.rw.buf) <= maxPooledBuffer {
			a.respBuf = a.rw.buf[:0]
		} else {
			a.respBuf = make([]byte, 0, 512)
		}
		a.rw.buf = nil
	} else if cap(a.respBuf) > maxPooledBuffer {
		a.respBuf = make([]byte, 0, 512)
	} else {
		a.respBuf = a.respBuf[:0]
	}
	if cap(a.head) > maxPooledBuffer {
		a.head = make([]byte, 0, 1024)
	} else {
		a.head = a.head[:0]
	}
	if cap(a.smallBody) > maxPooledBuffer {
		a.smallBody = nil
	} else {
		a.smallBody = a.smallBody[:0]
	}
	a.batchCount = 0
	a.batchServed = 0
	if cap(a.batchOut) > maxPooledBuffer {
		a.batchOut = nil
	} else {
		a.batchOut = a.batchOut[:0]
	}
	if cap(a.probeKV) > 32 {
		a.probeKV = nil
	} else if cap(a.probeKV) > 0 {
		clear(a.probeKV[:cap(a.probeKV)])
		a.probeKV = a.probeKV[:0]
	}
	a.smallReader.Reset(nil)
	a.body = nil
	a.ab = asyncBody{}
	a.inlineBody = false
	a.abortedDeferred = false
	a.pipelineCapped = false
	a.deferAB = nil
	if len(a.deferHooks) > 0 {
		clear(a.deferHooks)
		a.deferHooks = a.deferHooks[:0]
	}
	a.dec = nil
	a.handler = nil
	a.hc = nil
	a.timerSrv = nil
	a.rw.hc = nil
	a.rw.conn = nil
	a.rw.direct = nil
	a.rw.baseBuf = nil
	a.rw.batch = nil
	a.rw.batchTrailing = nil
	a.rw.vec = [4][]byte{}
	a.rw.writeErr = nil
	a.rw.header.release()
	a.req.Method = ""
	a.req.UpgradeProtocol = ""
	a.req.URI = URI{}
	a.req.Body = nil
	a.req.head = nil
	a.req.ctx = nil
	a.req.Header.release()
	a.req.Trailer.release()
	a.req.unescUsed = 0
	a.req.resetPathParams()
	asyncPool.Put(a)
}

// retireForHijack releases pooled transport resources held by a hijacked
// request without returning a.req or a.head to asyncPool. Leaving a.req and
// a.head to GC ensures any header, URI, or path-parameter strings retained by
// the upgraded connection are never overwritten by later HTTP requests, and
// avoids mutating a.req or a.hc concurrently with readers that already captured
// r before ServeHTTP returned.
func (a *asyncState) retireForHijack() {
	if a.rw.ownedBuf != nil {
		a.rw.releaseOwned()
	}
	if b := a.bodyBuf; b != nil {
		a.bodyBuf = nil
		a.smallReader.Reset(nil)
		uio.ReleaseBuffer(b)
	}
	a.rw.buf = nil
	a.rw.baseBuf = nil
	a.rw.batch = nil
	a.rw.batchTrailing = nil
	a.rw.writeErr = nil
	a.rw.header.release()
	a.respBuf = nil
	a.smallBody = nil
	a.batchOut = nil
	a.probeKV = nil
	a.handler = nil
	a.dec = nil
	a.body = nil
	a.deferAB = nil
	clear(a.deferHooks)
	a.deferHooks = nil
}

func (a *asyncState) runDeferHooks(completed bool) {
	s := a.deferState.Load()
	if s&deferPhaseMask != deferFinalizing {
		return
	}
	var firstPanic any
	if len(a.deferHooks) > 0 {
		hooks := a.deferHooks
		a.deferHooks = hooks[:0]
		for i, fn := range hooks {
			hooks[i] = nil
			if fn == nil {
				continue
			}
			if p := callDeferHook(fn, completed && firstPanic == nil); p != nil {
				if firstPanic == nil {
					firstPanic = p
					if !completed && p != ErrAbortHandler {
						logDeferHookPanic(a.hc, p)
					}
				} else if p != ErrAbortHandler {
					logDeferHookPanic(a.hc, p)
				}
			}
		}
	}
	a.deferState.Store((s &^ deferPhaseMask) | deferIdle)
	if completed && firstPanic != nil {
		panic(firstPanic)
	}
}

func callDeferHook(fn func(bool), completed bool) (recovered any) {
	defer func() {
		recovered = recover()
	}()
	fn(completed)
	return nil
}

//go:noinline
func logDeferHookPanic(hc *httpConn, recovered any) {
	const size = 64 << 10
	buf := make([]byte, size)
	buf = buf[:runtime.Stack(buf, false)]
	var remote any
	if hc != nil {
		remote = hc.remote
	}
	log.Printf("uhttp: panic in OnDefer hook serving %v: %v\n%s", remote, recovered, buf)
}

func (a *asyncState) requestContext() context.Context {
	return a.hc.requestContext()
}

func (hc *httpConn) requestContext() context.Context {
	if rc := hc.reqCtx.Load(); rc != nil {
		if rc == closedReqCtx {
			return hc.closedBaseContext()
		}
		return rc
	}
	parent := hc.parentBaseContext()
	fresh := &reqContext{parent: parent}
	if hc.reqCtx.CompareAndSwap(nil, fresh) {
		fresh.attachParentCancel()
		return fresh
	}
	if rc := hc.reqCtx.Load(); rc != nil {
		if rc == closedReqCtx {
			return hc.closedBaseContext()
		}
		return rc
	}
	return hc.closedBaseContext()
}

func (hc *httpConn) parentBaseContext() context.Context {
	if cc := hc.connCtx; cc != nil {
		return cc
	}
	if fn := hc.srv.opts.BaseContext; fn != nil {
		return fn()
	}
	return nil
}

//go:noinline
func (hc *httpConn) closedBaseContext() context.Context {
	parent := hc.parentBaseContext()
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

func (hc *httpConn) cancelReqCtx() {
	for {
		rc := hc.reqCtx.Load()
		if rc == nil || rc == closedReqCtx {
			return
		}
		if hc.reqCtx.CompareAndSwap(rc, nil) {
			rc.cancel()
			return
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
func (a *asyncState) abortClaimedDeferred(gen uint64, recovered any, logPanic bool) {
	hc := a.hc
	a.cancelDeferredTimer(gen)
	// Race atomically with Hijack/SwitchProtocols on hc.retained: if
	// claimHandoff() already won the CAS, keep the upgraded connection open
	// and wake it; otherwise we claim retained for GC so neither hc nor a
	// returns to a pool while any goroutine spawned before the abort may
	// still touch w/r.
	hijacked := !hc.retained.CompareAndSwap(false, true)
	a.abortedDeferred = true
	a.runDeferHooks(false)
	if logPanic && recovered != nil && recovered != ErrAbortHandler {
		const size = 64 << 10
		buf := make([]byte, size)
		buf = buf[:runtime.Stack(buf, false)]
		log.Printf("uhttp: panic serving %v: %v\n%s", hc.remote, recovered, buf)
	}
	hc.cancelReqCtx()
	conn := hc.conn
	body := a.body
	a.broken = true
	if hijacked {
		hc.asyncOutcome.Store(outcomeHijack)
	} else {
		hc.asyncOutcome.Store(outcomeClose)
	}
	hc.asyncPhase.Store(asyncDone)
	if body != nil {
		body.release()
	} else if !hijacked {
		_ = readcontrol.NewPause(conn).Pause()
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
func (a *asyncState) abortRun(recovered any) {
	// Per-request panic isolation (matching net/http): log stack trace unless
	// ErrAbortHandler was used, cancel the request context, release pooled
	// buffers and read holds, publish completion, and close the connection
	// (unless already hijacked) so one panicking handler never crashes the
	// process or stalls Shutdown.
	for {
		s := a.deferState.Load()
		phase := s & deferPhaseMask
		if phase == deferIdle || phase == deferFinalizing {
			break
		}
		if a.deferState.CompareAndSwap(s, (s&^deferPhaseMask)|deferFinalizing) {
			a.abortClaimedDeferred(s>>deferPhaseBits, recovered, true)
			return
		}
	}
	hc := a.hc
	a.runDeferHooks(false)
	if recovered != nil && recovered != ErrAbortHandler {
		const size = 64 << 10
		buf := make([]byte, size)
		buf = buf[:runtime.Stack(buf, false)]
		log.Printf("uhttp: panic serving %v: %v\n%s", hc.remote, recovered, buf)
	}
	hc.cancelReqCtx()
	if !a.rw.hijacked && a.rw.writeErr == nil && len(a.batchOut) > 0 {
		// Flush responses already completed earlier in a pipeline batch before
		// tearing down the connection for the panicking request, honoring
		// outbound backpressure and sticky write errors.
		_ = a.rw.flushBatch()
		a.batchOut = a.batchOut[:0]
	}
	if a.batchCount > 1 {
		st := hc.srv.stats.local()
		st.totalRequests.Add(uint64(a.batchServed + 1))
		if a.batchServed > 0 {
			st.totalResponses.Add(uint64(a.batchServed))
		}
	}
	a.rw.batch = nil
	a.rw.batchTrailing = nil
	a.rw.releaseOwned()
	if b := a.bodyBuf; b != nil {
		a.bodyBuf = nil
		a.smallReader.Reset(nil)
		uio.ReleaseBuffer(b)
	}
	hijacked := a.rw.hijacked
	conn := hc.conn
	body := a.body
	a.broken = true
	if hijacked {
		if body == nil {
			a.retireForHijack()
		}
		hc.asyncOutcome.Store(outcomeHijack)
	} else {
		hc.asyncOutcome.Store(outcomeClose)
	}
	hc.asyncPhase.Store(asyncDone)
	if body != nil {
		body.release()
	} else if !hijacked {
		_ = readcontrol.NewPause(conn).Pause()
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
	a.ab = asyncBody{src: a.body, remaining: req.ContentLength, consumed: &a.consumed}
	ab := &a.ab
	if req.ExpectContinue {
		conn := a.hc.conn
		ab.send100 = func() {
			_, _ = conn.Write(respContinue)
			// The client sends from now on: start the body clock,
			// and wake the turn to arm the timeout.
			a.progressAt.Store(monoNowNano())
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
const (
	maxPostHandlerReadBytes = 256 << 10
	// postHandlerDrainTimeout bounds total wall-clock time spent draining an
	// unread request body for keep-alive reuse (matching net/http), so a client
	// trickling bytes below BodyTimeout cannot pin an executor worker or delay
	// flushing the response indefinitely.
	postHandlerDrainTimeout = 250 * time.Millisecond
)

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
	deadline := time.Now().Add(postHandlerDrainTimeout)
	abort := &a.hc.srv.shuttingDown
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
		n, err := ab.readDrain(buf, deadline, abort)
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
func (a *asyncState) completeSlow(hc *httpConn, outcome uint32, finished *bool) {
	// Slow completion: signal asyncDone BEFORE releasing pauses/workerActive
	// so a resumed turn sees asyncDone and onClose can recycle hc once woken.
	// When the connection must close cleanly with no streaming body, close
	// directly to skip an extra Wake turn before teardown.
	conn := hc.conn
	body := a.body
	halfClose := outcome == outcomeLingerHalfClose
	if halfClose && (hc.peerEOF.Load() || conn.State()&uio.StateReadEnded != 0) {
		halfClose = false
		outcome = outcomeClose
	}
	directClose := outcome == outcomeClose
	if body == nil {
		switch outcome {
		case outcomeKeepAlive:
			a.cacheOrRecycle(hc, 0)
		case outcomeHijack:
			a.retireForHijack()
		default:
			a.recycleToPool()
		}
	}
	if halfClose {
		// Paused-read half-close: keep inbound reads paused, queue TCP FIN
		// right after the final reply, and let onTimer close the socket after
		// halfCloseLingerTimeout. That lets well-behaved peers read the final
		// reply + EOF without triggering TCP RST on unread inbound bytes,
		// while spending zero read syscalls or extra Wake turns on flooders.
		if body != nil {
			body.releaseForClose()
		} else if p := hc.ahead.Load(); p != nil {
			_ = p.Pause()
		} else {
			_ = readcontrol.NewPause(conn).Pause()
		}
		if err := conn.CloseWrite(); err != nil {
			halfClose = false
			directClose = true
			outcome = outcomeClose
		} else {
			due := monoNowNano() + int64(halfCloseLingerTimeout)
			hc.wakeArmedDue.Store(due)
			if err := conn.SetWakeDeadline(monoDeadlineTime(due)); err != nil {
				halfClose = false
				directClose = true
				outcome = outcomeClose
			}
		}
	}
	hc.asyncOutcome.Store(outcome)
	hc.asyncPhase.Store(asyncDone)
	if halfClose {
		*finished = true
		hc.workerActive.Add(-1)
		return
	}
	if body != nil {
		if directClose {
			body.releaseForClose()
		} else {
			body.release()
		}
	} else if directClose {
		_ = readcontrol.NewPause(conn).Pause()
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
	if ts := a.timerState.Load(); ts&timerPhaseMask >= timerQueued {
		a.runDeferredTimer(ts)
		return
	}
	hc := a.hc
	var finished bool
	defer a.recoverRun(&finished)

	if a.batchCount > 1 {
		a.runBatch(hc, &finished)
		return
	}

	req := &a.req

	var ab *asyncBody
	if a.hasSmallBody {
		req.Body = &a.smallReader
	} else if req.hasBody() {
		ab = a.setupBody(req)
	} else {
		req.Body = noBody
	}
	a.deferAB = ab
	a.rw.resetAsync(a.respBuf, a.window)
	if a.handler == nil {
		errorReply(&a.rw, "", "404 page not found\n", StatusNotFound)
	} else {
		a.handler.ServeHTTP(&a.rw, req)
	}
	if s := a.deferState.Load(); s&deferPhaseMask != deferIdle {
		gen := s >> deferPhaseBits
		if a.deferState.CompareAndSwap((gen<<deferPhaseBits)|deferArmed, (gen<<deferPhaseBits)|deferWaiting) {
			finished = true
			a.leaveServeForTimer(gen)
			return
		}
		if !a.deferState.CompareAndSwap((gen<<deferPhaseBits)|deferCalled, (gen<<deferPhaseBits)|deferFinalizing) {
			finished = true
			return
		}
	}
	a.finishRequest(ab, &finished)
}

func (a *asyncState) streamBodyError() error {
	if a.body == nil {
		return nil
	}
	return a.body.failErr()
}

func statusForStreamBodyError(err error) int {
	switch {
	case errors.Is(err, ErrBodyTooLarge):
		return StatusContentTooLarge
	case errors.Is(err, ErrHeaderTooLarge), errors.Is(err, ErrTooManyHeaders):
		return StatusHeaderTooLarge
	case errors.Is(err, ErrBodyTimeout):
		return StatusRequestTimeout
	default:
		return StatusBadRequest
	}
}

func (a *asyncState) finishRequest(ab *asyncBody, finished *bool) {
	hc := a.hc
	req := &a.req
	a.deferAB = nil
	if ds := a.deferState.Load(); ds&deferPhaseMask == deferFinalizing {
		a.cancelDeferredTimer(ds >> deferPhaseBits)
	}
	a.runDeferHooks(true)
	hc.cancelReqCtx()
	if ab != nil {
		a.drainUnreadBody(req, ab)
	}
	// If the streamed request body faulted (e.g. oversize, malformed chunked,
	// or BodyTimeout), inspect whether the handler already wrote or committed a
	// response before running finish():
	//   - If nothing was written or committed yet, map the fault to its HTTP
	//     error status with Connection: close so a handler returning on body
	//     Read/SpliceTo error never silently answers 200 OK.
	//   - If chunked response headers were already flushed to the wire, skip
	//     appending a valid 0\r\n\r\n chunk tail and close without lingering so
	//     the client observes an aborted stream (RFC 9112 §7.1) instead of a
	//     falsely complete 200 response.
	streamBodyErr := a.streamBodyError()
	abortedMidChunk := false
	if streamBodyErr != nil && !a.rw.hijacked {
		if a.rw.uncommittedEmpty() {
			a.rw.header.Set("Connection", "close")
			a.rw.WriteHeader(statusForStreamBodyError(streamBodyErr))
		} else if a.rw.autoCL {
			// The handler already wrote part of a response (e.g. echoing the
			// decoded prefix of a chunked body before the request stream
			// faulted), still buffered in autoCL. Answering with a clean
			// Content-Length 200 OK would report a truncated stream as
			// complete: discard the uncommitted reply and answer with the
			// protocol/limit error status instead.
			a.rw.discardAutoCL()
			a.rw.header.Set("Connection", "close")
			a.rw.WriteHeader(statusForStreamBodyError(streamBodyErr))
		} else if a.rw.chunked && a.rw.wroteHeader {
			// Either headers were already flushed to the wire (!headPending),
			// or head + initial chunk(s) sit coalesced in w.buf: never append a
			// valid 0\r\n\r\n terminator for a faulted request stream.
			if a.rw.headPending {
				a.rw.discardPendingChunked()
				a.rw.header.Set("Connection", "close")
				a.rw.WriteHeader(statusForStreamBodyError(streamBodyErr))
			} else {
				abortedMidChunk = true
			}
		}
	}
	if abortedMidChunk {
		if a.rw.batch != nil && a.rw.writeErr == nil {
			_ = a.rw.flushBatch()
		}
		if a.rw.customReadDL || a.rw.customWriteDL {
			a.rw.clearCustomDeadlines()
		}
		a.broken = true
	} else {
		a.broken = a.rw.finish() != nil
	}
	if a.rw.ownedBuf != nil {
		a.rw.releaseOwned()
	}
	if b := a.bodyBuf; b != nil {
		a.bodyBuf = nil
		a.smallReader.Reset(nil)
		uio.ReleaseBuffer(b)
	}
	// A response smaller than window can still leave bytes queued on
	// EAGAIN with zero written bytes (no onBytesWritten report). Arm the write
	// deadline here so fast keep-alive completion (which skips Wake) and
	// directClose still enforce WriteTimeout.
	if !a.rw.hijacked && hc.srv.opts.writeTimeout() > 0 && hc.wdAt.Load() == 0 && hc.conn.OutboundBuffered() > 0 {
		hc.armWriteDeadline()
	}
	hc.srv.stats.local().totalResponses.Add(1)

	outcome := outcomeKeepAlive
	switch {
	case a.rw.hijacked:
		outcome = outcomeHijack
	case abortedMidChunk:
		outcome = outcomeClose
	case streamBodyErr != nil && req.hasBody() && !a.consumed.Load():
		outcome = outcomeLingerHalfClose
	case req.hasBody() && !a.consumed.Load():
		outcome = outcomeLingerUnread
	case !a.broken && a.pipelineCapped && !hc.srv.shuttingDown.Load() && !hc.closedFlag.Load():
		// Unpaced pipeline stream still has unread pipelined bytes buffered in
		// the peer/kernel socket. Half-close with reads paused so the final
		// Connection: close response + FIN reach the peer without a TCP RST
		// and without draining flood traffic.
		outcome = outcomeLingerHalfClose
	case a.broken || req.Close || hc.srv.shuttingDown.Load() || hc.peerEOF.Load():
		outcome = outcomeClose
	}

	// Fast keep-alive completion: when no streaming body and no close/hijack/
	// unread-body/shutdown action is pending, recycle a into asyncPool right
	// here (the turn holds no pointer to a when a.body == nil), publish
	// asyncIdle, and skip Wake() completely. The next incoming request (or idle
	// onTimer) transitions lazily from stateAsync -> stateHead on its own turn.
	if a.body == nil && outcome == outcomeKeepAlive && hc.asyncPhase.Load() == asyncRunning {
		conn := hc.conn
		var due, now int64
		if d := hc.srv.opts.idleTimeout(); d > 0 {
			now = nowNanoFor(d)
			hc.lastActive.Store(now)
			due = now + int64(d) + hc.wakeJitter(d)
		}
		a.cacheOrRecycle(hc, now)
		hc.idle.Store(true)
		if hc.srv.shuttingDown.Load() {
			// Shutdown raced with idle.Store(true): force Wake so finalizeAsync
			// closes the connection even if Shutdown already scanned registry.
			hc.idle.Store(false)
			if c := hc.cached; c != nil {
				hc.cached = nil
				c.recycleToPool()
			}
			hc.asyncOutcome.Store(outcomeClose)
			hc.asyncPhase.Store(asyncDone)
			hc.releaseReadAhead()
			*finished = true
			hc.workerActive.Add(-1)
			_ = conn.Close()
			return
		}
		if hc.asyncPhase.CompareAndSwap(asyncRunning, asyncIdle) {
			// After publishing asyncIdle, touch only locals (hc, conn): the turn
			// may immediately borrow a fresh asyncState, and once workerActive
			// drops to 0 a concurrent onClose may recycle hc into connPool.
			needTimerWake := due != 0 && (hc.wakeArmedDue.Load() == 0 || hc.wakeArmedDue.Load() > due)
			*finished = true
			hc.workerActive.Add(-1)
			if needTimerWake {
				_ = conn.Wake()
			}
			return
		}
		// A pipelined request arrived on the turn (phase became asyncNeedWake).
		hc.idle.Store(false)
		hc.asyncOutcome.Store(outcomeKeepAlive)
		hc.asyncPhase.Store(asyncDone)
		hc.releaseReadAhead()
		*finished = true
		hc.workerActive.Add(-1)
		_ = conn.Wake()
		return
	}
	a.completeSlow(hc, outcome, finished)
}

// runBatch executes a pipelined batch of bodyless HTTP/1.1 keep-alive requests
// on one async worker turn, coalescing their responses into a.batchOut so the
// batch completes in a single goroutine handoff and socket write when small.
//
//go:noinline
func (a *asyncState) runBatch(hc *httpConn, finished *bool) {
	req := &a.req
	count := a.batchCount
	a.batchServed = 0
	a.batchOut = a.batchOut[:0]
	outcome := outcomeKeepAlive
	buf := a.respBuf
	for i := 0; i < count; i++ {
		if i > 0 {
			raw := a.head[a.batchEnds[i-1]:a.batchEnds[i]]
			req.reset(hc.remote)
			_, _, _ = tryParseHead(raw, req, hc.lim)
			req.head = raw
		}
		if i == count-1 && a.pipelineCapped {
			req.Close = true
		}
		req.Body = noBody
		a.rw.resetAsync(buf, a.window)
		a.rw.batch = &a.batchOut
		if i < count-1 {
			a.rw.batchTrailing = a.head[a.batchEnds[i]:]
		}
		if a.handler == nil {
			Error(&a.rw, "404 page not found", StatusNotFound)
		} else {
			a.handler.ServeHTTP(&a.rw, req)
		}
		a.rw.batchTrailing = nil
		hc.cancelReqCtx()
		a.broken = a.rw.finish() != nil
		if a.rw.ownedBuf != nil {
			a.rw.releaseOwned()
		}
		if a.rw.buf != nil && cap(a.rw.buf) <= maxPooledBuffer {
			buf = a.rw.buf[:0]
		}
		a.batchServed++
		if a.rw.hijacked {
			outcome = outcomeHijack
			break
		}
		if a.broken || req.Close || hc.srv.shuttingDown.Load() || hc.closedFlag.Load() {
			if !a.broken && a.pipelineCapped && !hc.srv.shuttingDown.Load() && !hc.closedFlag.Load() {
				outcome = outcomeLingerHalfClose
			} else {
				outcome = outcomeClose
			}
			break
		}
	}
	if !a.rw.hijacked && a.rw.writeErr == nil && len(a.batchOut) > 0 {
		if err := a.rw.flushBatch(); err != nil {
			a.broken = true
			outcome = outcomeClose
		}
	}
	a.rw.batch = nil
	a.rw.batchTrailing = nil
	if !a.rw.hijacked && hc.srv.opts.writeTimeout() > 0 && hc.wdAt.Load() == 0 && hc.conn.OutboundBuffered() > 0 {
		hc.armWriteDeadline()
	}
	st := hc.srv.stats.local()
	st.totalRequests.Add(uint64(a.batchServed))
	st.totalResponses.Add(uint64(a.batchServed))
	if outcome == outcomeKeepAlive && hc.peerEOF.Load() {
		outcome = outcomeClose
	}
	if outcome == outcomeKeepAlive && hc.asyncPhase.Load() == asyncRunning {
		conn := hc.conn
		var due, now int64
		if d := hc.srv.opts.idleTimeout(); d > 0 {
			now = nowNanoFor(d)
			hc.lastActive.Store(now)
			due = now + int64(d) + hc.wakeJitter(d)
		}
		a.cacheOrRecycle(hc, now)
		hc.idle.Store(true)
		if hc.srv.shuttingDown.Load() {
			hc.idle.Store(false)
			if c := hc.cached; c != nil {
				hc.cached = nil
				c.recycleToPool()
			}
			hc.asyncOutcome.Store(outcomeClose)
			hc.asyncPhase.Store(asyncDone)
			hc.releaseReadAhead()
			*finished = true
			hc.workerActive.Add(-1)
			_ = conn.Close()
			return
		}
		if hc.asyncPhase.CompareAndSwap(asyncRunning, asyncIdle) {
			needTimerWake := due != 0 && (hc.wakeArmedDue.Load() == 0 || hc.wakeArmedDue.Load() > due)
			*finished = true
			hc.workerActive.Add(-1)
			if needTimerWake {
				_ = conn.Wake()
			}
			return
		}
		hc.idle.Store(false)
		hc.asyncOutcome.Store(outcomeKeepAlive)
		hc.asyncPhase.Store(asyncDone)
		hc.releaseReadAhead()
		*finished = true
		hc.workerActive.Add(-1)
		_ = conn.Wake()
		return
	}
	a.completeSlow(hc, outcome, finished)
}

// dispatchAsync runs the handler as a task on the server's Executor; the turn
// streams the request body to it via a bounded window (backpressure) and
// finalizes on done.
func (hc *httpConn) dispatchAsync() error {
	a := hc.pending
	hc.pending = nil
	req := &a.req
	a.key = hc.key
	a.window = gateWindow(hc.srv.ev.MaxOutboundBuffered)
	a.handler = hc.srv.handler()
	a.body = nil
	a.ab = asyncBody{}
	a.abortedDeferred = false
	a.pipelineCapped = false
	a.deferAB = nil
	if len(a.deferHooks) > 0 {
		clear(a.deferHooks)
		a.deferHooks = a.deferHooks[:0]
	}
	a.dec = nil
	a.remaining = req.ContentLength
	a.finished = false
	a.held = false
	a.failed = false
	a.broken = false
	a.hasSmallBody = false

	hc.state = stateAsync
	hc.stream = nil
	switch {
	case a.inlineBody:
		a.inlineBody = false
		a.progressAt.Store(0)
		a.remaining = 0
		a.finished = true
		a.hasSmallBody = true
		a.consumed.Store(true)
	case req.Chunked:
		if !req.ExpectContinue {
			if chunk := hc.conn.PeekChunk(); len(chunk) > 0 {
				if out, consumed, ok := tryDecodeInlineChunked(chunk, a.smallBody, hc.maxBody); ok {
					a.progressAt.Store(0)
					a.smallBody = out
					a.smallReader.Reset(out)
					_, _ = hc.conn.Discard(consumed)
					a.remaining = 0
					a.finished = true
					a.hasSmallBody = true
					a.consumed.Store(true)
					break
				}
			}
		}
		a.consumed.Store(false)
		a.progressAt.Store(0)
		a.remaining = -1 // length unknown; the decoder finds the end
		a.dec = &chunkStream{
			max:           hc.maxBody,
			maxTrail:      hc.lim.maxHeaderBytes,
			maxTrailCount: hc.lim.maxHeaderCount,
			trailer:       &req.Trailer,
		}
		a.body = newStreamBody(hc.conn)
		hc.stream = a
		if !req.ExpectContinue {
			if hc.conn.InboundBuffered() > 0 {
				// Pre-decode any bytes that arrived behind the head before
				// queuing the handler on the pool, so already-buffered chunks
				// or immediate framing/size errors do not park a worker waiting
				// on an empty streamBody.
				_, full := a.dec.feed(hc.conn, a.body)
				switch {
				case a.dec.err != nil:
					a.failed = true
					a.body.fail(a.dec.err)
					if !hc.retained.Load() {
						if n := hc.conn.InboundBuffered(); n > 0 {
							_, _ = hc.conn.Discard(n)
						}
						a.body.holdFailed()
					}
				case a.dec.done:
					a.body.finish()
					a.finished = true
				case full:
					a.held = true
					a.body.holdTurn()
				}
			}
			if !a.finished && !a.failed && !a.held {
				a.progressAt.Store(monoNowNano())
			}
		}
	case a.remaining == 0:
		a.finished = true // no body, so no window
	case !req.ExpectContinue && a.remaining <= streamWindow && int64(len(a.smallBody)) == a.remaining:
		a.progressAt.Store(0)
		a.smallReader.Reset(a.smallBody)
		a.remaining = 0
		a.finished = true
		a.hasSmallBody = true
		a.consumed.Store(true)
	case !req.ExpectContinue && a.remaining <= streamWindow && int64(hc.conn.InboundBuffered()) >= a.remaining:
		a.progressAt.Store(0)
		// Small fixed-length body already buffered whole in stateBody: detach
		// the pooled inbound buffer zero-copy when supported (e.g. TLS), or
		// copy into reusable smallBody, skipping streamBody/mutex/condvar.
		need := int(a.remaining)
		if det, ok := hc.conn.(readcontrol.InboundDetacher); ok {
			if buf, view, detached := det.DetachInbound(need); detached {
				a.bodyBuf = buf
				a.smallReader.Reset(view)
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
		a.smallReader.Reset(a.smallBody)
		a.remaining = 0
		a.finished = true
		a.hasSmallBody = true
		a.consumed.Store(true)
	default:
		a.consumed.Store(false)
		a.progressAt.Store(0)
		a.body = newStreamBody(hc.conn)
		hc.stream = a
		if !req.ExpectContinue && int64(hc.conn.InboundBuffered()) < a.remaining {
			// Still arriving: the body timeout counts from here. A body
			// already inbound whole is produced on this turn and needs no
			// clock.
			a.progressAt.Store(monoNowNano())
		}
	}
	inb := hc.conn.InboundBuffered()
	if a.finished {
		if inb == 0 && !hc.aheadHeld {
			if hc.unidledReqs != 0 {
				hc.unidledReqs = 0
			}
		} else {
			nReqs := uint16(1)
			if a.batchCount > 1 {
				nReqs = uint16(a.batchCount)
			}
			if uint32(hc.unidledReqs)+uint32(nReqs) > 0xffff {
				hc.unidledReqs = 0xffff
			} else {
				hc.unidledReqs += nReqs
			}
			if (hc.unidledReqs >= maxUnidledPipelineReqs && inb > 0) || hc.unidledReqs > maxUnidledPipelineReqs {
				a.pipelineCapped = true
				if a.batchCount <= 1 {
					req.Close = true
				}
				hc.pauseReadAhead()
				if inb > 0 && req.Method != MethodConnect && !req.Upgrade {
					_, _ = hc.conn.Discard(inb)
				}
			} else if inb > hc.readAheadBound() {
				// Keep reads paused before this turn returns (notably on an
				// ioEventResume turn) so already-buffered pipelined requests
				// drain without triggering an extra socket readRound per batch.
				hc.pauseReadAhead()
				hc.aheadHeld = true
			}
		}
	} else {
		if hc.unidledReqs != 0 {
			hc.unidledReqs = 0
		}
		if hc.aheadHeld {
			hc.aheadHeld = false
		}
	}
	if !a.finished || inb > 0 {
		hc.asyncPhase.Store(asyncNeedWake)
	} else {
		hc.asyncPhase.Store(asyncRunning)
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
		deepPipeline := (a.batchCount >= maxPipelineBatch && inb > 0) || hc.unidledReqs > maxPipelineBatch
		if (!a.finished && !a.failed) || deepPipeline {
			sp := hc.srv.ensureStreamPool()
			if hc.poolKeyed.Load() && hc.streamKeyed.CompareAndSwap(false, true) {
				sp.AddKey()
			}
			sp.Submit(a)
		} else {
			hc.srv.pool.Submit(a)
		}
		return nil
	}
	if !hc.srv.exec.Submit(a) {
		// The executor refused the handler: release the async state and answer
		// 503, like uio closing a connection whose turn was refused.
		if a.batchCount > 1 {
			hc.turnReqs++
		}
		if a.body != nil {
			a.body.release()
		}
		hc.releaseReadAhead()
		hc.workerActive.Add(-1)
		hc.stream = nil
		hc.asyncPhase.Store(asyncIdle)
		a.recycleToPool()
		hc.replyError(StatusServiceUnavailable)
		return ErrUnsupported
	}
	return nil
}

// onAsyncRead runs on the turn while an async handler is in flight: it feeds
// body bytes into the window (for streaming requests), holds the connection's
// reads while the window is full, and finalizes once the handler signals done.
func (hc *httpConn) onAsyncRead() error {
	if hc.asyncFinished() {
		// Nothing reads the window any more: finalize rather than refill it.
		return hc.finalizeAsync()
	}
	a := hc.stream
	if a != nil && !a.finished && !a.failed {
		if a.held {
			// The handler drained the window and resumed reads: the time the
			// window was full does not count against the client.
			a.held = false
			a.progressAt.Store(monoNowNano())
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
			a.progressAt.Store(monoNowNano())
		}
		ended := a.remaining == 0
		if a.dec != nil {
			ended = a.dec.done
			if a.dec.err != nil {
				hc.failBody(a.dec.err)
			}
		}
		if !a.failed && !ended && hc.conn.InboundBuffered() == 0 && hc.peerReadEnded() {
			hc.failBody(io.ErrUnexpectedEOF)
		}
		switch {
		case a.failed:
			// failBody held the reads; nothing more to produce.
		case ended:
			a.body.finish()
			a.finished = true
		case full && !hc.asyncFinished():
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
	if a != nil && !a.finished && !a.failed && !a.held && !hc.retained.Load() {
		hc.scheduleWake()
	}
	if hc.asyncFinished() {
		return hc.finalizeAsync()
	}
	// Once the body is delivered (or no streaming body), bytes still arriving
	// are pipelined behind the pending response: mark asyncNeedWake so the
	// worker wakes us on completion (if it already finished in the race window,
	// finalize right away), and pause reads if pipelining passes the read-ahead bound.
	if (a == nil || a.finished) && !hc.retained.Load() {
		if (hc.conn.InboundBuffered() > 0 || hc.peerReadEnded()) && !hc.asyncPhase.CompareAndSwap(asyncRunning, asyncNeedWake) && hc.asyncFinished() {
			return hc.finalizeAsync()
		}
		hc.holdReadAhead(hc.asyncFinished)
	}
	return nil
}

// testHookAsyncHold runs on the turn between finding the window full and
// pausing the connection's reads. Tests use it to let the handler drain the
// window inside that gap.
var testHookAsyncHold atomic.Pointer[func()]

// asyncFinished reports whether the in-flight async handler has completed.
func (hc *httpConn) asyncFinished() bool {
	p := hc.asyncPhase.Load()
	return p == asyncIdle || p == asyncDone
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
	a := hc.stream
	if a == nil {
		return
	}
	a.failed = true
	a.body.fail(err)
	if !hc.retained.Load() {
		if n := hc.conn.InboundBuffered(); n > 0 {
			_, _ = hc.conn.Discard(n)
		}
		if !hc.asyncFinished() {
			a.body.holdFailed()
		}
	}
}

// finalizeAsync completes an async request after its handler finished.
func (hc *httpConn) finalizeAsync() error {
	phase := hc.asyncPhase.Load()
	outcome := hc.asyncOutcome.Load()
	if a := hc.stream; a != nil {
		hc.stream = nil
		switch {
		case a.abortedDeferred:
			// Panic after Defer(w): leave asyncState and its buffers to GC so
			// any goroutine spawned prior to the panic never observes recycling.
		case outcome == outcomeHijack:
			a.retireForHijack()
		default:
			a.recycleToPool()
		}
	}
	if phase == asyncIdle {
		if hc.conn.InboundBuffered() == 0 && hc.peerReadEnded() {
			hc.idle.Store(false)
			hc.closed = true
			_ = hc.conn.Close()
			return nil
		}
		// Fast keep-alive completion already recycled asyncState and recorded
		// hc.lastActive when the response ended; reset to stateHead without
		// restarting the idle clock so onTimer honors the true IdleTimeout.
		hc.state = stateHead
		hc.headSince, hc.bodySince = 0, 0
		if hc.aheadHeld {
			hc.aheadHeld = false
		}
		if hc.unidledReqs != 0 {
			hc.unidledReqs = 0
		}
		if hc.conn.InboundBuffered() == 0 {
			hc.scheduleWake()
		}
		return nil
	}
	hc.asyncPhase.Store(asyncIdle)
	switch outcome {
	case outcomeHijack:
		// Hijack/SwitchProtocols already marked retained, left Shutdown's
		// registry, and cleared HTTP deadlines before returning conn to the
		// driver; do not clear deadlines again after the driver may have set
		// its own.
		hc.closed = true
		_ = hc.conn.Wake() // drain bytes buffered after the handoff
		return nil
	case outcomeLingerUnread:
		// An unread request body must not be left to be parsed as the next
		// request (request smuggling). Half-close so the response is delivered,
		// then linger-drain inbound until the peer closes, like replyError.
		hc.dropWriteDeadline()
		hc.beginLinger(0)
		return nil
	case outcomeLingerHalfClose:
		// Paused-read half-close window expired on onTimer: close the socket
		// now that the final reply + FIN have had time to reach the peer.
		hc.dropWriteDeadline()
		hc.finishClose()
		return nil
	case outcomeClose:
		hc.finishClose()
		return nil
	}
	hc.awaitNext()
	return nil
}
