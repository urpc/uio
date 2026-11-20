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
	"io"
	"net"
	"sync"
	"sync/atomic"
)

// streamWindow bounds the bytes buffered between the connection turn (which
// reads the socket) and the async handler (which consumes the body). When the
// window is full the turn stops draining inbound, uio's MaxInboundBuffered
// read-hold pauses the socket, and TCP flow control backpressures the sender.
const streamWindow = 256 << 10

// handlerTask runs one async handler invocation on the configured Executor.
// key is the connection's shard key, so one connection's handlers stay on one
// shard (and CPU) of the executor's pool.
type handlerTask struct {
	run func()
	key uint32
}

func (t *handlerTask) RunTask()        { t.run() }
func (t *handlerTask) ShardKey() uint32 { return t.key }

// streamBody bridges the connection turn (producer) and an async handler
// (consumer). The turn copies inbound body bytes in via produce; the handler
// reads them out via Read, blocking when empty. Consuming frees window space
// and wakes the turn to produce more (resuming a read-held socket).
type streamBody struct {
	mu     sync.Mutex
	cond   *sync.Cond
	buf    []byte
	done   bool // producer finished (whole body delivered)
	closed bool // connection terminated; Read must not park forever
	wake   func()
	maxBuf int
}

func newStreamBody(wake func()) *streamBody {
	s := &streamBody{wake: wake, maxBuf: streamWindow}
	s.cond = sync.NewCond(&s.mu)
	return s
}

// produce appends up to the free window space, returning how many bytes it
// took. The turn discards exactly that many from inbound.
func (s *streamBody) produce(p []byte) int {
	s.mu.Lock()
	n := len(p)
	if space := s.maxBuf - len(s.buf); n > space {
		n = space
	}
	if n > 0 {
		s.buf = append(s.buf, p[:n]...)
		s.cond.Signal()
	}
	s.mu.Unlock()
	return n
}

// finish marks the body fully produced.
func (s *streamBody) finish() {
	s.mu.Lock()
	s.done = true
	s.cond.Broadcast()
	s.mu.Unlock()
}

// close unblocks a handler parked in Read when the connection terminates: the
// producer will never finish, so Read reports net.ErrClosed instead of waiting
// forever (a goroutine and window-buffer leak otherwise).
func (s *streamBody) close() {
	s.mu.Lock()
	s.done = true
	s.closed = true
	s.cond.Broadcast()
	s.mu.Unlock()
}

// Read consumes body bytes, blocking while empty until the producer finishes.
func (s *streamBody) Read(p []byte) (int, error) {
	s.mu.Lock()
	for len(s.buf) == 0 && !s.done {
		s.cond.Wait()
	}
	if len(s.buf) > 0 {
		n := copy(p, s.buf)
		// Compact so the window does not retain consumed prefix memory.
		copy(s.buf, s.buf[n:])
		s.buf = s.buf[:len(s.buf)-n]
		s.mu.Unlock()
		if s.wake != nil {
			s.wake() // freed space: let the turn produce more / resume the socket
		}
		return n, nil
	}
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return 0, net.ErrClosed
	}
	return 0, io.EOF
}

// asyncBody is a content-length-framed reader over a streamBody.
type asyncBody struct {
	src       *streamBody
	remaining int64
	done      bool
	send100   func()      // lazy 100-continue, fired on the first read
	once      sync.Once
	consumed  *atomic.Bool // set when the whole body is read (keep-alive safe)
}

func (b *asyncBody) Read(p []byte) (int, error) {
	if b.send100 != nil {
		b.once.Do(b.send100)
	}
	if b.done {
		return 0, io.EOF
	}
	if b.remaining == 0 {
		b.done = true
		return 0, io.EOF
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.src.Read(p)
	b.remaining -= int64(n)
	if b.remaining == 0 {
		b.done = true
		if b.consumed != nil {
			b.consumed.Store(true)
		}
		if err == io.EOF {
			err = nil
		}
	}
	return n, err
}
