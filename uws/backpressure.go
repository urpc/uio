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

package uws

import (
	"errors"
	"net"
	"sync"

	"github.com/urpc/uio/internal/readcontrol"
)

const (
	maxConsecutivePongDrops = 8
	minRoundPingBurst       = 32
	maxControlPingBurst     = 512
)

var errControlBurst = errors.New("uws: excessive control frame burst")

// connReadPauses holds this connection's application read pause, internal
// auto-Pong backpressure pause, and data-free control burst counter. The mutex
// orders transitions and their mirror bits against a local Close; it covers no
// protocol callback and no socket I/O.
type connReadPauses struct {
	mu        sync.Mutex
	external  *readcontrol.Pause
	pong      *readcontrol.Pause
	pongDrops uint8
	pingBurst uint16
}

func (c *Conn) ensureReadPauses() *connReadPauses {
	metadata := c.ensureMetadata()
	if pauses := metadata.readPauses.Load(); pauses != nil {
		return pauses
	}
	pauses := &connReadPauses{external: readcontrol.NewPause(c.raw)}
	if metadata.readPauses.CompareAndSwap(nil, pauses) {
		return pauses
	}
	return metadata.readPauses.Load()
}

func (c *Conn) loadReadPauses() *connReadPauses {
	if metadata := c.metadata.Load(); metadata != nil {
		return metadata.readPauses.Load()
	}
	return nil
}

// PauseRead stops consuming incoming WebSocket frames until ResumeRead.
// It is safe from any goroutine and from OnOpen or OnMessage. A callback
// already in progress may finish; a pause made by OnMessage takes effect
// before the next frame, including frames buffered in the same socket read.
// The frames wait in the transport, which stops reading a plain socket at
// once and keeps the end of the stream behind them: a peer that sends and
// then closes its side is answered after ResumeRead, so a paused connection
// whose peer left lingers until then, or until a heartbeat or read deadline
// ends it. Writes and timers continue normally. This also works over TLS.
//
// Pausing delays control frames too, including Ping and Pong. Heartbeat and
// close deadlines still run; starting a local Close overrides the pause so
// the close handshake can finish. Calls are idempotent, not reference
// counted: callers sharing this switch must coordinate their ownership.
// The connection must have opened and must not be closing or closed.
func (c *Conn) PauseRead() error {
	if err := c.checkReadControl(); err != nil {
		return err
	}
	pauses := c.ensureReadPauses()
	pauses.mu.Lock()
	defer pauses.mu.Unlock()
	if err := c.checkReadControl(); err != nil {
		return err
	}
	if err := pauses.external.Pause(); err != nil {
		return readControlError(err)
	}
	c.state.Or(stateReadPaused)
	return nil
}

// ResumeRead clears the pause requested by PauseRead and schedules a read
// turn, so already buffered frames need no new network input to be delivered.
// Without that pause it does nothing. It is safe from any goroutine, including
// TrafficObserver.OnBytesWritten, and is idempotent.
// The connection must have opened and must not be closing or closed.
func (c *Conn) ResumeRead() error {
	if err := c.checkReadControl(); err != nil {
		return err
	}
	pauses := c.loadReadPauses()
	if pauses == nil {
		return nil
	}
	pauses.mu.Lock()
	defer pauses.mu.Unlock()
	if err := c.checkReadControl(); err != nil {
		return err
	}
	if c.state.Load()&stateReadPaused == 0 {
		return nil
	}
	c.state.And(^stateReadPaused) // cleared first: the turn the release schedules must see it
	return readControlError(pauses.external.Resume())
}

// ReadPaused reports whether PauseRead currently holds incoming WebSocket
// frames.
func (c *Conn) ReadPaused() bool {
	if c == nil {
		return false
	}
	st := c.state.Load()
	return st&(stateClosed|stateClosing) == 0 && st&stateReadPaused != 0
}

func readControlError(err error) error {
	if errors.Is(err, net.ErrClosed) {
		return ErrClosed
	}
	return err
}

func (c *Conn) batchHandoffActive() bool {
	if metadata := c.metadata.Load(); metadata != nil {
		return metadata.batchHandoff.Load() < 0
	}
	return false
}

// OutboundBuffered returns accepted bytes still waiting in this connection's
// WebSocket write batch and the transport below it. It includes frame headers
// and, over TLS or other layers, what those layers hold and add. Bytes already
// written to the socket's kernel buffer are not included.
//
// This is a concurrent observation, not a write reservation: a handoff can
// briefly count bytes in both the batch and transport. MaxOutboundBuffered
// remains the hard admission limit. The method never blocks on the write lock
// and is safe from any goroutine, including TrafficObserver.OnBytesWritten. An
// unattached connection reports zero.
func (c *Conn) OutboundBuffered() int {
	if c == nil || c.raw == nil {
		return 0
	}
	batch := 0
	if !c.batchHandoffActive() && c.writes.mu.TryLock() {
		if c.batch != nil {
			batch = c.batch.Len()
			if basePlusOne := c.turnBasePlusOne; basePlusOne > 0 {
				batch -= int(basePlusOne - 1)
			}
		}
		c.writes.mu.Unlock()
	}
	return batch + c.raw.OutboundBuffered()
}

// observeOutbound defers user reports made inside a batch handoff so
// observers see the queue after handoff.
func (c *Conn) observeOutbound(n int) {
	if c.config == nil || !c.config.observeTraffic {
		return
	}
	metadata := c.ensureMetadata()
	if metadata.batchHandoff.Load() < 0 {
		metadata.outboundDeferred.Add(int64(n))
		if metadata.batchHandoff.Load() >= 0 {
			c.flushOutboundObservation()
		}
		return
	}
	if observer, ok := c.handler.(TrafficObserver); ok {
		metadata.outboundMu.Lock()
		defer metadata.outboundMu.Unlock()
		observer.OnBytesWritten(c, n)
	}
}

func (c *Conn) flushOutboundObservation() {
	metadata := c.metadata.Load()
	if metadata == nil || metadata.batchHandoff.Load() < 0 {
		return
	}
	if n := metadata.outboundDeferred.Swap(0); n != 0 {
		if observer, ok := c.handler.(TrafficObserver); ok {
			metadata.outboundMu.Lock()
			defer metadata.outboundMu.Unlock()
			observer.OnBytesWritten(c, int(n))
		}
	}
}

func (c *Conn) checkReadControl() error {
	if c == nil || c.raw == nil {
		return ErrNotReady
	}
	st := c.state.Load()
	if st&(stateClosed|stateClosing) != 0 {
		return ErrClosed
	}
	if st&stateOpened == 0 {
		return ErrNotReady
	}
	return nil
}

func (c *Conn) externalReadPaused() bool { return c.state.Load()&stateReadPaused != 0 }

// clearControlBurst resets the data-free Ping burst counter once an application
// data message is delivered.
func (c *Conn) clearControlBurst() {
	pauses := c.loadReadPauses()
	if pauses == nil {
		c.state.And(^stateControlActive)
		return
	}
	pauses.mu.Lock()
	pauses.pingBurst = 0
	if pauses.pongDrops == 0 {
		c.state.And(^stateControlActive)
	}
	pauses.mu.Unlock()
}

// notePingBurst counts high-rate Ping frames within multi-Ping socket reads
// that carry no application data frames, returning true once maxControlPingBurst
// is exceeded so the connection closes with 1008 Policy Violation rather than
// filling kernel socket buffers endlessly.
func (c *Conn) notePingBurst() bool {
	if c == nil {
		return false
	}
	pauses := c.ensureReadPauses()
	pauses.mu.Lock()
	if pauses.pingBurst == 0 {
		c.state.Or(stateControlActive)
	}
	pauses.pingBurst++
	exceeded := pauses.pingBurst > maxControlPingBurst
	pauses.mu.Unlock()
	return exceeded
}

// clearPongDrops resets the consecutive Pong-drop streak once a Pong is queued.
func (c *Conn) clearPongDrops() {
	pauses := c.loadReadPauses()
	if pauses == nil {
		c.state.And(^stateControlActive)
		return
	}
	pauses.mu.Lock()
	pauses.pongDrops = 0
	if pauses.pingBurst == 0 {
		c.state.And(^stateControlActive)
	}
	pauses.mu.Unlock()
}

// notePongBackpressure counts a Pong rejected by MaxOutboundBuffered and pauses
// inbound transport reads once maxConsecutivePongDrops is reached, returning
// true if reads are now paused for Pong backpressure.
func (c *Conn) notePongBackpressure() bool {
	if c == nil || c.raw == nil {
		return false
	}
	if c.state.Load()&(stateClosed|stateClosing) != 0 {
		return false
	}
	pauses := c.ensureReadPauses()
	pauses.mu.Lock()
	if c.state.Load()&(stateClosed|stateClosing) != 0 {
		pauses.mu.Unlock()
		return false
	}
	if pauses.pongDrops < maxConsecutivePongDrops {
		if pauses.pongDrops == 0 {
			c.state.Or(stateControlActive)
		}
		pauses.pongDrops++
	}
	if pauses.pongDrops < maxConsecutivePongDrops {
		pauses.mu.Unlock()
		return false
	}
	if pauses.pong == nil {
		pauses.pong = readcontrol.NewPause(c.raw)
	}
	err := pauses.pong.Pause()
	if err == nil {
		c.state.Or(statePongPaused)
	}
	pauses.mu.Unlock()
	if err != nil {
		return false
	}
	c.ensureCloseWatch()
	c.maybeResumePongBackpressure()
	return c.state.Load()&statePongPaused != 0
}

// maybeResumePongBackpressure releases the internal Pong backpressure pause
// once OutboundBuffered has drained to at most half of MaxOutboundBuffered.
func (c *Conn) maybeResumePongBackpressure() {
	if c.state.Load()&statePongPaused == 0 {
		return
	}
	limit := 0
	if c.config != nil {
		limit = c.config.maxOutbound
	}
	if limit > 0 && c.OutboundBuffered() > limit/2 {
		return
	}
	pauses := c.loadReadPauses()
	if pauses == nil {
		return
	}
	pauses.mu.Lock()
	if c.state.Load()&statePongPaused == 0 {
		pauses.mu.Unlock()
		return
	}
	pauses.pongDrops = 0
	clearMask := statePongPaused
	if pauses.pingBurst == 0 {
		clearMask |= stateControlActive
	}
	c.state.And(^clearMask)
	pong := pauses.pong
	pauses.mu.Unlock()
	if pong != nil {
		_ = pong.Resume()
	}
}

// releaseReadPauses lets the Close handshake consume again.
func (c *Conn) releaseReadPauses() {
	pauses := c.loadReadPauses()
	if pauses == nil {
		return
	}
	pauses.mu.Lock()
	pauses.pongDrops = 0
	clearMask := stateReadPaused | statePongPaused
	if pauses.pingBurst == 0 {
		clearMask |= stateControlActive
	}
	c.state.And(^clearMask)
	ext := pauses.external
	pong := pauses.pong
	pauses.mu.Unlock()
	if ext != nil {
		_ = ext.Resume()
	}
	if pong != nil {
		_ = pong.Resume()
	}
}
