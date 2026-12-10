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
	"net"

	"github.com/urpc/uio"
)

// Detach hands the underlying [uio.Conn] back to a non-blocking consumer — for
// example ubridge.Bridge for a spliced relay after a blocking handshake.
//
// Detach waits for any in-flight turn copy/Discard or unlocked reader copy to
// finish, then returns raw together with every unread byte already pulled into
// the adapter's window (which precedes anything the next consumer reads from
// raw). Pending and future calls on c fail with [net.ErrClosed], and calling
// [Conn.Close] afterward does not close raw.
//
// The caller installs the next consumer as raw's userdata and wakes raw
// (for example, call raw.SetUserdata(bridge) before ubridge.Bridge.Pair,
// which wakes both legs).
func (c *Conn) Detach() (raw uio.Conn, buffered []byte, err error) {
	return c.DetachWith(nil)
}

// DetachWith is [Conn.Detach] with an atomic handoff hook invoked while raw's
// reads remain paused: install the next [uio.Handler] in raw.SetUserdata inside
// handoff so resuming reads delivers any already-queued socket input straight
// to the new handler without a userdata race window.
func (c *Conn) DetachWith(handoff func(raw uio.Conn, buffered []byte)) (raw uio.Conn, buffered []byte, err error) {
	if c.onTurn() {
		return nil, nil, ErrOnTurn
	}
	c.mu.Lock()
	if c.life != lifeOpen {
		c.mu.Unlock()
		return nil, nil, net.ErrClosed
	}
	c.life = lifeDetached
	c.pausing = false
	c.handingOff = handoff != nil
	if c.rtimer != nil {
		c.rtimer.Stop()
	}
	c.gate.close(net.ErrClosed)
	c.rcond.Broadcast()

	// Wait until any in-flight onRead (copy + raw.Discard) and any in-flight
	// unlocked Read copy complete so buffered has zero byte loss or overlap.
	for c.filling || c.reading {
		c.rcond.Wait()
	}

	var blocks *windowBlock
	buffered, blocks = c.snapshotAndDrainLocked()
	c.mu.Unlock()

	putWindowBlocks(blocks)
	defer func() {
		if handoff != nil {
			c.mu.Lock()
			c.handingOff = false
			c.mu.Unlock()
		}
		// Always release our pause owner so the next consumer receives input
		// (Pause.Resume is an idempotent no-op when not paused, and schedules a
		// turn when paused).
		_ = c.pause.Resume()
	}()
	if handoff != nil {
		_ = c.pause.Pause()
		handoff(c.raw, buffered)
	}
	return c.raw, buffered, nil
}
