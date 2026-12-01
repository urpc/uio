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
	"errors"
	"net"
	"os"
	"sync"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/internal/writecontrol"
)

const (
	// writeWindow bounds the output accepted ahead of the socket. Half a
	// megabyte keeps pipelined writes saturated without modifying uio's
	// write path while keeping per-connection memory bounded.
	writeWindow = 512 << 10
)

// writeGate coordinates blocking writes over a non-blocking uio.Conn.
// It is embedded by both Conn and Writer.
//
// Lock discipline:
//   - wmu serializes concurrent writers so net.Conn writes remain contiguous.
//   - mu is a leaf lock protecting only cause and wdl; nothing calls into the
//     transport or waits on a channel while holding mu.
//   - The writecontrol watcher only performs a non-blocking send to kick (R1).
type writeGate struct {
	raw  uio.Conn
	wmu  sync.Mutex
	kick chan struct{}
	done chan struct{}

	mu    sync.Mutex
	cause error
	wdl   time.Time
}

func (g *writeGate) init() {
	g.kick = make(chan struct{}, 1)
	g.done = make(chan struct{})
}

func (g *writeGate) bind(raw uio.Conn) bool {
	g.raw = raw
	return writecontrol.Watch(raw, func(int) { g.signal() })
}

func (g *writeGate) signal() {
	select {
	case g.kick <- struct{}{}:
	default:
	}
}

// close terminates all pending and future writes with err (net.ErrClosed if nil).
func (g *writeGate) close(err error) {
	if err == nil {
		err = net.ErrClosed
	}
	g.mu.Lock()
	if g.cause == nil {
		g.cause = err
		close(g.done)
	}
	g.mu.Unlock()
}

// setWriteDeadline updates the write deadline and wakes any waiting writer.
func (g *writeGate) setWriteDeadline(t time.Time) {
	g.mu.Lock()
	g.wdl = t
	g.mu.Unlock()
	g.signal()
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
	piece := min(len(p), writeWindow/2)
	mustWait := false
	for len(p) > 0 {
		chunk := p[:min(len(p), piece)]
		if err := g.waitRoom(len(chunk), mustWait); err != nil {
			return written, err
		}
		mustWait = false

		n, err := g.raw.Write(chunk)
		written += n
		p = p[n:]
		if err == nil {
			continue
		}
		if !errors.Is(err, uio.ErrOutboundOverflow) {
			return written, err
		}
		if n > 0 {
			// Partial write hit the queue or protocol window limit. Wait for
			// progress before retrying if anything is queued; otherwise let the
			// next iteration probe/halve or park.
			if g.raw.OutboundBuffered() > 0 {
				mustWait = true
			}
			continue
		}

		// n == 0 with ErrOutboundOverflow.
		// Case 1: bytes are queued below -> wait for outbound progress.
		if g.raw.OutboundBuffered() > 0 {
			mustWait = true
			continue
		}
		// Case 2: OutboundBuffered() == 0, so either MaxOutboundBuffered is
		// smaller than len(chunk) or a multiplexed stream's peer send window is
		// currently zero. Halve piece to converge in O(log N) on a small limit;
		// once even 1 byte is refused at 0 buffered, park on kick/done/expiry
		// and restore piece after waking so a transient zero window never
		// shrinks future writes permanently.
		if len(chunk) > 1 {
			piece = max(len(chunk)/2, 1)
			continue
		}
		mustWait = true
		piece = min(len(p), writeWindow/2)
	}
	return written, nil
}

// waitRoom blocks until the gate permits submitting n bytes, or until the gate
// closes or the write deadline expires. When mustWait is true, waitRoom blocks
// on kick/done/expiry at least once before rechecking room.
func (g *writeGate) waitRoom(n int, mustWait bool) error {
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		g.mu.Lock()
		cause, deadline := g.cause, g.wdl
		g.mu.Unlock()
		switch {
		case cause != nil:
			return cause
		case expired(deadline):
			return os.ErrDeadlineExceeded
		case !mustWait && g.raw.OutboundBuffered()+n <= writeWindow:
			return nil
		}
		mustWait = false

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
		}
		select {
		case <-g.kick:
		case <-g.done:
		case <-expiry:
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

func expired(deadline time.Time) bool {
	return !deadline.IsZero() && !time.Now().Before(deadline)
}
