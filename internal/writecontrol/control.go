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

package writecontrol

import "sync/atomic"

// StateBits reports off-turn-safe write and lifecycle flags without touching
// turn-owned inbound buffers.
type StateBits uint8

const (
	StateWriteEnded StateBits = 1 << iota
	StateClosing
	StateClosed
)

// Control notifies watchers when an output boundary retires wire bytes
// (sent > 0) or opens queue/window capacity without a socket send (sent == 0).
//
// Watchers run on the goroutine that retired the output or advanced the
// protocol window, so they must return promptly and must not block, write to,
// or close the connection synchronously.
type Control struct {
	watchers      atomic.Pointer[[]func(int)]
	stateFn       func() StateBits
	inexact       bool
	outboundLimit int // configured static MaxOutboundBuffered (0 when unlimited or dynamic)
}

// New constructs a write controller. inexact marks a boundary whose path
// passes through an OutboundHolder, where wire byte counts cannot prove a
// specific queued write left until OutboundBuffered reaches zero.
func New(inexact bool) *Control {
	return &Control{inexact: inexact}
}

// NewWithLimit constructs a write controller that also records the transport's
// static MaxOutboundBuffered limit (0 when unlimited or dynamic).
func NewWithLimit(inexact bool, outboundLimit int) *Control {
	return &Control{inexact: inexact, outboundLimit: max(outboundLimit, 0)}
}

// Inexact reports whether wire byte counts below this boundary may expand or
// retransmit held payload before reaching the socket.
func (c *Control) Inexact() bool {
	return c != nil && c.inexact
}

// OutboundLimit returns the transport's configured static outbound cap
// (such as Events.MaxOutboundBuffered or umux's configured WindowSize),
// or 0 when no static cap is configured.
func (c *Control) OutboundLimit() int {
	if c == nil {
		return 0
	}
	return c.outboundLimit
}

// SetStateFunc installs an off-turn-safe lifecycle/write-half query on c.
// Call before publishing c for concurrent use.
func (c *Control) SetStateFunc(fn func() StateBits) {
	if c != nil {
		c.stateFn = fn
	}
}

// HasState reports whether c provides an off-turn-safe state query.
func (c *Control) HasState() bool {
	return c != nil && c.stateFn != nil
}

// WriteClosed reports whether the connection's write half has ended or the
// connection is closing/closed.
func (c *Control) WriteClosed() bool {
	return c != nil && c.stateFn != nil && c.stateFn()&(StateWriteEnded|StateClosing|StateClosed) != 0
}

// Closed reports whether the connection has finished closing.
func (c *Control) Closed() bool {
	return c != nil && c.stateFn != nil && c.stateFn()&StateClosed != 0
}

// Watch registers fn to receive future outbound progress notifications.
func (c *Control) Watch(fn func(sent int)) {
	if c == nil || fn == nil {
		return
	}
	for {
		old := c.watchers.Load()
		var next []func(int)
		if old == nil {
			next = []func(int){fn}
		} else {
			next = make([]func(int), len(*old)+1)
			copy(next, *old)
			next[len(*old)] = fn
		}
		if c.watchers.CompareAndSwap(old, &next) {
			return
		}
	}
}

// Notify delivers an outbound progress or room event to every watcher.
func (c *Control) Notify(sent int) {
	if c == nil {
		return
	}
	if list := c.watchers.Load(); list != nil {
		for _, fn := range *list {
			fn(sent)
		}
	}
}
