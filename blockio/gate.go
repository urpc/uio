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

package blockio

import (
	"context"
	"errors"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/internal/writecontrol"
)

const (
	// writeWindow bounds the output accepted ahead of the socket when the
	// transport enforces no static MaxOutboundBuffered limit. Half a megabyte
	// keeps pipelined writes saturated while bounding per-connection memory.
	writeWindow = 512 << 10
)

// writeGate coordinates blocking writes over a non-blocking uio.Conn.
// It is embedded by both Conn and Writer.
//
// Lock discipline:
//   - wmu serializes concurrent multi-chunk Write callers so net.Conn writes
//     remain contiguous. Atomic single-frame WriteOwnedContext calls do not
//     acquire wmu, so concurrent framed callers each honor their own ctx
//     independently (do not mix concurrent multi-chunk Write with
//     WriteOwnedContext on one Writer when frame boundaries must stay intact).
//   - mu is a leaf lock protecting only cause, wdl, notify, dlNotify, and the
//     owned-waiter queue (ownedHead/ownedTail); nothing calls into the
//     transport or waits on a channel while holding mu.
//   - The writecontrol watcher checks waiters atomically before acquiring mu
//     to broadcast on notify (R1: non-blocking, zero alloc when idle).
type ownedWaiter struct {
	prev   *ownedWaiter
	next   *ownedWaiter
	wake   chan struct{}
	queued bool
	woken  bool
}

type writeGate struct {
	raw           uio.Conn
	ctrl          *writecontrol.Control
	outboundLimit int // transport's static MaxOutboundBuffered (0 = unlimited/dynamic)
	wmu           sync.Mutex
	waiters       atomic.Int32
	ownedQueued   atomic.Int32  // mirrors queued ownedWaiter count for lock-free fast path
	closed        atomic.Bool   // mirrors cause != nil for lock-free fast path
	hasDeadline   atomic.Bool   // mirrors !wdl.IsZero() for lock-free fast path
	seq           atomic.Uint64 // incremented on every write-progress signal
	done          chan struct{}

	mu        sync.Mutex
	cause     error
	wdl       time.Time
	notify    chan struct{} // broadcast channel closed and replaced on signal/deadline change
	dlNotify  chan struct{} // broadcast channel closed and replaced on deadline change only
	ownedHead *ownedWaiter
	ownedTail *ownedWaiter
}

func (g *writeGate) init() {
	g.done = make(chan struct{})
	g.notify = make(chan struct{})
	g.dlNotify = make(chan struct{})
}

func (g *writeGate) bind(raw uio.Conn) bool {
	ctrl := writecontrol.ControlOf(raw)
	if ctrl == nil {
		return false
	}
	g.raw = raw
	g.ctrl = ctrl
	g.outboundLimit = ctrl.OutboundLimit()
	ctrl.Watch(func(int) { g.signal() })
	return true
}

// writeEnding reports whether raw's write half has ended or raw is closing/closed,
// using writecontrol's off-turn-safe query so callers never race with turn-owned
// inbound state read by Conn.State().
func (g *writeGate) writeEnding() bool {
	if g.ctrl.HasState() {
		return g.ctrl.WriteClosed()
	}
	return g.raw.State()&(uio.StateWriteEnded|uio.StateClosing|uio.StateClosed) != 0
}

// rawClosed reports whether raw has finished closing without reading turn-owned
// inbound state on built-in connections.
func rawClosed(raw uio.Conn) bool {
	if ctrl := writecontrol.ControlOf(raw); ctrl.HasState() {
		return ctrl.Closed()
	}
	return raw.State()&uio.StateClosed != 0
}

func (g *writeGate) signal() {
	g.seq.Add(1)
	if g.waiters.Load() == 0 {
		return
	}
	g.mu.Lock()
	close(g.notify)
	g.notify = make(chan struct{})
	g.mu.Unlock()
}

// close terminates all pending and future writes with err (net.ErrClosed if nil).
func (g *writeGate) close(err error) {
	if err == nil {
		err = net.ErrClosed
	}
	g.mu.Lock()
	if g.cause == nil {
		g.cause = err
		g.closed.Store(true)
		close(g.done)
	}
	g.mu.Unlock()
}

// setWriteDeadline updates the write deadline and wakes any waiting writers.
func (g *writeGate) setWriteDeadline(t time.Time) {
	t = normalizeDeadline(t)
	g.mu.Lock()
	g.wdl = t
	g.hasDeadline.Store(!t.IsZero())
	close(g.notify)
	g.notify = make(chan struct{})
	close(g.dlNotify)
	g.dlNotify = make(chan struct{})
	g.mu.Unlock()
}

func (g *writeGate) enqueueOwnedLocked(w *ownedWaiter) {
	w.prev = g.ownedTail
	w.next = nil
	if g.ownedTail != nil {
		g.ownedTail.next = w
	} else {
		g.ownedHead = w
	}
	g.ownedTail = w
	w.queued = true
	g.ownedQueued.Add(1)
	if g.ownedHead == w && !w.woken {
		w.woken = true
		close(w.wake)
	}
}

func (g *writeGate) dequeueOwned(w *ownedWaiter) {
	g.mu.Lock()
	if w.queued {
		wasHead := g.ownedHead == w
		if w.prev != nil {
			w.prev.next = w.next
		} else {
			g.ownedHead = w.next
		}
		if w.next != nil {
			w.next.prev = w.prev
		} else {
			g.ownedTail = w.prev
		}
		w.prev = nil
		w.next = nil
		w.queued = false
		g.ownedQueued.Add(-1)
		if wasHead && g.ownedHead != nil && !g.ownedHead.woken {
			g.ownedHead.woken = true
			close(g.ownedHead.wake)
		}
	}
	g.mu.Unlock()
}

func (g *writeGate) write(p []byte) (int, error) {
	if onOwnTurn(g.raw) {
		return 0, ErrOnTurn
	}
	g.wmu.Lock()
	defer g.wmu.Unlock()
	return g.writeLocked(p)
}

// writeLocked writes p in backpressure-controlled chunks. Caller holds g.wmu.
func (g *writeGate) writeLocked(p []byte) (int, error) {
	if len(p) == 0 {
		// Still report closed connections and expired deadlines on empty writes.
		g.mu.Lock()
		cause, deadline := g.cause, g.wdl
		g.mu.Unlock()
		if cause != nil {
			return 0, cause
		}
		if expired(deadline) {
			return 0, os.ErrDeadlineExceeded
		}
		return 0, nil
	}

	written := 0
	maxPiece := writeWindow / 2
	if g.outboundLimit > 0 && g.outboundLimit < maxPiece {
		maxPiece = g.outboundLimit
	}
	piece := min(len(p), maxPiece)
	mustWait := false
	var waitSeq uint64
	for len(p) > 0 {
		chunk := p[:min(len(p), piece)]
		if err := g.waitRoom(len(chunk), mustWait, waitSeq); err != nil {
			return written, err
		}
		mustWait = false

		beforeSeq := g.seq.Load()
		n, err := g.raw.Write(chunk)
		written += n
		p = p[n:]
		if err == nil {
			continue
		}
		if !errors.Is(err, uio.ErrOutboundOverflow) {
			return written, err
		}
		if g.writeEnding() {
			return written, err
		}
		if n > 0 {
			// Partial write hit the queue or protocol window limit. Wait for
			// progress before retrying if anything is queued; otherwise let the
			// next iteration probe/halve or park.
			if g.raw.OutboundBuffered() > 0 {
				mustWait = true
				waitSeq = beforeSeq
			}
			continue
		}

		// n == 0 with ErrOutboundOverflow.
		// Case 1: bytes are queued below -> wait for outbound progress.
		if g.raw.OutboundBuffered() > 0 {
			mustWait = true
			waitSeq = beforeSeq
			continue
		}
		// Case 2: OutboundBuffered() == 0, so either MaxOutboundBuffered is
		// smaller than len(chunk) or a multiplexed stream's peer send window is
		// currently zero. Halve piece to converge in O(log N) on a small limit;
		// once even 1 byte is refused at 0 buffered, park on notify/done/expiry
		// and restore piece after waking so a transient zero window never
		// shrinks future writes permanently.
		if len(chunk) > 1 {
			piece = max(len(chunk)/2, 1)
			continue
		}
		mustWait = true
		waitSeq = beforeSeq
		piece = min(len(p), maxPiece)
	}
	return written, nil
}

// waitRoom blocks until the gate permits submitting n bytes, or until the gate
// closes or the write deadline expires. When mustWait is true, waitRoom waits
// until a write-progress signal arrives after waitSeq (or deadline/close).
func (g *writeGate) waitRoom(n int, mustWait bool, waitSeq uint64) error {
	var (
		timer   *time.Timer
		waiting bool
	)
	defer func() {
		if waiting {
			g.waiters.Add(-1)
		}
		if timer != nil {
			timer.Stop()
		}
	}()
	limit := writeWindow
	if g.outboundLimit > 0 && g.outboundLimit < limit {
		limit = g.outboundLimit
	}
	for {
		g.mu.Lock()
		cause, deadline, notify := g.cause, g.wdl, g.notify
		g.mu.Unlock()
		switch {
		case cause != nil:
			return cause
		case expired(deadline):
			return os.ErrDeadlineExceeded
		case mustWait && g.seq.Load() != waitSeq:
			return nil
		case !mustWait && g.raw.OutboundBuffered()+n <= limit:
			return nil
		case g.writeEnding():
			return nil
		}
		if !waiting {
			g.waiters.Add(1)
			waiting = true
			// Re-snapshot notify and re-check seq/room after publishing
			// waiters > 0 so a concurrent signal() cannot slip past unseen.
			continue
		}

		var expiry <-chan time.Time
		if !deadline.IsZero() {
			d := time.Until(deadline)
			if d <= 0 {
				return os.ErrDeadlineExceeded
			}
			if timer == nil {
				timer = time.NewTimer(d)
			} else {
				timer.Reset(d)
			}
			expiry = timer.C
		} else if timer != nil {
			timer.Stop()
		}
		select {
		case <-notify:
		case <-g.done:
		case <-expiry:
		}
	}
}

// writeOwnedContext submits buf atomically without copying, blocking on
// backpressure until room opens, ctx ends, the write deadline expires, or the
// connection closes. Ownership of buf is always consumed on every return path.
func (g *writeGate) writeOwnedContext(ctx context.Context, buf *uio.Buffer) (int, error) {
	if onOwnTurn(g.raw) {
		if buf != nil {
			uio.ReleaseBuffer(buf)
		}
		return 0, ErrOnTurn
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			if buf != nil {
				uio.ReleaseBuffer(buf)
			}
			return 0, err
		}
	}
	n := 0
	if buf != nil {
		n = buf.Len()
	}
	if n == 0 {
		if buf != nil {
			uio.ReleaseBuffer(buf)
		}
		g.mu.Lock()
		cause, deadline := g.cause, g.wdl
		g.mu.Unlock()
		if cause != nil {
			return 0, cause
		}
		if expired(deadline) {
			return 0, os.ErrDeadlineExceeded
		}
		return 0, nil
	}

	limit := g.outboundLimit
	if limit <= 0 {
		limit = writeWindow
	}

	// Fast path: when neither closed nor write-deadlined, no earlier caller is
	// queued waiting for space, and the frame fits within the outbound
	// limit/window, submit directly to raw.WriteOwned without acquiring g.mu.
	if !g.closed.Load() && !g.hasDeadline.Load() && g.ownedQueued.Load() == 0 {
		if g.outboundLimit > 0 && n > g.outboundLimit {
			uio.ReleaseBuffer(buf)
			return 0, uio.ErrOutboundOverflow
		}
		if buffered := g.raw.OutboundBuffered(); buffered == 0 || buffered+n <= limit {
			written, err := g.raw.WriteOwned(buf)
			if err == nil {
				return written, nil
			}
			if !errors.Is(err, uio.ErrOutboundOverflow) {
				if written == 0 && g.closed.Load() {
					g.mu.Lock()
					cause := g.cause
					g.mu.Unlock()
					if cause != nil {
						return 0, cause
					}
				}
				return written, err
			}
		}
	}

	var (
		ctxDone <-chan struct{}
		timer   *time.Timer
		waiting bool
		me      *ownedWaiter
	)
	if ctx != nil {
		ctxDone = ctx.Done()
	}
	defer func() {
		if me != nil {
			g.dequeueOwned(me)
		}
		if waiting {
			g.waiters.Add(-1)
		}
		if timer != nil {
			timer.Stop()
		}
	}()

	for {
		g.mu.Lock()
		cause, deadline, notify, dlNotify := g.cause, g.wdl, g.notify, g.dlNotify
		var isHead bool
		if me != nil {
			isHead = g.ownedHead == me
		} else {
			isHead = g.ownedHead == nil
		}
		g.mu.Unlock()

		if cause != nil {
			uio.ReleaseBuffer(buf)
			return 0, cause
		}
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				uio.ReleaseBuffer(buf)
				return 0, err
			}
		}
		if expired(deadline) {
			uio.ReleaseBuffer(buf)
			return 0, os.ErrDeadlineExceeded
		}
		// A single frame exceeding the transport's static outbound limit can
		// never fit even into an empty queue; fail fast rather than parking forever.
		if g.outboundLimit > 0 && n > g.outboundLimit {
			uio.ReleaseBuffer(buf)
			return 0, uio.ErrOutboundOverflow
		}

		// Only the FIFO head (or a direct caller when no queue exists yet) may
		// submit to raw.WriteOwned, preventing smaller frames from barging ahead
		// and starving a parked large frame.
		if isHead {
			// Admit when the frame fits within the effective window, when the
			// queue is completely empty (so frames larger than the default 512 KiB
			// soft window on an unlimited transport still submit atomically), or
			// when the write half is already ending/closed so CloseWrite wakes
			// parked writers with the transport's close error even if buffered
			// bytes remain ahead of a stalled peer.
			buffered := g.raw.OutboundBuffered()
			writeEnding := g.writeEnding()
			if buffered == 0 || buffered+n <= limit || writeEnding {
				written, err := g.raw.WriteOwned(buf)
				if err == nil {
					return written, nil
				}
				if !errors.Is(err, uio.ErrOutboundOverflow) {
					// raw.WriteOwned already consumed buf on non-overflow errors.
					return written, err
				}
				if writeEnding || g.writeEnding() {
					// Defensive: e.g. a stream aborted with ErrOutboundOverflow.
					uio.ReleaseBuffer(buf)
					return 0, err
				}
				// ErrOutboundOverflow left buf owned by us; wait for room and retry.
			}
		}

		if me == nil {
			me = &ownedWaiter{wake: make(chan struct{})}
			g.mu.Lock()
			g.enqueueOwnedLocked(me)
			g.mu.Unlock()
			continue
		}

		if isHead && !waiting {
			g.waiters.Add(1)
			waiting = true
			// Re-snapshot notify and re-check room after publishing waiters > 0
			// so a concurrent signal() cannot slip past unseen.
			continue
		}

		var expiry <-chan time.Time
		if !deadline.IsZero() {
			d := time.Until(deadline)
			if d <= 0 {
				uio.ReleaseBuffer(buf)
				return 0, os.ErrDeadlineExceeded
			}
			if timer == nil {
				timer = time.NewTimer(d)
			} else {
				timer.Reset(d)
			}
			expiry = timer.C
		} else if timer != nil {
			timer.Stop()
		}

		if isHead {
			select {
			case <-notify:
			case <-g.done:
			case <-ctxDone:
			case <-expiry:
			}
		} else {
			select {
			case <-me.wake:
			case <-dlNotify:
			case <-g.done:
			case <-ctxDone:
			case <-expiry:
			}
		}
	}
}

func onOwnTurn(raw uio.Conn) bool {
	if raw == nil {
		return false
	}
	t, ok := raw.(interface{ InOwnTurn() bool })
	return ok && t.InOwnTurn()
}

func normalizeDeadline(t time.Time) time.Time {
	if t.IsZero() {
		return t
	}
	return time.Now().Add(time.Until(t))
}

func expired(deadline time.Time) bool {
	return !deadline.IsZero() && !time.Now().Before(deadline)
}
