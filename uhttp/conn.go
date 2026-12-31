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
	"errors"
	"io"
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
	"github.com/urpc/uio/internal/plocal"
	"github.com/urpc/uio/internal/readcontrol"
	"github.com/urpc/uio/internal/writecontrol"
)

// rescueEpoch is the monotonic origin passed to shardpool.Pool.Rescue.
var rescueEpoch = time.Now()

type connState uint8

const (
	stateHead  connState = iota // accumulating the request head
	stateBody                   // waiting for a small fixed-length body (<= streamWindow) to be fully inbound
	stateAsync                  // async handler running; turn streams its body
)

// httpConn is one connection's HTTP state machine, reused across keep-alive
// requests. Idle connections carry only connection metadata; per-request
// buffers, parsed Request, responseWriter, and asyncState live in asyncPool and
// are borrowed only while a request is in flight so 1M+ idle connections retain
// minimal Go heap. Hot per-request fields are packed into the first two cache
// lines to minimize L1/L3 misses at 4k-32k active connections. Once the
// connection closes and no worker is active, it returns to connPool unless
// retained by a protocol handoff.
type httpConn struct {
	// Cache line 0 (0..63): shared turn + worker hot completion fields.
	srv          *Server
	conn         uio.Conn
	cached       *asyncState                // hot keep-alive connection's retained asyncState (synchronized by asyncPhase/workerActive)
	lastActive   atomic.Int64               // unix nano the connection opened or last ended a response
	wakeArmedDue atomic.Int64               // unix nano of the currently armed wake deadline (0: none)
	reqCtx       atomic.Pointer[reqContext] // lazily built Request.Context(); cancelled on handler return or close
	workerActive atomic.Int32               // 1 while an async worker runs, 0 otherwise
	asyncPhase   atomic.Uint32              // asyncIdle / asyncRunning / asyncNeedWake / asyncDone

	// Cache line 1 (64..127): hot turn parse/dispatch + worker fields (62B).
	pending     *asyncState // turn-owned pooled request state while accumulating head/body; nil when idle or dispatched
	stream      *asyncState // non-nil only while a streaming-body async request (body != nil) is in flight
	wdAt        atomic.Int64
	prevReqNano int64 // coarse unix nano of previous request end (0: first request; worker-owned)
	turnReqs    uint64
	headSince   int64 // unix nano a pending head's clock started (0: none)
	key         uint32 // executor shard key, stable for the connection's life
	state       connState
	closed      bool
	lingering   bool
	idle        atomic.Bool // keep-alive waiting (no request in flight)
	closedFlag  atomic.Bool // set in onClose before waking/ending writeGate
	retained    atomic.Bool // hijacked/tunneled: leave to GC rather than connPool
	unidledReqs uint16      // consecutive requests dispatched without inbound ever draining to idle
	aheadHeld   bool        // true after holdReadAhead paused socket reads until inbound fully drains

	// Cache line 2 (128..191): read-only parse metadata set once on open (64B).
	lim     limits
	remote  netip.AddrPort
	maxBody int64

	// Cold / rare fields (error reply, lingering, backpressure, timeouts,
	// registry, TLS state, connection context) — untouched on hot keep-alive.
	direct        writecontrol.DirectSender // non-nil on native sockets and single-layer DirectLayerWriter stacks (e.g. utls)
	respBuf       []byte                    // lazy error-reply buffer (only allocated on replyError)
	lingerDrained int                       // inbound bytes discarded while lingering
	lingerLimit   int                       // byte cap for lingering drain (0 = time-bounded only)
	asyncOutcome  atomic.Uint32             // outcomeKeepAlive / outcomeClose / outcomeHijack / outcomeLingerUnread
	gate          atomic.Pointer[writeGate] // lazily allocated only when outbound hits backpressure
	ahead         atomic.Pointer[readcontrol.Pause]
	outPause      atomic.Pointer[readcontrol.Pause]
	bodySince     int64 // unix nano of the turn that left a body incomplete (0: none)
	outPaused     atomic.Bool // true while stateHead holds reads for outbound pipeline backpressure
	outWatched    atomic.Bool // true once writecontrol.Watch is bound for layered outPause wakeups
	wdMu          sync.Mutex
	layered       bool        // true when conn wraps a layer stack (16 KiB TLS record coalescing)
	useOwned      bool        // true only on plain stdio connections where WriteOwned avoids a copy
	customWD      atomic.Bool // true while an active handler holds a custom SetWriteDeadline
	poolKeyed     atomic.Bool // true while counted in srv.pool via AddKey
	streamKeyed   atomic.Bool // true while counted in srv.streamPool via AddKey
	gateWatched   atomic.Bool // true once writecontrol.Watch is bound for layered writeGate wakeups
	peerEOF       atomic.Bool // latched on turn when StateReadEnded is observed (safe off-turn read)
	registered    bool
	prev, next    *httpConn
	selfBox       *any
	tlsState      atomic.Pointer[tls.ConnectionState]
	connCtx       context.Context
}

// pooledHTTPConn co-allocates an immutable userdata box alongside httpConn.
// Keeping box outside httpConn ensures recycle()'s struct reset never writes
// to the box, so concurrent readers of Conn.Userdata never race with recycle.
type pooledHTTPConn struct {
	box  any
	conn httpConn
}

// connPool recycles lightweight idle connection state between connections,
// fronted by a per-P plocal.Cache to eliminate cross-P sync.Pool churn under
// high connection-turnover workloads (e.g. limited-conn).
var connPool plocal.Cache[*httpConn]

func init() {
	connPool.Init(func() *httpConn {
		p := &pooledHTTPConn{}
		p.box = &p.conn
		p.conn.selfBox = &p.box
		return &p.conn
	})
}

// maxPooledBuffer bounds the head and response buffers a recycled connection
// keeps: one that grew past it for a large head goes, so the pool does not
// hold onto its peak.
const maxPooledBuffer = 64 << 10

// maxUnidledPipelineReqs caps consecutive pipelined requests served on one
// keep-alive connection without its inbound stream ever draining to idle.
// Bounded pipelining bursts drain inbound between bursts and reset unidledReqs;
// an unpaced stream that never drains closes cleanly with Connection: close
// (RFC 9112 §9.6) instead of filling megabytes of kernel TCP socket buffers.
const maxUnidledPipelineReqs = 256

func connKey(hc *httpConn) uint32 {
	// Mix the heap address with a 64-bit golden-ratio multiplier so allocator
	// size-class alignment spreads evenly across registry and executor shards
	// without a shared atomic counter.
	p := uint64(uintptr(unsafe.Pointer(hc)))
	return uint32(((p >> 6) * 0x9e3779b97f4a7c15) >> 32)
}

func newHTTPConn(srv *Server, c uio.Conn) *httpConn {
	hc := connPool.Get()
	hc.srv, hc.conn = srv, c
	hc.direct = writecontrol.DirectSenderOf(c)
	_, hc.layered = c.(interface{ Unwrap() uio.Conn })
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
		nowNano = monoNowNano()
	}
	hc.headSince = nowNano
	hc.idle.Store(true)
	hc.lastActive.Store(nowNano)
	if headerTimeout > 0 {
		due := nowNano + int64(headerTimeout) + hc.wakeJitter(headerTimeout)
		hc.wakeArmedDue.Store(due)
		_ = hc.conn.SetWakeDeadline(monoDeadlineTime(due))
	} else if idleTimeout > 0 {
		due := nowNano + int64(idleTimeout) + hc.wakeJitter(idleTimeout)
		hc.wakeArmedDue.Store(due)
		_ = hc.conn.SetWakeDeadline(monoDeadlineTime(due))
	}
	return hc
}

// getTLSState lazily resolves and caches the connection's TLS state only when
// a handler reads Request.TLS(), avoiding a ~200B heap copy per idle TLS conn.
func (hc *httpConn) getTLSState() *tls.ConnectionState {
	if !hc.layered {
		return nil
	}
	if cs := hc.tlsState.Load(); cs != nil {
		return cs
	}
	if tl, ok := uio.FindLayer[interface{ State() tls.ConnectionState }](hc.conn); ok {
		cs := tl.State()
		if hc.tlsState.CompareAndSwap(nil, &cs) {
			return &cs
		}
		return hc.tlsState.Load()
	}
	return nil
}

// ensureWriteGate lazily creates hc.gate only when an async write actually
// hits outbound backpressure, keeping idle and un-stalled connections gate-free.
func (hc *httpConn) ensureWriteGate() *writeGate {
	if g := hc.gate.Load(); g != nil {
		return g
	}
	g := newWriteGate(hc, hc.srv.ev.MaxOutboundBuffered)
	if hc.gate.CompareAndSwap(nil, g) {
		if hc.closedFlag.Load() {
			g.end()
		}
		return g
	}
	return hc.gate.Load()
}

func (hc *httpConn) acquirePending() *asyncState {
	if hc.pending == nil {
		if a := hc.cached; a != nil {
			hc.cached = nil
			a.head = a.head[:0]
			a.smallBody = a.smallBody[:0]
			a.inlineBody = false
			hc.pending = a
		} else {
			hc.pending = acquireAsyncState(hc)
		}
	}
	return hc.pending
}

func (hc *httpConn) releasePending() {
	if a := hc.pending; a != nil {
		hc.pending = nil
		a.recycleToPool()
	}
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
		return hc.stream.bodyDue(hc.srv.opts.bodyTimeout())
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
	if hc.lingering {
		return
	}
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
	_ = hc.conn.SetWakeDeadline(monoDeadlineTime(due))
}

// armLingerWake bounds the drain after an error reply; the lingering state is
// ended only by the timer or the peer's close.
func (hc *httpConn) armLingerWake() {
	due := monoNowNano() + int64(lingerTimeout)
	hc.wakeArmedDue.Store(due)
	_ = hc.conn.SetWakeDeadline(monoDeadlineTime(due))
}

// onRead drives the state machine while inbound data is available. Every
// protocol error is answered by replyError (which enters lingering); onRead
// then returns nil so uio does not close the connection out from under the
// lingering drain.
func (hc *httpConn) onRead() error {
	if hc.retained.Load() {
		// A handler that hijacked after draining a streaming body leaves
		// hc.stream attached until the turn wakes; retire it now instead of
		// holding pooled buffers until onClose.
		if hc.stream != nil && hc.asyncFinished() {
			a := hc.stream
			hc.stream = nil
			if !a.abortedDeferred {
				a.retireForHijack()
			}
			hc.asyncPhase.Store(asyncIdle)
			hc.closed = true
		}
		return nil
	}
	if hc.closed {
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
			now := int64(time.Since(rescueEpoch))
			rescued := hc.srv.pool.Rescue(now)
			if sp := hc.srv.streamPool.Load(); sp != nil && sp.Rescue(now) {
				rescued = true
			}
			if rescued {
				runtime.Gosched()
			}
		}
	}
	return err
}

func (hc *httpConn) peerReadEnded() bool {
	if hc.conn != nil && hc.conn.State()&uio.StateReadEnded != 0 {
		hc.peerEOF.Store(true)
		return true
	}
	return false
}

func (hc *httpConn) onReadLoop() error {
	for !hc.closed && !hc.lingering {
		switch hc.state {
		case stateHead:
			if hc.holdOutboundBackpressure() {
				return nil
			}
			if hc.pending == nil || len(hc.pending.head) == 0 {
				chunk := hc.conn.PeekChunk()
				if len(chunk) == 0 {
					if hc.aheadHeld {
						hc.aheadHeld = false
					}
					if hc.unidledReqs != 0 {
						hc.unidledReqs = 0
					}
					if hc.peerReadEnded() {
						hc.idle.Store(false)
						hc.closed = true
						_ = hc.conn.Close()
						return nil
					}
					hc.scheduleWake()
					return nil
				}
				if len(chunk) <= min(4096, hc.lim.maxHeaderBytes) {
					// Single-pass owned parse when the inbound chunk is small:
					// copies once into a.head and parses in one scan, avoiding
					// the CRLFCRLF pre-scan + second parse pass.
					a := hc.acquirePending()
					a.head = append(a.head[:0], chunk...)
					a.req.reset(hc.remote)
					consumed, complete, err := tryParseHead(a.head, &a.req, hc.lim)
					if err != nil {
						hc.releasePending()
						hc.handleParseError(err)
						return nil
					}
					if complete {
						totalConsumed := consumed
						hadMoreInChunk := consumed < len(a.head)
						if hadMoreInChunk {
							if canPipelineBatch(&a.req) && !hc.srv.shuttingDown.Load() {
								a.batchCount = 1
								a.batchEnds[0] = uint32(consumed)
								totalConsumed = hc.collectPipelineFromHead(a, consumed)
							} else if !a.req.ExpectContinue && !a.req.Upgrade && a.req.Method != MethodConnect {
								if a.req.Chunked {
									if out, bodyConsumed, ok := tryDecodeInlineChunked(a.head[consumed:], a.smallBody, hc.maxBody); ok {
										a.req.head = a.head[:consumed]
										a.smallBody = out
										a.smallReader.Reset(out)
										a.inlineBody = true
										totalConsumed = consumed + bodyConsumed
										a.head = a.head[:consumed]
									}
								} else if cl := a.req.ContentLength; cl > 0 && cl <= hc.maxBody && cl <= streamWindow && int64(len(a.head)-consumed) >= cl {
									bodyEnd := consumed + int(cl)
									a.req.head = a.head[:consumed]
									a.smallReader.Reset(a.head[consumed:bodyEnd])
									a.inlineBody = true
									totalConsumed = bodyEnd
									a.head = a.head[:bodyEnd]
								}
							}
						}
						if !a.inlineBody {
							a.head = a.head[:totalConsumed]
						}
						_, _ = hc.conn.Discard(totalConsumed)
						hc.headSince = 0
						if err := hc.finishStartRequest(hadMoreInChunk && !a.inlineBody); err != nil {
							return nil
						}
						continue
					}
					// Incomplete head: discard the bytes now owned in a.head and
					// let accumulateHead gather the rest on future reads.
					_, _ = hc.conn.Discard(len(chunk))
				}
			}
			done, err := hc.accumulateHead()
			if err != nil {
				return nil
			}
			if !done {
				if hc.peerReadEnded() && hc.conn.InboundBuffered() == 0 {
					if hc.lenHead() == 0 {
						hc.idle.Store(false)
						hc.closed = true
						_ = hc.conn.Close()
						return nil
					}
					hc.releasePending()
					hc.handleParseError(io.ErrUnexpectedEOF)
					return nil
				}
				if hc.headSince == 0 && hc.lenHead() > 0 {
					// A head's first bytes start its clock. A turn that
					// brought none leaves the connection to the idle clock.
					hc.headSince = nowNanoFor(hc.srv.opts.headerTimeout())
				}
				hc.scheduleWake() // need more head bytes
				hc.idle.Store(true)
				if hc.srv.shuttingDown.Load() {
					hc.idle.Store(false)
					hc.releasePending()
					hc.closed = true
					_ = hc.conn.Close()
				}
				return nil
			}
			hc.headSince = 0
			if err := hc.startRequest(); err != nil {
				return nil
			}
		case stateBody:
			if !hc.accumulateBody() {
				if hc.peerReadEnded() {
					hc.releasePending()
					hc.handleParseError(io.ErrUnexpectedEOF)
					return nil
				}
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

// accumulateHead copies inbound head bytes into hc.pending.head until CRLFCRLF,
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
		a := hc.acquirePending()
		var n int
		if len(a.head) == 0 {
			if idx := bytes.Index(chunk, crlf2); idx >= 0 {
				n = idx + 4
			} else {
				n = -1
			}
		} else {
			// The prior head holds no terminator; its last <=3 bytes may
			// complete a CRLFCRLF that spans into this chunk.
			overlap := a.head
			if len(overlap) > 3 {
				overlap = overlap[len(overlap)-3:]
			}
			n = indexHeadEnd(overlap, chunk)
		}
		if n >= 0 {
			if len(a.head)+n > hc.lim.maxHeaderBytes {
				status := hc.oversizeHeadStatus(a.head, chunk[:n])
				hc.releasePending()
				hc.replyError(status)
				return false, ErrHeaderTooLarge
			}
			a.head = append(a.head, chunk[:n]...)
			_, _ = hc.conn.Discard(n)
			return true, nil
		}
		// No terminator yet: accumulate the whole chunk, bounded by the cap.
		if len(a.head)+len(chunk) > hc.lim.maxHeaderBytes {
			status := hc.oversizeHeadStatus(a.head, chunk)
			hc.releasePending()
			hc.replyError(status)
			return false, ErrHeaderTooLarge
		}
		a.head = append(a.head, chunk...)
		_, _ = hc.conn.Discard(len(chunk))
	}
}

// oversizeHeadStatus chooses the HTTP status when a head overflows
// maxHeaderBytes: if the first line has not even finished a reasonable method
// token (no SP or CRLF in the first 64 bytes), reply 400 (Bad Request) rather
// than 431 (Request Header Fields Too Large).
func (hc *httpConn) oversizeHeadStatus(head, next []byte) int {
	var prefix [64]byte
	k := copy(prefix[:], head)
	if k < len(prefix) {
		k += copy(prefix[k:], next)
	}
	if k == len(prefix) && bytes.IndexByte(prefix[:], ' ') < 0 && bytes.IndexByte(prefix[:], '\n') < 0 {
		return StatusBadRequest
	}
	return StatusHeaderTooLarge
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

// canPipelineBatch reports whether a parsed request can share one async task
// with adjacent complete bodyless HTTP/1.1 keep-alive requests already buffered.
func canPipelineBatch(req *Request) bool {
	return !req.hasBody() && !req.Close && !req.Upgrade &&
		!req.ExpectContinue && req.Method != MethodConnect && req.ProtoMinor == 1
}

// collectPipelineFromHead scans complete bodyless HTTP/1.1 keep-alive requests
// already copied into a.head[off:] and records their end offsets in a.batchEnds.
func (hc *httpConn) collectPipelineFromHead(a *asyncState, off int) int {
	var probe Request
	kv := a.probeKV
	if kv == nil {
		kv = make([]headerKV, 0, 8)
	}
	for a.batchCount < maxPipelineBatch && off < len(a.head) {
		probe.reset(hc.remote)
		probe.Header.kv = kv[:0]
		n, ok, err := tryParseHead(a.head[off:], &probe, hc.lim)
		kv = probe.Header.kv
		if err != nil || !ok || !canPipelineBatch(&probe) {
			break
		}
		off += n
		a.batchEnds[a.batchCount] = uint32(off)
		a.batchCount++
	}
	clear(kv[:cap(kv)])
	a.probeKV = kv[:0]
	return off
}

// collectPipelineFromConn peeks additional complete bodyless HTTP/1.1 keep-alive
// requests waiting in hc.conn (e.g. when a large pipeline exceeded the 4 KiB
// single-pass chunk cap or spanned two inbound chunks) and appends them to a.head.
func (hc *httpConn) collectPipelineFromConn(a *asyncState) {
	var probe Request
	kv := a.probeKV
	if kv == nil {
		kv = make([]headerKV, 0, 8)
	}
	for a.batchCount < maxPipelineBatch {
		chunk := hc.conn.PeekChunk()
		if len(chunk) == 0 {
			break
		}
		off := 0
		added := 0
		base := len(a.head)
		for a.batchCount+added < maxPipelineBatch && off < len(chunk) {
			probe.reset(hc.remote)
			probe.Header.kv = kv[:0]
			n, ok, err := tryParseHead(chunk[off:], &probe, hc.lim)
			kv = probe.Header.kv
			if err != nil || !ok || !canPipelineBatch(&probe) || base+off+n > maxPooledBuffer {
				break
			}
			off += n
			a.batchEnds[a.batchCount+added] = uint32(base + off)
			added++
		}
		if added == 0 {
			break
		}
		a.head = append(a.head, chunk[:off]...)
		_, _ = hc.conn.Discard(off)
		a.batchCount += added
		if off < len(chunk) {
			break
		}
	}
	clear(kv[:cap(kv)])
	a.probeKV = kv[:0]
}

// startRequest parses the completed head and transitions to body wait or
// dispatch.
func (hc *httpConn) startRequest() error {
	a := hc.pending
	a.req.reset(hc.remote)
	if err := parseHead(a.head, &a.req, hc.lim); err != nil {
		hc.releasePending()
		hc.handleParseError(err)
		return err
	}
	return hc.finishStartRequest(true)
}

func (hc *httpConn) finishStartRequest(checkConnPipeline bool) error {
	a := hc.pending
	req := &a.req
	// If more pipelined requests may still be buffered on hc.conn (multi-chunk
	// or >4 KiB pipeline), fold up to maxPipelineBatch bodyless HTTP/1.1
	// keep-alive requests into one async task. Single-request fast-path turns
	// skip both InboundBuffered() and touching a.batchEnds.
	if checkConnPipeline && a.batchCount < maxPipelineBatch && hc.conn.InboundBuffered() > 0 && canPipelineBatch(req) && !hc.srv.shuttingDown.Load() {
		if a.batchCount == 0 {
			a.batchCount = 1
			a.batchEnds[0] = uint32(len(a.head))
		}
		hc.collectPipelineFromConn(a)
	}
	if a.batchCount > 1 {
		req.head = a.head[:a.batchEnds[0]]
		// Batched request counts are credited by runBatch/abortRun for the
		// exact number of requests actually executed (not skipped on early close).
	} else {
		if req.head == nil {
			req.head = a.head // zero-copy raw head for a protocol handoff
		}
		hc.turnReqs++
	}
	if a.inlineBody {
		return hc.dispatch()
	}

	// Reject an oversized declared body before acknowledging 100-continue, so a
	// known 413 is not preceded by a wasted 100 Continue.
	if !req.Chunked && req.ContentLength > hc.maxBody {
		hc.srv.stats.local().rejected.Add(1)
		hc.releasePending()
		hc.replyError(StatusContentTooLarge)
		return ErrBodyTooLarge
	}

	// 100-continue (RFC 9110 §10.1.1): dispatch now and send 100 lazily on the
	// handler's first body read, so the handler can reject (401/413/417) before
	// the client transmits the body.
	if req.ExpectContinue && req.hasBody() {
		return hc.dispatch()
	}

	// Stream bodies larger than the stream window and all chunked bodies from
	// the head. Smaller fixed-length bodies usually arrive with the head, and
	// waiting for them whole keeps a slow client from holding an executor worker.
	if req.Chunked || req.ContentLength > streamWindow {
		return hc.dispatch()
	}

	if req.ContentLength > 0 {
		// If the full body is already buffered, dispatch immediately so
		// dispatchAsync takes its zero-copy DetachInbound / smallBody fast path.
		if int64(hc.conn.InboundBuffered()) >= req.ContentLength {
			return hc.dispatch()
		}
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
		hc.wdAt.Store(max(int64(now.Sub(rescueEpoch))+1, 1))
		if hc.conn.OutboundBuffered() > 0 {
			_ = hc.conn.SetWriteDeadline(now.Add(d))
		} else {
			hc.wdAt.Store(0)
			hc.srv.activeWriteDeadlines.Add(-1)
		}
	}
	hc.wdMu.Unlock()
}

// readAheadBound returns the inbound buffer threshold past which reads pause
// while an async response is in flight: MaxHeaderBytes for ordinary requests,
// tightened to 4 KiB once sustained pipelining (>= maxPipelineBatch un-drained
// requests) is active.
func (hc *httpConn) readAheadBound() int {
	bound := hc.lim.maxHeaderBytes
	if hc.unidledReqs >= maxPipelineBatch {
		bound = min(4096, bound)
	}
	return bound
}

// holdReadAhead pauses input while a response is pending and the client has
// pipelined more than readAheadBound bytes. Those bytes wait for the response;
// pausing bounds per-connection inbound buffer growth under high-concurrency
// pipeline bursts without disturbing single-request large-header workloads.
// done reports the response's completion, checked again after the pause: a
// completion that came first has already released it, and a paused turn runs
// no OnRead to finalize.
func (hc *httpConn) holdReadAhead(done func() bool) {
	if hc.retained.Load() || hc.conn.InboundBuffered() <= hc.readAheadBound() {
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
	if done() || hc.retained.Load() {
		_ = p.Resume()
		return
	}
	hc.aheadHeld = true
}

// pauseReadAhead pauses inbound socket reads on the turn once a connection has
// already committed to closing after the current finished request/batch.
func (hc *httpConn) pauseReadAhead() {
	if hc.retained.Load() {
		return
	}
	p := hc.ahead.Load()
	if p == nil {
		p = readcontrol.NewPause(hc.conn)
		hc.ahead.Store(p)
	}
	_ = p.Pause()
}

// releaseReadAhead lets input flow again once the response completes. It runs
// before the completion's Wake on the handler's goroutine, so the turn that
// finalizes is not held.
func (hc *httpConn) releaseReadAhead() {
	if p := hc.ahead.Load(); p != nil {
		_ = p.Resume()
	}
}

// holdOutboundBackpressure pauses inbound reads before parsing or dispatching a
// new request on a keep-alive connection whose queued outbound responses
// already reached gateWindow/2, so a pipelining peer that stops reading applies
// TCP flow control on the event loop instead of parking executor workers in
// writeGate.wait. The inline guard skips interface calls on ordinary idle or
// drained keep-alive turns where neither pipelining nor a write deadline stands.
func (hc *httpConn) holdOutboundBackpressure() bool {
	if hc.unidledReqs == 0 && hc.wdAt.Load() == 0 {
		return false
	}
	return hc.pauseOutboundBackpressure()
}

//go:noinline
func (hc *httpConn) pauseOutboundBackpressure() bool {
	if hc.retained.Load() {
		return false
	}
	w := gateWindow(hc.srv.ev.MaxOutboundBuffered)
	if w <= 0 || hc.conn.OutboundBuffered() <= w/2 {
		return false
	}
	p := hc.outPause.Load()
	if p == nil {
		p = readcontrol.NewPause(hc.conn)
		if !hc.outPause.CompareAndSwap(nil, p) {
			p = hc.outPause.Load()
		}
	}
	if hc.outPaused.CompareAndSwap(false, true) {
		hc.srv.activeWriteWaiters.Add(1)
	}
	if hc.layered && hc.outWatched.CompareAndSwap(false, true) {
		writecontrol.Watch(hc.conn, func(int) { hc.maybeReleaseOutboundBackpressure() })
	}
	_ = p.Pause()
	hc.armWriteDeadline()
	if hc.retained.Load() || hc.conn.OutboundBuffered() <= w/4 {
		hc.releaseOutboundBackpressure()
		return false
	}
	return true
}

func (hc *httpConn) maybeReleaseOutboundBackpressure() {
	if !hc.outPaused.Load() {
		return
	}
	w := gateWindow(hc.srv.ev.MaxOutboundBuffered)
	if w > 0 && hc.conn.OutboundBuffered() > w/4 && !hc.retained.Load() {
		return
	}
	hc.releaseOutboundBackpressure()
}

func (hc *httpConn) releaseOutboundBackpressure() {
	if hc.outPaused.CompareAndSwap(true, false) {
		hc.srv.activeWriteWaiters.Add(-1)
	}
	if p := hc.outPause.Load(); p != nil {
		_ = p.Resume()
	}
}

// testHookReadAhead runs on the turn between finding read-ahead over the bound
// and pausing for it. Tests use it to complete the response inside that gap.
var testHookReadAhead atomic.Pointer[func()]

// testHookArmIfQueuedFlush runs on the turn inside armIfQueued after confirming
// output is queued and before calling c.Flush(), allowing tests to complete an
// off-turn graceful Close inside that race window.
var testHookArmIfQueuedFlush atomic.Pointer[func()]

// armIfQueued starts the write deadline at the end of a turn that left output
// queued. A flush that stalls without sending anything reports nothing, so the
// write observer alone cannot arm it: a handler slower than the socket keeps
// draining the queue between reports, and the piece that finally blocks brings
// no report at all. One queue check per turn, not per write.
func (hc *httpConn) armIfQueued(c uio.Conn) error {
	// A hijacked or closing connection no longer belongs to HTTP: its driver
	// owns the deadlines now (Hijack/SwitchProtocols set retained; handOver sets
	// closed), and an off-turn graceful Close already runs under uio's linger
	// drain timer.
	if hc.closed || hc.retained.Load() || hc.customWD.Load() || c.State()&uio.StateClosing != 0 {
		return nil
	}
	if hc.srv.opts.writeTimeout() <= 0 || hc.wdAt.Load() != 0 || c.OutboundBuffered() == 0 {
		return nil
	}
	if hook := testHookArmIfQueuedFlush.Load(); hook != nil {
		(*hook)()
	}
	// On a native turn, writes produced during OnRead/OnTimer stay corked until
	// the turn flushes; flushing here sends the batch before checking the queue,
	// so a response that drains in one send never arms and immediately cancels
	// the write deadline timer. An off-turn graceful Close (e.g. Connection:
	// close or peerEOF completion) racing between the State check and Flush
	// makes Flush return net.ErrClosed; ignore it so OnRead/OnTimer does not
	// escalate the graceful drain into an immediate abort.
	if err := c.Flush(); err != nil {
		if errors.Is(err, net.ErrClosed) {
			return nil
		}
		return err
	}
	if c.State()&uio.StateClosing != 0 {
		return nil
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
	nowMono := max(int64(now.Sub(rescueEpoch))+1, 1)
	if at := hc.wdAt.Load(); at != 0 && time.Duration(nowMono-at) < d/8 {
		return
	}
	hc.wdMu.Lock()
	if hc.retained.Load() || hc.customWD.Load() {
		hc.wdMu.Unlock()
		return
	}
	if at := hc.wdAt.Load(); at == 0 || time.Duration(nowMono-at) >= d/8 {
		if at == 0 {
			hc.srv.activeWriteDeadlines.Add(1)
		}
		hc.wdAt.Store(nowMono)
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

// accumulateBody drains arriving bytes of a small fixed-length body
// (<= streamWindow) into pending.smallBody so transport EOF (StateReadEnded)
// is immediately observable under AllowHalfOpen when a peer truncates mid-body.
func (hc *httpConn) accumulateBody() bool {
	a := hc.pending
	if a == nil {
		return false
	}
	want := int(a.req.ContentLength)
	for len(a.smallBody) < want {
		chunk := hc.conn.PeekChunk()
		if len(chunk) == 0 {
			return false
		}
		need := want - len(a.smallBody)
		if len(chunk) > need {
			chunk = chunk[:need]
		}
		a.smallBody = append(a.smallBody, chunk...)
		_, _ = hc.conn.Discard(len(chunk))
	}
	return true
}

// dispatch hands a ready request to handleConnect (for CONNECT) or the server's
// Executor via dispatchAsync.
func (hc *httpConn) dispatch() error {
	if hc.idle.Load() {
		hc.idle.Store(false)
	}
	// CONNECT establishes a tunnel rather than a request/response exchange.
	if hc.pending.req.Method == MethodConnect {
		if hc.pending.req.hasBody() {
			hc.releasePending()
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
	hc.headSince, hc.bodySince = 0, 0
	if hc.srv.shuttingDown.Load() || (hc.conn.InboundBuffered() == 0 && hc.peerReadEnded()) {
		hc.idle.Store(false)
		hc.closed = true
		_ = hc.conn.Close()
		return
	}
	if hc.conn.InboundBuffered() > 0 {
		// Pipelined bytes are already waiting: stay non-idle and defer the
		// idle clock/wake update until the pipeline drains.
		return
	}
	if hc.aheadHeld {
		hc.aheadHeld = false
	}
	if hc.unidledReqs != 0 {
		hc.unidledReqs = 0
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
	lingerTimeout          = 2 * time.Second
	halfCloseLingerTimeout = 50 * time.Millisecond // pause-read half-close window so peer reads final reply + FIN without RST
	maxErrorLingerBytes    = 64 << 10              // cap lingering drain after protocol/limit errors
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
	// Pause inbound reads while the graceful close drains any queued reply,
	// so an active peer cannot keep pumping bytes through native readRound or
	// stdio readLoop while closeDraining waits for outbound bytes to retire.
	_ = readcontrol.NewPause(hc.conn).Pause()
	_ = hc.conn.Close()
}

// onTimer cuts a stalled head/body/idle phase, or ends a linger. The wake
// deadline is armed once per idle window (scheduleWake), so a firing timer
// first re-checks the state's own deadline: not expired means an earlier
// placeholder fired while the connection stayed busy, and the timer re-arms
// for the true deadline.
func (hc *httpConn) onTimer() error {
	prevDue := hc.wakeArmedDue.Swap(0)
	if hc.closed || hc.retained.Load() {
		return nil
	}
	if hc.lingering {
		hc.finishClose()
		return nil
	}
	if hc.state == stateAsync && hc.asyncFinished() {
		if hc.asyncPhase.Load() == asyncDone && hc.asyncOutcome.Load() == outcomeLingerHalfClose && prevDue != 0 && monoNowNano() < prevDue {
			// An earlier idle/header/body timer fired right as the worker
			// entered paused half-close: re-arm for the true half-close
			// deadline instead of closing early and risking TCP RST.
			hc.wakeArmedDue.Store(prevDue)
			_ = hc.conn.SetWakeDeadline(monoDeadlineTime(prevDue))
			return nil
		}
		// An idle async request skipped Wake() on completion; finalize it here
		// before evaluating IdleTimeout against hc.lastActive.
		if err := hc.finalizeAsync(); err != nil || hc.closed || hc.lingering {
			return err
		}
	}
	// On a read turn, uio runs OnTimer before OnRead with newly received socket
	// bytes already sitting in InboundBuffered(). Advance the parser through any
	// unpaused buffered input first so a complete request or body progress that
	// already arrived is never falsely reaped as a timeout.
	if hc.conn.InboundBuffered() > 0 && !hc.conn.ReadPaused() {
		if err := hc.onRead(); err != nil || hc.closed || hc.lingering {
			return err
		}
	}
	due := hc.wakeDue()
	if due == 0 {
		return nil // nothing pending: timeouts disabled or no phase deadline
	}
	if monoNowNano() < due {
		if hc.state == stateHead && hc.lenHead() == 0 {
			if a := hc.cached; a != nil {
				hc.cached = nil
				a.recycleToPool()
			}
		}
		hc.scheduleWake()
		return nil
	}
	hc.srv.stats.local().timeouts.Add(1)
	if hc.state == stateAsync {
		// The handler owns the response: its body read fails, and the
		// connection closes once it returns (the body was not read whole).
		hc.failBody(ErrBodyTimeout)
		hc.scheduleWake()
		if hc.asyncFinished() {
			return hc.finalizeAsync()
		}
		return nil
	}
	if hc.state == stateHead && hc.lenHead() == 0 {
		// Idle keep-alive expired.
		hc.closed = true
		_ = hc.conn.Close()
		return nil
	}
	hc.releasePending()
	hc.replyError(StatusRequestTimeout)
	return nil
}

func (hc *httpConn) lenHead() int {
	if hc.pending == nil {
		return 0
	}
	return len(hc.pending.head)
}

// recycle returns a closed connection's lightweight metadata struct to connPool.
func (hc *httpConn) recycle() {
	var errResp []byte
	if cap(hc.respBuf) > 0 && cap(hc.respBuf) <= maxPooledBuffer {
		errResp = hc.respBuf[:0]
	}
	selfBox := hc.selfBox
	*hc = httpConn{
		respBuf: errResp,
		selfBox: selfBox,
	}
	connPool.Put(hc)
}

func (hc *httpConn) releasePoolKey() {
	if hc.srv != nil && hc.srv.pool != nil && hc.poolKeyed.CompareAndSwap(true, false) {
		hc.srv.pool.RemoveKey()
	}
	if hc.srv != nil && hc.streamKeyed.CompareAndSwap(true, false) {
		if sp := hc.srv.streamPool.Load(); sp != nil {
			sp.RemoveKey()
		}
	}
}

// claimHandoff atomically claims hc.retained for protocol handoff (Hijack,
// SwitchProtocols, or CONNECT tunneling) so a concurrent panic-after-Defer
// teardown cannot close the connection after handoff succeeds.
func (hc *httpConn) claimHandoff() bool {
	if !hc.retained.CompareAndSwap(false, true) {
		return false
	}
	hc.releaseReadAhead()
	hc.releaseOutboundBackpressure()
	hc.srv.hasDrivers.Store(true)
	hc.srv.registry.remove(hc)
	hc.releasePoolKey()
	hc.releaseDeadlines()
	return true
}

// handOver ends HTTP on a connection from its own turn (CONNECT tunneling):
// marks the HTTP state closed and detaches ownership for the tunnel driver.
func (hc *httpConn) handOver() {
	hc.closed = true
	_ = hc.claimHandoff()
}

// onClose runs on the connection's final turn and reports whether hc is free to
// return to connPool (not retained by a handoff and no async worker active).
func (hc *httpConn) onClose() bool {
	hc.closed = true
	hc.closedFlag.Store(true)
	if hc.outPaused.CompareAndSwap(true, false) {
		hc.srv.activeWriteWaiters.Add(-1)
	}
	hc.releasePoolKey()
	hc.releasePending()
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
	// so hc can be safely recycled.
	busy := hc.workerActive.Load() != 0
	if busy {
		if prev := hc.reqCtx.Swap(closedReqCtx); prev != nil && prev != closedReqCtx {
			prev.cancel()
		}
		if a := hc.stream; a != nil && a.body != nil {
			a.body.fail(net.ErrClosed)
		}
		if g := hc.gate.Load(); g != nil {
			g.end()
		}
	} else {
		if a := hc.stream; a != nil {
			hc.stream = nil
			switch {
			case a.abortedDeferred:
				// Panic after Defer(w): leave asyncState to GC rather than
				// mutating or recycling it while a goroutine may still hold w/r.
			case hc.retained.Load():
				a.retireForHijack()
			default:
				a.recycleToPool()
			}
		}
		if a := hc.cached; a != nil {
			hc.cached = nil
			a.recycleToPool()
		}
	}
	return !hc.retained.Load() && !busy
}
