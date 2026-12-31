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
	"math"
	"math/bits"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urpc/uio/internal/shardpool"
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
	timerClaiming                      // 1: AfterFunc is arming the shard
	timerExpiredClaiming               // 2: shard popped entry while AfterFunc was still in timerClaiming
	timerArmed                         // 3: resting in timer shard
	timerReadyInServe                  // 4: expired (or delay<=0) before ServeHTTP returned
	timerDone                          // 5: request finished/aborted before executor queue
	timerQueued                        // 6: queued on server executor (>= timerQueued)
	timerExecuting                     // 7: worker claimed timerFn before calling it (>= timerQueued)
	timerCanceledQueued                // 8: finished/aborted while queued on executor (>= timerQueued)
)

// testHookAfterTimerClaim and testHookAfterWheelArm, when non-nil in tests,
// run inside Deferred.AfterFunc right after claiming timerClaiming and right
// after arming the shard respectively, pinning down concurrent Complete races
// deterministically without relying on scheduler timing.
var (
	testHookAfterTimerClaim atomic.Pointer[func()]
	testHookAfterWheelArm   atomic.Pointer[func()]
)

const (
	deferTimerShardBits    = 6
	deferTimerShardCount   = 1 << deferTimerShardBits // 64 shards; direct key mask preserves shardpool locality
	deferTimerDriverCount  = 8
	deferTimerShardsPerDr  = deferTimerShardCount / deferTimerDriverCount
	deferTimerPollInterval = 500 * time.Microsecond
	deferTimerTickShift    = 19 // 524,288 ns (~524.3µs) power-of-two bucket width avoids 64-bit integer division
	deferTimerBucketBits   = 12
	deferTimerBuckets      = 1 << deferTimerBucketBits // 4096 slots (~2.15s O(1) ring; longer delays use overflow heap)
	deferTimerBucketMask   = deferTimerBuckets - 1

	deferBucketNone     int32 = 0
	deferBucketOverflow int32 = -1
)

// deferTimerEntry is embedded in asyncState, carrying monotonic dueNano and
// intrusive ring/heap links without per-timer allocation or wall-clock drift.
type deferTimerEntry struct {
	next    *asyncState
	prev    *asyncState
	dueNano int64
	bucket  int32 // 0: disarmed, >0: ring slot + 1, -1: overflow min-heap
	heapIdx int32 // >0: overflow min-heap index + 1
}

type deferTimerRing struct {
	slots   [deferTimerBuckets]*asyncState
	summary [deferTimerBuckets / 64]uint64
}

// deferTimerShard is a monotonic hashed timing ring driven by a fixed-interval
// ticker rather than a kernel timerfd. Because the driver polls at a fixed
// cadence, the shard never needs to recompute or rescan for the exact earliest
// timestamp on arm/cancel/advance, and hasEntries only transitions on 0 <-> 1
// occupancy edges so steady-state traffic performs zero atomic stores on it.
//
// Invariant: all ticks <= cursor are 100% drained, and ring slots hold entries
// in (cursor, cursor+deferTimerBuckets-1] with no residue aliasing. Ticks
// strictly below nowTick are drained unconditionally without per-entry time
// comparisons; the partial current tick (nowTick) drains entries with
// dueNano <= nowNano in place so no callback ever fires early.
type deferTimerShard struct {
	mu         sync.Mutex
	hasEntries atomic.Bool
	driver     *deferTimerDriver
	ring       *deferTimerRing
	cursor     int64
	count      int
	overflow   []*asyncState
	_          [64]byte // isolate adjacent shard locks across spatial prefetcher pairs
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

func (sh *deferTimerShard) arm(a *asyncState, nowNano, dueNano int64) {
	sh.mu.Lock()
	r := sh.ring
	if r == nil {
		r = &deferTimerRing{}
		sh.ring = r
		sh.cursor = (nowNano >> deferTimerTickShift) - 1
	} else if sh.count == 0 {
		if base := (nowNano >> deferTimerTickShift) - 1; base > sh.cursor {
			sh.cursor = base
		}
	}
	if a.timerEntry.bucket != deferBucketNone {
		sh.detachLocked(r, a)
	}
	a.timerEntry.dueNano = dueNano
	wasEmpty := sh.count == 0
	sh.linkLocked(r, a)
	sh.count++
	if wasEmpty {
		sh.hasEntries.Store(true)
	}
	sh.mu.Unlock()
	if wasEmpty || !sh.driver.running.Load() {
		sh.driver.wake()
	}
}

func (sh *deferTimerShard) cancel(a *asyncState) bool {
	sh.mu.Lock()
	r := sh.ring
	if r == nil || a.timerEntry.bucket == deferBucketNone {
		sh.mu.Unlock()
		return false
	}
	removed := sh.detachLocked(r, a)
	if removed && sh.count == 0 {
		sh.hasEntries.Store(false)
	}
	sh.mu.Unlock()
	return removed
}

func (sh *deferTimerShard) linkLocked(r *deferTimerRing, a *asyncState) {
	dueTick := a.timerEntry.dueNano >> deferTimerTickShift
	if dueTick-sh.cursor >= deferTimerBuckets {
		a.timerEntry.bucket = deferBucketOverflow
		a.timerEntry.next, a.timerEntry.prev = nil, nil
		sh.heapPushLocked(a)
		return
	}
	if dueTick <= sh.cursor {
		dueTick = sh.cursor + 1
	}
	slot := int(dueTick & deferTimerBucketMask)
	a.timerEntry.bucket = int32(slot) + 1
	if head := r.slots[slot]; head != nil {
		head.timerEntry.prev = a
		a.timerEntry.next = head
	} else {
		a.timerEntry.next = nil
		r.summary[slot>>6] |= uint64(1) << (uint(slot) & 63)
	}
	a.timerEntry.prev = nil
	r.slots[slot] = a
}

func (sh *deferTimerShard) detachLocked(r *deferTimerRing, a *asyncState) bool {
	b := a.timerEntry.bucket
	switch b {
	case deferBucketNone:
		return false
	case deferBucketOverflow:
		if !sh.heapRemoveLocked(a) {
			a.timerEntry.bucket = deferBucketNone
			return false
		}
		a.timerEntry.bucket = deferBucketNone
		sh.count--
		return true
	default:
		slot := int(b - 1)
		prev := a.timerEntry.prev
		next := a.timerEntry.next
		if prev != nil {
			prev.timerEntry.next = next
		} else {
			r.slots[slot] = next
		}
		if next != nil {
			next.timerEntry.prev = prev
		}
		if r.slots[slot] == nil {
			r.summary[slot>>6] &^= uint64(1) << (uint(slot) & 63)
		}
		a.timerEntry.prev, a.timerEntry.next = nil, nil
		a.timerEntry.bucket = deferBucketNone
		sh.count--
		return true
	}
}

func (sh *deferTimerShard) advanceInto(nowNano int64, due []*asyncState) []*asyncState {
	sh.mu.Lock()
	r := sh.ring
	if r == nil || sh.count == 0 {
		sh.hasEntries.Store(false)
		sh.mu.Unlock()
		return due
	}
	nowTick := nowNano >> deferTimerTickShift
	fullTarget := nowTick - 1
	if span := fullTarget - sh.cursor; span > 0 {
		if span >= deferTimerBuckets {
			for word := range r.summary {
				occupied := r.summary[word]
				if occupied == 0 {
					continue
				}
				r.summary[word] = 0
				for occupied != 0 {
					bit := bits.TrailingZeros64(occupied)
					occupied &^= uint64(1) << bit
					due = sh.drainAllSlotLocked(r, word*64+bit, due)
				}
			}
			sh.cursor = fullTarget
		} else {
			for sh.cursor < fullTarget {
				sh.cursor++
				slot := int(sh.cursor & deferTimerBucketMask)
				if r.slots[slot] != nil {
					r.summary[slot>>6] &^= uint64(1) << (uint(slot) & 63)
					due = sh.drainAllSlotLocked(r, slot, due)
				}
			}
		}
	}
	if nowTick > sh.cursor {
		slot := int(nowTick & deferTimerBucketMask)
		if head := r.slots[slot]; head != nil {
			due = sh.drainDueSlotLocked(r, slot, head, nowNano, due)
		}
	}
	for len(sh.overflow) > 0 {
		top := sh.overflow[0]
		if top.timerEntry.dueNano > nowNano && (top.timerEntry.dueNano>>deferTimerTickShift)-sh.cursor >= deferTimerBuckets {
			break
		}
		sh.heapPopLocked()
		top.timerEntry.bucket = deferBucketNone
		if top.timerEntry.dueNano <= nowNano {
			sh.count--
			due = append(due, top)
		} else {
			sh.linkLocked(r, top)
		}
	}
	if sh.count == 0 {
		sh.hasEntries.Store(false)
	}
	sh.mu.Unlock()
	return due
}

func (sh *deferTimerShard) drainAllSlotLocked(r *deferTimerRing, slot int, due []*asyncState) []*asyncState {
	a := r.slots[slot]
	r.slots[slot] = nil
	for a != nil {
		next := a.timerEntry.next
		a.timerEntry.prev, a.timerEntry.next = nil, nil
		a.timerEntry.bucket = deferBucketNone
		sh.count--
		due = append(due, a)
		a = next
	}
	return due
}

func (sh *deferTimerShard) drainDueSlotLocked(r *deferTimerRing, slot int, head *asyncState, nowNano int64, due []*asyncState) []*asyncState {
	var keepHead, keepTail *asyncState
	for a := head; a != nil; {
		next := a.timerEntry.next
		if a.timerEntry.dueNano <= nowNano {
			a.timerEntry.prev, a.timerEntry.next = nil, nil
			a.timerEntry.bucket = deferBucketNone
			sh.count--
			due = append(due, a)
		} else {
			a.timerEntry.prev = keepTail
			a.timerEntry.next = nil
			if keepTail != nil {
				keepTail.timerEntry.next = a
			} else {
				keepHead = a
			}
			keepTail = a
		}
		a = next
	}
	r.slots[slot] = keepHead
	if keepHead == nil {
		r.summary[slot>>6] &^= uint64(1) << (uint(slot) & 63)
	}
	return due
}

func (sh *deferTimerShard) heapPushLocked(a *asyncState) {
	sh.overflow = append(sh.overflow, a)
	idx := len(sh.overflow) - 1
	a.timerEntry.heapIdx = int32(idx) + 1
	sh.heapUpLocked(idx)
}

func (sh *deferTimerShard) heapPopLocked() *asyncState {
	n := len(sh.overflow) - 1
	top := sh.overflow[0]
	if n > 0 {
		last := sh.overflow[n]
		sh.overflow[0] = last
		last.timerEntry.heapIdx = 1
		sh.overflow[n] = nil
		sh.overflow = sh.overflow[:n]
		sh.heapDownLocked(0)
	} else {
		sh.overflow[0] = nil
		sh.overflow = sh.overflow[:0]
	}
	top.timerEntry.heapIdx = 0
	return top
}

func (sh *deferTimerShard) heapRemoveLocked(a *asyncState) bool {
	idx := int(a.timerEntry.heapIdx) - 1
	if idx < 0 || idx >= len(sh.overflow) || sh.overflow[idx] != a {
		a.timerEntry.heapIdx = 0
		return false
	}
	n := len(sh.overflow) - 1
	if idx != n {
		last := sh.overflow[n]
		sh.overflow[idx] = last
		last.timerEntry.heapIdx = int32(idx) + 1
		sh.overflow[n] = nil
		sh.overflow = sh.overflow[:n]
		if !sh.heapDownLocked(idx) {
			sh.heapUpLocked(idx)
		}
	} else {
		sh.overflow[n] = nil
		sh.overflow = sh.overflow[:n]
	}
	a.timerEntry.heapIdx = 0
	return true
}

func (sh *deferTimerShard) heapUpLocked(i int) {
	for i > 0 {
		p := (i - 1) >> 1
		if sh.overflow[p].timerEntry.dueNano <= sh.overflow[i].timerEntry.dueNano {
			break
		}
		sh.overflow[p], sh.overflow[i] = sh.overflow[i], sh.overflow[p]
		sh.overflow[p].timerEntry.heapIdx = int32(p) + 1
		sh.overflow[i].timerEntry.heapIdx = int32(i) + 1
		i = p
	}
}

func (sh *deferTimerShard) heapDownLocked(i int) bool {
	start := i
	n := len(sh.overflow)
	for {
		l := i<<1 + 1
		if l >= n {
			break
		}
		smallest := l
		if r := l + 1; r < n && sh.overflow[r].timerEntry.dueNano < sh.overflow[l].timerEntry.dueNano {
			smallest = r
		}
		if sh.overflow[i].timerEntry.dueNano <= sh.overflow[smallest].timerEntry.dueNano {
			break
		}
		sh.overflow[i], sh.overflow[smallest] = sh.overflow[smallest], sh.overflow[i]
		sh.overflow[i].timerEntry.heapIdx = int32(i) + 1
		sh.overflow[smallest].timerEntry.heapIdx = int32(smallest) + 1
		i = smallest
	}
	return i > start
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
	ticker := time.NewTicker(deferTimerPollInterval)
	defer ticker.Stop()

	var due []*asyncState
	var batch []*asyncState
	idleTicks := 0

	for {
		<-ticker.C
		nowNano := monoNowNano()
		due = due[:0]
		anyArmed := false
		for _, sh := range d.shards {
			if !sh.hasEntries.Load() {
				continue
			}
			anyArmed = true
			due = sh.advanceInto(nowNano, due)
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
		// Dekker re-check: an arm that stored hasEntries=true right before
		// running became false saw running==true and started nothing.
		if !d.anyActive() || !d.running.CompareAndSwap(false, true) {
			return
		}
		idleTicks = 0
	}
}

func (d *deferTimerDriver) dispatchDue(due []*asyncState, batch []*asyncState) []*asyncState {
	var pool *shardpool.Pool[*asyncState]
	for _, a := range due {
		// Read timerSrv before onWheelExpire publishes timerQueued (after which a
		// concurrent Complete may recycle the owning httpConn).
		srv := a.timerSrv
		if srv == nil || !a.onWheelExpire() {
			continue
		}
		if srv.pool != nil {
			pool = srv.pool
			batch = append(batch, a)
		} else {
			srv.submitDeferredTimerCustom(a)
		}
	}
	if len(batch) > 0 {
		pool.SubmitBatch(batch)
		clear(batch)
		batch = batch[:0]
	}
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
	if hp := testHookAfterTimerClaim.Load(); hp != nil {
		(*hp)()
	}

	// Re-verify deferState after claiming in case Complete raced from another goroutine.
	ds = a.deferState.Load()
	if ds>>deferPhaseBits != d.gen || (ds&deferPhaseMask != deferArmed && ds&deferPhaseMask != deferWaiting) {
		a.abortClaimingTimer(d.gen)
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
	nowNano := monoNowNano()
	dueNano := nowNano + int64(delay)
	if dueNano < nowNano {
		dueNano = math.MaxInt64
	}
	sh.arm(a, nowNano, dueNano)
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
			sh.cancel(a)
			return false
		case timerExpiredClaiming:
			// Shard already popped the entry while AfterFunc was still claiming;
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

func (a *asyncState) abortClaimingTimer(gen uint64) {
	a.timerFn = nil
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

// onWheelExpire transitions an expired shard entry to either timerReadyInServe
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
			// shard expiry may now dispatch and complete a immediately.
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
					if sh == nil || !sh.cancel(a) {
						// advanceInto already popped a into due; retire a to GC
						// so dispatchDue never sees a recycled generation.
						a.abortedDeferred = true
					}
				} else {
					// Already popped by advanceInto (or delay <= 0); if it came
					// from a shard, due may still scan it before dropping it.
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
