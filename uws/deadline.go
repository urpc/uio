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
	"context"
	"io"
	"sync"
	"time"
	"unsafe"
)

// Handshake and close deadlines are kept in a sharded intrusive doubly-linked
// list that a scanner goroutine sweeps, instead of one time.AfterFunc per
// connection or a hash map. Each connection embeds its deadlineNode directly
// inside its pooled handshakeState or lazy closeTimerState, so arming and
// canceling cost only a few pointer stores under a sharded lock with zero
// hashing or heap allocation. The scanner wakes at the earliest pending
// deadline, so a timeout still fires within about its scheduled moment, and at
// most one sweep interval late for a deadline armed while the scanner sleeps.
const (
	// deadlineShards spreads registration traffic across independent cache-line
	// isolated locks (power of two for cheap masking).
	deadlineShards = 64
	// deadlineMaxSweep bounds how long a newly armed deadline can wait for a
	// sweep; sooner deadlines wake the scanner directly.
	deadlineMaxSweep = time.Second

	deadlineKindHandshake uint8 = iota
	deadlineKindClose
)

// deadlineNode links one handshake or close deadline into its deadlineShard's
// intrusive doubly-linked list. Every field is guarded by the owning shard's mu.
type deadlineNode struct {
	prev, next *deadlineNode
	conn       *Conn
	at         int64 // unixnano
	epoch      uint64
	kind       uint8
	active     bool
}

type dueDeadline struct {
	conn  *Conn
	epoch uint64
	kind  uint8
}

type deadlineShard struct {
	mu       sync.Mutex
	head     *deadlineNode
	tail     *deadlineNode
	nextWake int64 // unixnano the scanner will next look, 0 while it scans
	poke     chan struct{}
	started  bool
	_        [16]byte // pad to 64B cache line to prevent cross-shard false sharing
}

var deadlineSet [deadlineShards]deadlineShard

// deadlineShardIndex hashes c's pointer to a shard without a shared atomic
// counter that would contend across cores under short-lived connection churn.
func deadlineShardIndexFor(c *Conn) uint8 {
	x := uintptr(unsafe.Pointer(c))
	x ^= x >> 16
	x *= 0x9e3779b9
	return uint8((x >> 16) & (deadlineShards - 1))
}

func deadlineShardAt(index uint8) *deadlineShard { return &deadlineSet[index] }

// armNode records a deadline on node for conn's kind. replace=false keeps an
// earlier pending deadline already linked on node, which is what
// ensureCloseTimer wants; every other caller replaces. epoch identifies the
// arming, so a cancel from an older arming cannot remove a newer one.
func (s *deadlineShard) armNode(node *deadlineNode, c *Conn, kind uint8, at int64, epoch uint64, replace bool) {
	s.mu.Lock()
	if !s.started {
		s.started = true
		s.poke = make(chan struct{}, 1)
		go s.run()
	}
	if node.active {
		if !replace {
			s.mu.Unlock()
			return
		}
		node.at = at
		node.epoch = epoch
	} else {
		node.conn = c
		node.kind = kind
		node.at = at
		node.epoch = epoch
		node.active = true
		node.prev = s.tail
		node.next = nil
		if s.tail != nil {
			s.tail.next = node
		} else {
			s.head = node
		}
		s.tail = node
	}
	poke := s.nextWake == 0 || at < s.nextWake
	s.mu.Unlock()
	if poke {
		select {
		case s.poke <- struct{}{}:
		default:
		}
	}
}

func (s *deadlineShard) unlinkLocked(node *deadlineNode) {
	if node.prev != nil {
		node.prev.next = node.next
	} else {
		s.head = node.next
	}
	if node.next != nil {
		node.next.prev = node.prev
	} else {
		s.tail = node.prev
	}
	node.prev = nil
	node.next = nil
	node.conn = nil
	node.active = false
}

// cancelNode removes a deadline armed under epoch; a newer arming survives.
func (s *deadlineShard) cancelNode(node *deadlineNode, epoch uint64) {
	s.mu.Lock()
	if node.active && node.epoch == epoch {
		s.unlinkLocked(node)
	}
	s.mu.Unlock()
}

// hasNode reports whether node is currently linked in this shard.
func (s *deadlineShard) hasNode(node *deadlineNode) bool {
	s.mu.Lock()
	active := node.active
	s.mu.Unlock()
	return active
}

// run sweeps this shard until the process ends. Server lifecycle does not own
// it: deadlines may belong to connections of several servers, and each shard
// parks on a timer between sweeps.
func (s *deadlineShard) run() {
	timer := time.NewTimer(deadlineMaxSweep)
	defer timer.Stop()
	var due []dueDeadline
	for {
		now := time.Now().UnixNano()
		due = due[:0]
		next := int64(0)
		s.mu.Lock()
		for n := s.head; n != nil; {
			nextNode := n.next
			if n.at <= now {
				due = append(due, dueDeadline{conn: n.conn, kind: n.kind, epoch: n.epoch})
				s.unlinkLocked(n)
				n = nextNode
				continue
			}
			if next == 0 || n.at < next {
				next = n.at
			}
			n = nextNode
		}
		wait := int64(deadlineMaxSweep)
		if next != 0 && next-now < wait {
			wait = next - now
		}
		s.nextWake = now + wait
		s.mu.Unlock()

		for i := range due {
			due[i].conn.fireDeadline(due[i].kind, due[i].epoch)
			due[i].conn = nil
		}

		timer.Reset(time.Duration(wait))
		select {
		case <-timer.C:
		case <-s.poke:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
		s.mu.Lock()
		s.nextWake = 0
		s.mu.Unlock()
	}
}

// fireDeadline runs one expired deadline. The handshake case carries the epoch
// it was armed with, so a re-armed handshake survives a deadline collected
// just before it; both cases then rely on the checks their old timer
// callbacks relied on.
func (c *Conn) fireDeadline(kind uint8, epoch uint64) {
	switch kind {
	case deadlineKindHandshake:
		state := c.handshake.Load()
		if state == nil {
			return
		}
		c.expireHandshake(state, epoch, context.DeadlineExceeded)
	case deadlineKindClose:
		if c.isClosed() {
			return
		}
		c.abortTransport(io.ErrClosedPipe)
	}
}
