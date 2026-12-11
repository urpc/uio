//go:build (linux || darwin || netbsd || freebsd || openbsd || dragonfly) && !stdio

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

package uio

import (
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urpc/uio/internal/readcontrol"
	"github.com/urpc/uio/internal/timewheel"
	"github.com/urpc/uio/internal/writecontrol"
)

// wakeState is a connection's cold state: its wake timer — one entry on its
// loop's wheel — and the optional controls, endpoint driver and zero-copy
// state that share the allocation. The wheel's own membership is the timer's
// validity — Arm detaches before it re-arms, so a due entry the wheel reports
// is the deadline that was armed — and the wake turn's existing guards
// (isClosing, the held-read pause) carry the rest. The wheel's mutex
// serializes its lists; an atomic publication shares the cold allocation with
// optional flow-control state. A setter that loses the race with the close
// path — armed after the close's cancel ran — undoes itself by re-checking
// isClosing after the arm.
type wakeState struct {
	readControl  atomic.Pointer[readcontrol.Control]  // optional read control; shares cold allocation
	writeControl atomic.Pointer[writecontrol.Control] // optional write control; shares cold allocation
	armed        bool                                 // guarded by mu; see due
	driver       atomic.Pointer[any]                  // optional endpoint driver state
	zeroCopy     atomic.Pointer[zeroCopyState]        // SendFile and splice state, built on first use
	entry        *timewheel.Entry[*fdConn]
	// mu holds the wheel's arm and the mirror — armed, due and period — as
	// one step, so a setter and a consuming turn can never see the pair
	// split: a due published with a stale period would consume the timer as
	// a one-shot and stop an interval forever. Only conns that arm a wake
	// timer pay for any of this. The user callback never runs under mu.
	mu      sync.Mutex
	dueNano atomic.Int64 // atomic mirror of due (0 when unarmed) for lock-free fireWakeTimer check
	due     int64        // unix nanos; 0 is a legal deadline, so armed says whether one is set
	period  int64
	// drain bounds a graceful close's wait for its output to leave. It lives
	// on this lazily-allocated state, not the connection, so a connection
	// that never closes gracefully pays nothing. The pointer is set once, by
	// the close that claimed the drain, and swapped away by whatever ends it;
	// the record is read-only after that, so progress may reset the bound
	// from any goroutine without a lock.
	drain atomic.Pointer[drainBound]
}

// drainBound is a graceful close's timer and the span it waits for progress.
type drainBound struct {
	timer *time.Timer
	wait  time.Duration
}

// SetWakeDeadline arms the connection's wake timer for when; see the Conn
// interface for the contract. A zero time cancels.
func (conn *fdConn) SetWakeDeadline(when time.Time) error {
	if conn.isClosing() || conn.loop == nil {
		return net.ErrClosed
	}
	if when.IsZero() {
		conn.cancelWakeTimer()
		return nil
	}
	conn.armWake(when, 0)
	if conn.isClosing() {
		conn.cancelWakeTimer()
	}
	return nil
}

// SetWakeInterval arms the connection's wake timer to fire every interval;
// see the Conn interface for the contract. A zero or negative interval
// cancels.
func (conn *fdConn) SetWakeInterval(interval time.Duration) error {
	if conn.isClosing() || conn.loop == nil {
		return net.ErrClosed
	}
	if interval <= 0 {
		conn.cancelWakeTimer()
		return nil
	}
	conn.armWake(time.Now().Add(interval), interval)
	if conn.isClosing() {
		conn.cancelWakeTimer()
	}
	return nil
}

// wakeBundle co-allocates wakeState and its timewheel entry in one heap block
// while keeping wakeState itself within its 96-byte budget.
type wakeBundle struct {
	wake  wakeState
	entry timewheel.Entry[*fdConn]
}

// wakeState publishes fully initialized cold state once. CAS avoids taking
// submitMu from read-control setters called inside a connection callback.
func (conn *fdConn) wakeState() *wakeState {
	if w := conn.wake.Load(); w != nil {
		return w
	}
	b := &wakeBundle{entry: timewheel.Entry[*fdConn]{Val: conn}}
	b.wake.entry = &b.entry
	if conn.wake.CompareAndSwap(nil, &b.wake) {
		return &b.wake
	}
	return conn.wake.Load()
}

func (conn *fdConn) driverData() any {
	if w := conn.wake.Load(); w != nil {
		if d := w.driver.Load(); d != nil {
			return *d
		}
	}
	return nil
}

func (conn *fdConn) setDriverData(value any) {
	if value == nil {
		if w := conn.wake.Load(); w != nil {
			w.driver.Store(nil)
		}
		return
	}
	box := value
	conn.wakeState().driver.Store(&box)
}

// fireWakeTimer runs the connection's own timer callback when its deadline
// passed, computing due against the clock like a stack's takeDue does: an
// earlier wake or read runs it just the same. It costs nothing without an
// OnTimer. skipRead reports a close the timer callback made, which asked for
// no further callbacks on the connection.
func (conn *fdConn) fireWakeTimer() (skipRead bool, err error) {
	if conn.callbacks().onTimer == nil {
		return false, nil
	}
	wake := conn.wake.Load()
	if wake == nil {
		return false, nil
	}
	due := wake.dueNano.Load()
	if due == 0 {
		return false, nil
	}
	if wakeDeadlineFarFuture(due) {
		return false, nil
	}
	if monoNowNano() < due {
		return false, nil
	}
	wake.mu.Lock()
	now := monoNowNano()
	if !wake.armed || now < wake.due {
		wake.mu.Unlock()
		return false, nil
	}
	if wake.period > 0 {
		// Skip the missed periods arithmetically: a tight interval backed up
		// behind a long stall must not loop them off one by one.
		wake.due += ((now-wake.due)/wake.period + 1) * wake.period
		wake.dueNano.Store(max(wake.due, 1))
	} else {
		wake.armed = false
		wake.dueNano.Store(0)
	}
	wake.mu.Unlock()
	if conn.isClosing() {
		return false, nil
	}
	if err := conn.callbacks().onTimer(conn); err != nil {
		return true, err
	}
	return conn.isClosing(), nil
}

// armWake arms the wheel and sets the mirror as one step, so a concurrent
// setter or a consuming turn cannot split them.
func (conn *fdConn) armWake(when time.Time, every time.Duration) {
	w := conn.wakeState()
	due := monoDeadlineNano(when)
	anchored := monoTime(due)
	w.mu.Lock()
	w.armed, w.due, w.period = true, due, int64(every)
	w.dueNano.Store(due)
	conn.loop.wakeWheel().Arm(w.entry, anchored, every)
	w.mu.Unlock()
}

// cancelWakeTimer removes the entry from its wheel; the close path calls it
// once the connection's last flush has left, beside stopDeadlines. It reads
// loop.wake directly so closing a connection whose cold wakeState was allocated
// for read/write control or zero-copy never constructs a wheel or starts the
// coarse clock.
func (conn *fdConn) cancelWakeTimer() {
	wake := conn.wake.Load()
	if wake == nil || conn.loop == nil {
		return
	}
	wake.mu.Lock()
	wake.armed = false
	wake.dueNano.Store(0)
	if w := conn.loop.wake.Load(); w != nil {
		w.Cancel(wake.entry)
	}
	wake.mu.Unlock()
}

// expireWakeTimers collects the wheel's due deadlines and schedules each
// connection: datagram server children route through queuePeer onto the
// server's own turn, while stream/standalone connections are batched through
// ioPool.submitConnBatch (up to expireBatchLimit per batch). It runs on
// whichever waiter goroutine the armed kernel timer woke, or on the fallback
// runtime timer. A due entry of a closing connection is cancelled, not
// skipped: a periodic entry would otherwise re-arm itself forever.
func (loop *eventLoop) expireWakeTimers() {
	wheel := loop.wake.Load()
	if wheel == nil {
		return
	}
	nowMono := monoNowNano()
	advanceWakeCoarseNow(nowMono)
	// Waiters of one loop can expire at once, so the slices come from pools
	// rather than the loop; they go back cleared, holding no connection.
	buffer := dueEntries.Get().(*[]*timewheel.Entry[*fdConn])
	due := wheel.AdvanceInto(monoTime(nowMono), (*buffer)[:0])
	if len(due) > 0 {
		connsBuf := dueConns.Get().(*[]*fdConn)
		batch := (*connsBuf)[:0]
		flush := func() {
			if len(batch) == 0 {
				return
			}
			if !loop.ioPool.submitConnBatch(batch, nil) {
				for _, c := range batch {
					c.handleIOSubmitFailure(net.ErrClosed)
				}
			}
			clear(batch)
			batch = batch[:0]
		}
		for _, e := range due {
			conn := e.Val
			if conn.isClosing() {
				wheel.Cancel(e)
				continue
			}
			if conn.udp != nil && conn.udp.server != nil {
				conn.udp.server.queuePeer(conn, true)
				continue
			}
			if conn.noteIO(ioEventWake) {
				batch = append(batch, conn)
				if len(batch) >= expireBatchLimit {
					flush()
				}
			}
		}
		flush()
		*connsBuf = batch[:0]
		dueConns.Put(connsBuf)
	}
	clear(due)
	*buffer = due[:0]
	dueEntries.Put(buffer)
}

const expireBatchLimit = 256

// dueEntries recycles the slices expireWakeTimers collects into.
var dueEntries = sync.Pool{New: func() any {
	due := make([]*timewheel.Entry[*fdConn], 0, 64)
	return &due
}}

// dueConns recycles the connection slices expireWakeTimers hands to submitConnBatch.
var dueConns = sync.Pool{New: func() any {
	conns := make([]*fdConn, 0, 64)
	return &conns
}}

// Shared coarse clock for fireWakeTimer's and stack.takeDue's far-future fast
// path: started lazily when an Events-owned loop builds its wake wheel and
// stopped when the last such loop shuts down. Deadlines within
// wakeCoarseMargin of coarseNow always fall through to time.Now(), so
// sub-second timers stay exact while long idle/heartbeat deadlines skip vDSO
// clock_gettime on every OnRead turn. If the system wall clock jumps forward
// by more than wakeCoarseMargin, a fast-path check may lag by at most one
// wakeCoarseTick (250 ms) until the next ticker update; kernel timerfd /
// EVFILT_TIMER expiry still wakes the connection on schedule.
const (
	wakeCoarseTick   = 250 * time.Millisecond
	wakeCoarseMargin = time.Second
)

var (
	wakeCoarseNow  atomic.Int64
	wakeCoarseMu   sync.Mutex
	wakeCoarseRefs int
	wakeCoarseStop chan struct{}
	wakeCoarseDone chan struct{}
)

func wakeDeadlineFarFuture(dueNano int64) bool {
	coarse := wakeCoarseNow.Load()
	return coarse != 0 && dueNano > coarse && dueNano-coarse > int64(wakeCoarseMargin)
}

// advanceWakeCoarseNow moves wakeCoarseNow forward monotonically while the
// coarse clock is active (non-zero). Using CAS prevents a late fallback
// expireWakeTimers from resurrecting wakeCoarseNow after releaseWakeCoarseClock
// zeroed it, or moving it backward across concurrent loops.
func advanceWakeCoarseNow(ns int64) {
	for {
		cur := wakeCoarseNow.Load()
		if cur == 0 || ns <= cur {
			return
		}
		if wakeCoarseNow.CompareAndSwap(cur, ns) {
			return
		}
	}
}

func acquireWakeCoarseClock() {
	wakeCoarseMu.Lock()
	if wakeCoarseRefs == 0 {
		wakeCoarseNow.Store(monoNowNano())
		stop := make(chan struct{})
		done := make(chan struct{})
		wakeCoarseStop = stop
		wakeCoarseDone = done
		go runWakeCoarseClock(stop, done)
	}
	wakeCoarseRefs++
	wakeCoarseMu.Unlock()
}

func releaseWakeCoarseClock() {
	wakeCoarseMu.Lock()
	wakeCoarseRefs--
	var done chan struct{}
	if wakeCoarseRefs == 0 {
		close(wakeCoarseStop)
		done = wakeCoarseDone
		wakeCoarseStop, wakeCoarseDone = nil, nil
	}
	wakeCoarseMu.Unlock()
	if done != nil {
		<-done
		wakeCoarseMu.Lock()
		if wakeCoarseRefs == 0 {
			wakeCoarseNow.Store(0)
		}
		wakeCoarseMu.Unlock()
	}
}

func runWakeCoarseClock(stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(wakeCoarseTick)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			advanceWakeCoarseNow(monoNowNano())
		}
	}
}

// wakeWheel returns the loop's wheel, built on first use: a loop whose
// connections arm no wake timers holds none. The wheel pointer is published
// atomically so steady-state arm/cancel/expire paths never touch wakeMu. The
// fallback timer a loop without kernel timers uses lives under wakeMu, so a
// runtime-timer wake and the wheel it serves cannot cross.
func (loop *eventLoop) wakeWheel() *timewheel.Wheel[*fdConn] {
	if w := loop.wake.Load(); w != nil {
		return w
	}
	loop.wakeMu.Lock()
	defer loop.wakeMu.Unlock()
	if w := loop.wake.Load(); w != nil {
		return w
	}
	if !loop.wakeClockHeld && !loop.wakeClockClosed && loop.events != nil && len(loop.events.loops) > 0 && !loop.stopping.Load() {
		acquireWakeCoarseClock()
		loop.wakeClockHeld = true
	}
	w := timewheel.New[*fdConn](wheelTick, wheelBuckets, monoTime(monoNowNano()), loop.armWakeTimerLocked)
	loop.wake.Store(w)
	return w
}

// armWakeTimerLocked aims the kernel timer that wakes the loop at the
// wheel's earliest deadline — a timerfd on epoll, an EVFILT_TIMER kevent on
// kqueue — whose expiry arrives through the poller's wait like any
// readiness; a poller with no kernel timer falls back to a runtime timer
// with the same wake. A deadline already past still arms the timer at the
// retry granularity: disarming here would strand an entry parked inside the
// wheel's current tick, whose time only this timer's expiry would reveal.
// It must not block: it runs under the wheel's mutex.
func (loop *eventLoop) armWakeTimerLocked(when time.Time) {
	delay := time.Duration(0)
	if !when.IsZero() {
		delay = time.Until(when)
		if delay < wakeRetryDelay {
			delay = wakeRetryDelay
		}
	}
	// Any failure falls back, not only the missing-kernel sentinel: a
	// one-shot kernel timer that failed to arm idles this loop's wake timers
	// until the next arm, so the runtime timer takes the wake instead.
	if err := armKernelTimer(loop, delay); err == nil {
		loop.stopRuntimeWakeTimer()
		return
	}
	loop.armRuntimeWakeTimer(delay)
}

// armKernelTimerOverride is the test seam for armKernelTimer: a non-nil
// function replaces the kernel step, forcing the runtime fallback. It is
// atomic so parallel tests cannot race it.
var armKernelTimerOverride atomic.Pointer[func(*eventLoop, time.Duration) error]

func armKernelTimer(loop *eventLoop, delay time.Duration) error {
	if hook := armKernelTimerOverride.Load(); hook != nil {
		return (*hook)(loop, delay)
	}
	return loop.poller.ArmTimer(delay)
}

// stopRuntimeWakeTimer retires a fallback timer after a kernel arm
// succeeded: it may fire once more, harmlessly, before this stops it.
func (loop *eventLoop) stopRuntimeWakeTimer() {
	if !loop.wakeTimerActive.Load() {
		return
	}
	loop.wakeMu.Lock()
	if loop.wakeTimer != nil {
		loop.wakeTimer.Stop()
		loop.wakeTimer = nil
	}
	loop.wakeTimerActive.Store(false)
	loop.wakeMu.Unlock()
}

// armRuntimeWakeTimer is the fallback a kernel without its timer carries:
// one runtime timer per armed wheel, run under wakeMu with the wheel it
// serves.
func (loop *eventLoop) armRuntimeWakeTimer(delay time.Duration) {
	loop.wakeMu.Lock()
	defer loop.wakeMu.Unlock()
	if delay <= 0 || loop.wakeClockClosed || loop.stopping.Load() {
		if loop.wakeTimer != nil {
			loop.wakeTimer.Stop()
			loop.wakeTimer = nil
		}
		loop.wakeTimerActive.Store(false)
		return
	}
	loop.wakeTimerActive.Store(true)
	if loop.wakeTimer == nil {
		loop.wakeTimer = time.AfterFunc(delay, loop.expireWakeTimers)
		return
	}
	loop.wakeTimer.Reset(delay)
}

const (
	// wheelTick is the time one wheel slot covers. Wake timers are
	// connection-level — heartbeats, protocol updates, idle timeouts — so
	// millisecond-scale slots size them, and finer deadlines land within one
	// slot of their arm.
	wheelTick = 4 * time.Millisecond
	// wheelBuckets is the ring's slots: at wheelTick, a span of about 65 s,
	// which keeps a typical heartbeat or idle timeout in the ring and the
	// overflow heap for the deadlines beyond it.
	wheelBuckets = 16384
	// wakeRetryDelay is what a deadline already past arms the kernel timer
	// at: the wheel reports it on the expiry's Advance, so the entry is at
	// most one retry late.
	wakeRetryDelay = time.Millisecond
)
