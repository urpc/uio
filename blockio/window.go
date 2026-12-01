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

import "sync"

const (
	// readWindow bounds the bytes pulled off the transport ahead of Read.
	// Once full, the turn pauses delivery so TCP/protocol flow control slows
	// the peer instead of buffering unbounded input in memory.
	readWindow = 256 << 10

	// windowBlockSize is the size of each pooled inbound block.
	windowBlockSize = 64 << 10

	// inlineCopyLimit is the byte threshold below which copies run under mu to
	// avoid a second lock/unlock round-trip on small RPC frames.
	inlineCopyLimit = 512
)

// windowBlock is one pooled node in Conn's inbound FIFO queue.
//
// Ownership discipline (R4):
//   - The connection's turn is the sole writer of tail, next, and each block's w.
//     During unlocked copies and raw.Discard it holds filling=true.
//   - A single serialized reader (under rmu) is the sole updater of r and unlinks
//     drained blocks ahead of tail (and tail itself when !filling, so idle
//     connections retain zero pooled blocks). During unlocked copies it holds
//     reading=true.
type windowBlock struct {
	buf  []byte
	r, w int
	next *windowBlock
}

var windowBlocks = sync.Pool{
	New: func() any {
		return &windowBlock{buf: make([]byte, windowBlockSize)}
	},
}

func putWindowBlocks(b *windowBlock) {
	for b != nil {
		next := b.next
		b.next = nil
		b.r, b.w = 0, 0
		windowBlocks.Put(b)
		b = next
	}
}

// appendInlineLocked copies a small slice into the window under c.mu.
func (c *Conn) appendInlineLocked(src []byte) {
	if c.tail != nil && c.tail.r == c.tail.w && !c.reading {
		c.tail.r, c.tail.w = 0, 0
	}
	if c.tail != nil {
		k := copy(c.tail.buf[c.tail.w:], src)
		c.tail.w += k
		src = src[k:]
	}
	for len(src) > 0 {
		b := windowBlocks.Get().(*windowBlock)
		b.r, b.next = 0, nil
		b.w = copy(b.buf, src)
		src = src[b.w:]
		if c.tail == nil {
			c.head = b
		} else {
			c.tail.next = b
		}
		c.tail = b
	}
}

// unlinkDrainedHeadLocked unlinks h after h.r == h.w and prepends it to drained
// so the caller can return it to the pool outside c.mu.
func (c *Conn) unlinkDrainedHeadLocked(h, drained *windowBlock) *windowBlock {
	if h != c.tail {
		c.head = h.next
		h.next = drained
		return h
	}
	// Return the drained tail block whenever no turn is copying into it,
	// keeping idle connections at zero retained blocks.
	if !c.filling {
		c.head = nil
		c.tail = nil
		h.next = drained
		return h
	}
	return drained
}

// takeAllBlocksLocked detaches the entire block chain for pooling outside c.mu.
// Caller must ensure !c.filling && !c.reading.
func (c *Conn) takeAllBlocksLocked() *windowBlock {
	b := c.head
	c.head = nil
	c.tail = nil
	c.unread = 0
	return b
}

// snapshotAndDrainLocked copies every unread byte out of the window and
// detaches the block chain for pooling outside c.mu.
// Caller must ensure !c.filling && !c.reading.
func (c *Conn) snapshotAndDrainLocked() ([]byte, *windowBlock) {
	if c.unread == 0 {
		return nil, c.takeAllBlocksLocked()
	}
	out := make([]byte, 0, c.unread)
	for b := c.head; b != nil; b = b.next {
		if b.r < b.w {
			out = append(out, b.buf[b.r:b.w]...)
		}
	}
	return out, c.takeAllBlocksLocked()
}

// takeResumeLocked clears the pause intent once the window drains to or below
// half capacity, reporting whether the caller must invoke c.pause.Resume()
// outside c.mu.
func (c *Conn) takeResumeLocked() bool {
	if c.life == lifeOpen && c.pausing && c.unread <= readWindow/2 {
		c.pausing = false
		return true
	}
	return false
}
