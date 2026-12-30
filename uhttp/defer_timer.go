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
	"log"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urpc/uio/internal/shardpool"
	"github.com/urpc/uio/internal/timewheel"
)

// Deferred timer state packed into asyncState.timerState:
//
//	bits [63..5]: Deferred generation (matches Deferred.gen, 59 bits)
//	bit  [4]:     timerInServeBit (set while ServeHTTP is still unwinding)
//	bits [3..0]:  timerPhase
//
// Packing the ServeHTTP unwinding bit with the timer phase in one atomic word
// guarantees that an early expiry (or delay <= 0) never dispatches asyncState
// onto the executor while ServeHTTP and its middleware defer stack are still
// running on the initial worker.
const (
	timerPhaseBits  = 4
	timerPhaseMask  = (1 << timerPhaseBits) - 1
	timerInServeBit = uint64(1 << timerPhaseBits)
	timerGenShift   = timerPhaseBits + 1
)

const (
	timerIdle            uint64 = iota // 0: no active timer for this generation
	timerClaiming                      // 1: AfterFunc is arming the wheel
	timerExpiredClaiming               // 2: wheel popped entry while AfterFunc was still in timerClaiming
	timerArmed                         // 3: resting in timewheel
	timerReadyInServe                  // 4: expired (or delay<=0) before ServeHTTP returned
	timerDone                          // 5: request finished/aborted before executor queue
	timerQueued                        // 6: queued on server executor (>= timerQueued)
	timerExecuting                     // 7: worker claimed timerFn before calling it (>= timerQueued)
	timerCanceledQueued                // 8: finished/aborted while queued on executor (>= timerQueued)
)

// testHookAfterWheelArm, when non-nil in tests, runs inside Deferred.AfterFunc
// right after arming the wheel and before publishing timerArmed, pinning down
// early-expiry and concurrent-Complete races deterministically.
var testHookAfterWheelArm atomic.Pointer[func()]

const (
	deferTimerShardCount  = 64
	deferTimerDriverCount = 8
	deferTimerShardsPerDr = deferTimerShardCount / deferTimerDriverCount
	deferTimerTick        = 500 * time.Microsecond
	deferTimerBuckets     = 4096 // ~2.05s O(1) ring per shard; longer delays use overflow heap
)

type deferTimerShard struct {
	initOnce   sync.Once
	wheel      *timewheel.Wheel[*asyncState]
	driver     *deferTimerDriver
	hasEntries atomic.Bool
	_          [64]byte // isolate shard lock & atomic flag across cache lines
}

type deferTimerDriver struct {
	running atomic.Bool
	shards  []*deferTimerShard
	_       [64]byte
}

type deferTimerTable struct {
	shards  [deferTimerShardCount]deferTimerShard
	drivers [deferTimerDriverCount]deferTimerDriver
}

var globalDeferTimers = sync.OnceValue(func() *deferTimerTable {
	t := &deferTimerTable{}
	for g := range deferTimerDriverCount {
		drv := &t.drivers[g]
		start := g * deferTimerShardsPerDr
		sub := make([]*deferTimerShard, deferTimerShardsPerDr)
		for i := range deferTimerShardsPerDr {
			sh := &t.shards[start+i]
			sh.driver = drv
			sub[i] = sh
		}
		drv.shards = sub
	}
	return t
})

func (sh *deferTimerShard) ensureWheel() *timewheel.Wheel[*asyncState] {
	sh.initOnce.Do(func() {
		sh.wheel = timewheel.New[*asyncState](deferTimerTick, deferTimerBuckets, time.Now(), func(when time.Time) {
			// Invoked under wheel.mu whenever the earliest deadline moves.
			active := !when.IsZero()
			sh.hasEntries.Store(active)
			if active {
				sh.driver.wake()
			}
		})
	})
	return sh.wheel
}

func (sh *deferTimerShard) arm(now time.Time, e *timewheel.Entry[*asyncState], when time.Time) {
	sh.ensureWheel().ArmFrom(now, e, when, 0)
}

func (sh *deferTimerShard) cancel(e *timewheel.Entry[*asyncState]) bool {
	if w := sh.wheel; w != nil {
		return w.Cancel(e)
	}
	return false
}

func (d *deferTimerDriver) wake() {
	if !d.running.Load() && d.running.CompareAndSwap(false, true) {
		go d.loop()
	}
}

func (d *deferTimerDriver) anyActive() bool {
	for _, sh := range d.shards {
		if sh.hasEntries.Load() {
			return true
		}
	}
	return false
}

func (d *deferTimerDriver) loop() {
	ticker := time.NewTicker(deferTimerTick)
	defer ticker.Stop()

	var due []*timewheel.Entry[*asyncState]
	var batch []*asyncState
	idleTicks := 0

	for {
		<-ticker.C
		now := time.Now()
		due = due[:0]
		anyArmed := false
		for _, sh := range d.shards {
			if !sh.hasEntries.Load() {
				continue
			}
			anyArmed = true
			if w := sh.wheel; w != nil {
				due = w.AdvanceInto(now, due)
			}
		}
		if len(due) > 0 {
			idleTicks = 0
			batch = d.dispatchDue(due, batch[:0])
			clear(due)
			continue
		}
		if anyArmed || d.anyActive() {
			idleTicks = 0
			continue
		}
		// Keep the ticker warm across brief micro-gaps (~25ms), then exit
		// completely so idle servers hold zero background goroutines or timers.
		if idleTicks++; idleTicks < 50 {
			continue
		}
		d.running.Store(false)
		// Dekker re-check: an Arm that stored hasEntries=true right before
		// running became false saw running==true and started nothing.
		if !d.anyActive() || !d.running.CompareAndSwap(false, true) {
			return
		}
		idleTicks = 0
	}
}

func (d *deferTimerDriver) dispatchDue(due []*timewheel.Entry[*asyncState], batch []*asyncState) []*asyncState {
	var curPool *shardpool.Pool[*asyncState]
	flushBatch := func() {
		if len(batch) > 0 && curPool != nil {
			curPool.SubmitBatch(batch)
			clear(batch)
			batch = batch[:0]
		}
	}
	for _, e := range due {
		a := e.Val
		if a == nil {
			continue
		}
		// Read timerSrv before onWheelExpire publishes timerQueued (after which a
		// concurrent Complete may recycle the owning httpConn).
		srv := a.timerSrv
		if srv == nil || !a.onWheelExpire() {
			continue
		}
		if p := srv.pool; p != nil {
			if curPool != nil && curPool != p {
				flushBatch()
			}
			curPool = p
			batch = append(batch, a)
		} else {
			srv.submitDeferredTimerCustom(a)
		}
	}
	flushBatch()
	return batch
}

// AfterFunc schedules fn to run on the server's executor after at least delay
// has elapsed, without spawning a goroutine or allocating a timer node.
//
// It returns true if fn was scheduled, or false if d is zero/stale, fn is nil,
// Complete was already called, or another AfterFunc timer on d is currently
// pending.
//
// Contract:
//   - fn never runs before ServeHTTP returns, so middleware OnDefer hooks are
//     always registered before fn executes.
//   - If Complete is called (e.g. on client disconnect) or ServeHTTP panics
//     before the timer fires, the pending timer is canceled and fn does not run.
//   - Inside fn, the caller may arm another AfterFunc (chained delay) or call
//     d.Complete() to finalize the response.
func (d Deferred) AfterFunc(delay time.Duration, fn func()) bool {
	a := d.a
	if a == nil || d.gen == 0 || fn == nil {
		return false
	}
	ds := a.deferState.Load()
	if ds>>deferPhaseBits != d.gen {
		return false
	}
	if dp := ds & deferPhaseMask; dp != deferArmed && dp != deferWaiting {
		return false
	}

	// Claim the single inline timer slot for this Deferred generation.
	for {
		ts := a.timerState.Load()
		if ts>>timerGenShift != d.gen || ts&timerPhaseMask != timerIdle {
			return false
		}
		inServe := ts & timerInServeBit
		if a.timerState.CompareAndSwap(ts, (d.gen<<timerGenShift)|inServe|timerClaiming) {
			break
		}
	}

	// Re-verify deferState after claiming in case Complete raced from another goroutine.
	ds = a.deferState.Load()
	if ds>>deferPhaseBits != d.gen {
		a.abortClaimingTimer(d.gen, nil)
		return false
	}
	if dp := ds & deferPhaseMask; dp != deferArmed && dp != deferWaiting {
		a.abortClaimingTimer(d.gen, nil)
		return false
	}

	a.timerFn = fn

	if delay <= 0 {
		for {
			ts := a.timerState.Load()
			if ts>>timerGenShift != d.gen || ts&timerPhaseMask == timerDone {
				a.timerFn = nil
				return false
			}
			if ts&timerInServeBit != 0 {
				if a.timerState.CompareAndSwap(ts, (d.gen<<timerGenShift)|timerInServeBit|timerReadyInServe) {
					return true
				}
				continue
			}
			srv := a.timerSrv
			if a.timerState.CompareAndSwap(ts, (d.gen<<timerGenShift)|timerQueued) {
				return srv != nil && srv.submitDeferredTimer(a)
			}
		}
	}

	sh := &globalDeferTimers().shards[a.key&(deferTimerShardCount-1)]
	a.timerShard = sh
	now := time.Now()
	sh.arm(now, &a.timerEntry, now.Add(delay))
	if hp := testHookAfterWheelArm.Load(); hp != nil {
		(*hp)()
	}

	for {
		ts := a.timerState.Load()
		if ts>>timerGenShift != d.gen {
			return false
		}
		phase := ts & timerPhaseMask
		inServe := ts & timerInServeBit
		switch phase {
		case timerDone:
			// Complete/abort ran while sh.arm was in progress (marking a retired).
			a.timerFn = nil
			a.timerShard = nil
			sh.cancel(&a.timerEntry)
			return false
		case timerExpiredClaiming:
			// Wheel already popped the entry while AfterFunc was still claiming;
			// leaveServeForTimer never runs fn from timerExpiredClaiming, so only
			// this claiming goroutine transitions out of it.
			if inServe != 0 {
				if a.timerState.CompareAndSwap(ts, (d.gen<<timerGenShift)|timerInServeBit|timerReadyInServe) {
					return true
				}
				continue
			}
			srv := a.timerSrv
			if a.timerState.CompareAndSwap(ts, (d.gen<<timerGenShift)|timerQueued) {
				return srv != nil && srv.submitDeferredTimer(a)
			}
		case timerClaiming:
			if a.timerState.CompareAndSwap(ts, (d.gen<<timerGenShift)|inServe|timerArmed) {
				return true
			}
		default:
			return false
		}
	}
}

func (a *asyncState) abortClaimingTimer(gen uint64, sh *deferTimerShard) {
	a.timerFn = nil
	if sh != nil {
		sh.cancel(&a.timerEntry)
	}
	for {
		ts := a.timerState.Load()
		if ts>>timerGenShift != gen || ts&timerPhaseMask == timerDone {
			return
		}
		if a.timerState.CompareAndSwap(ts, (gen<<timerGenShift)|timerDone) {
			return
		}
	}
}

// onWheelExpire transitions an expired wheel entry to either timerReadyInServe
// (if ServeHTTP is still unwinding) or timerQueued (ready for executor batch).
func (a *asyncState) onWheelExpire() bool {
	for {
		ts := a.timerState.Load()
		gen := ts >> timerGenShift
		if gen == 0 {
			return false
		}
		phase := ts & timerPhaseMask
		inServe := ts & timerInServeBit
		switch phase {
		case timerClaiming:
			if a.timerState.CompareAndSwap(ts, (gen<<timerGenShift)|inServe|timerExpiredClaiming) {
				return false
			}
		case timerArmed:
			if inServe != 0 {
				if a.timerState.CompareAndSwap(ts, (gen<<timerGenShift)|timerInServeBit|timerReadyInServe) {
					return false
				}
				continue
			}
			if a.timerState.CompareAndSwap(ts, (gen<<timerGenShift)|timerQueued) {
				return true
			}
		default:
			return false
		}
	}
}

// leaveServeForTimer clears timerInServeBit once ServeHTTP has returned and
// deferState has transitioned to deferWaiting. If an AfterFunc timer already
// became ready while ServeHTTP was unwinding, it executes right here on the
// current worker without an extra queue hop.
func (a *asyncState) leaveServeForTimer(gen uint64) {
	for {
		ts := a.timerState.Load()
		if ts>>timerGenShift != gen || ts&timerInServeBit == 0 {
			return
		}
		if ts&timerPhaseMask == timerReadyInServe {
			next := (gen << timerGenShift) | timerQueued
			if a.timerState.CompareAndSwap(ts, next) {
				a.runDeferredTimer(next)
				return
			}
			continue
		}
		if a.timerState.CompareAndSwap(ts, ts&^timerInServeBit) {
			// Touch nothing on a after clearing timerInServeBit: a concurrent
			// wheel expiry may now dispatch and complete a immediately.
			return
		}
	}
}

// cancelDeferredTimer detaches any pending AfterFunc timer before a deferred
// request finalizes or aborts. In the rare race where a concurrent goroutine is
// mid-claim or the timer callback is already queued on the executor, it marks
// a.abortedDeferred so a is retired to GC rather than returned to asyncPool.
func (a *asyncState) cancelDeferredTimer(gen uint64) {
	for {
		ts := a.timerState.Load()
		if ts>>timerGenShift != gen {
			return
		}
		switch ts & timerPhaseMask {
		case timerDone, timerCanceledQueued:
			return
		case timerIdle:
			if a.timerState.CompareAndSwap(ts, (gen<<timerGenShift)|timerDone) {
				return
			}
		case timerArmed, timerReadyInServe:
			if a.timerState.CompareAndSwap(ts, (gen<<timerGenShift)|timerDone) {
				sh := a.timerShard
				a.timerFn = nil
				a.timerShard = nil
				if ts&timerPhaseMask == timerArmed {
					if sh == nil || !sh.cancel(&a.timerEntry) {
						// AdvanceInto already popped timerEntry into due; retire a
						// to GC so dispatchDue never sees a recycled generation.
						a.abortedDeferred = true
					}
				} else {
					// Already popped by AdvanceInto (or delay <= 0); if it came
					// from the wheel, due may still scan e.Val before dropping it.
					if sh != nil {
						a.abortedDeferred = true
					}
				}
				return
			}
		case timerClaiming, timerExpiredClaiming:
			if a.timerState.CompareAndSwap(ts, (gen<<timerGenShift)|timerDone) {
				a.abortedDeferred = true
				return
			}
		case timerQueued, timerExecuting:
			if a.timerState.CompareAndSwap(ts, (gen<<timerGenShift)|timerCanceledQueued) {
				a.abortedDeferred = true
				return
			}
		}
	}
}

func (s *Server) submitDeferredTimer(a *asyncState) bool {
	if s.pool != nil {
		s.pool.Submit(a)
		return true
	}
	return s.submitDeferredTimerCustom(a)
}

func (s *Server) submitDeferredTimerCustom(a *asyncState) bool {
	if s.exec != nil && s.exec.Submit(a) {
		return true
	}
	// Custom executor refused the scheduled timer callback: abort the deferred
	// request cleanly (without logging a fake handler panic) so the connection
	// is not stranded in deferWaiting.
	gen := a.timerState.Load() >> timerGenShift
	d := Deferred{a: a, gen: gen}
	d.abortTimer(nil, false)
	return false
}

func (a *asyncState) runDeferredTimer(ts uint64) {
	gen := ts >> timerGenShift
	for {
		if ts>>timerGenShift != gen || ts&timerPhaseMask != timerQueued {
			// Canceled while sitting in the executor queue (a was marked
			// abortedDeferred and left to GC); touch no non-atomic fields.
			return
		}
		if a.timerState.CompareAndSwap(ts, (gen<<timerGenShift)|timerExecuting) {
			break
		}
		ts = a.timerState.Load()
	}
	// Exclusive read/clear of timerFn while in timerExecuting (cancelDeferredTimer
	// never touches timerFn from timerQueued/timerExecuting).
	fn := a.timerFn
	a.timerFn = nil
	if !a.timerState.CompareAndSwap((gen<<timerGenShift)|timerExecuting, (gen<<timerGenShift)|timerIdle) {
		// Canceled via Complete/abort while in timerExecuting.
		return
	}
	if fn == nil {
		return
	}
	if ds := a.deferState.Load(); ds>>deferPhaseBits != gen || ds&deferPhaseMask != deferWaiting {
		return
	}
	d := Deferred{a: a, gen: gen}
	defer func() {
		if r := recover(); r != nil {
			d.abortTimer(r, true)
		}
	}()
	// Do not touch `a` directly after calling fn(): fn() ordinarily
	// calls d.Complete(), which recycles `a` into hc.cached / asyncPool.
	fn()
}

//go:noinline
func (d Deferred) abortTimer(recovered any, logPanic bool) {
	a := d.a
	if a == nil || d.gen == 0 {
		return
	}
	for {
		s := a.deferState.Load()
		if s>>deferPhaseBits != d.gen || s&deferPhaseMask != deferWaiting {
			// Already completed before the panic: log without touching recycled a.
			if logPanic && recovered != nil && recovered != ErrAbortHandler {
				const size = 64 << 10
				buf := make([]byte, size)
				buf = buf[:runtime.Stack(buf, false)]
				log.Printf("uhttp: panic in post-Complete Deferred.AfterFunc callback: %v\n%s", recovered, buf)
			}
			return
		}
		if a.deferState.CompareAndSwap(s, (d.gen<<deferPhaseBits)|deferFinalizing) {
			a.abortClaimedDeferred(d.gen, recovered, logPanic)
			return
		}
	}
}
