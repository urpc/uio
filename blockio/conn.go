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
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/internal/readcontrol"
)

// ErrOnTurn reports a blocking call made on the connection's own turn, where
// waiting for input or outbound room would deadlock the turn itself.
var ErrOnTurn = errors.New("blockio: blocking call on the connection's own turn")

// readPhase tracks the inbound stream's end-of-input state.
type readPhase uint8

const (
	readOpen   readPhase = iota // more input may arrive
	readEnded                   // peer ended its writing half: io.EOF after draining window
	readFailed                  // transport ended with error: rcause after draining window
)

// lifePhase tracks the adapter's lifecycle explicitly.
type lifePhase uint8

const (
	lifeOpen     lifePhase = iota // active adapter
	lifeDetached                  // handed off by Detach; raw belongs to next consumer
	lifeClosed                    // closed locally via Close
	lifeReleased                  // transport OnClose arrived while locally open
)

// Optional nil-by-default hooks used by deterministic concurrency regression
// tests in regression_test.go.
var (
	testHookBeforePause    atomic.Pointer[func()]
	testHookBeforeDiscard  atomic.Pointer[func()]
	testHookReaderUnlocked atomic.Pointer[func()]
)

func runTestHook(p *atomic.Pointer[func()]) {
	if fn := p.Load(); fn != nil {
		(*fn)()
	}
}

// Conn adapts any stream [uio.Conn] (plain socket, layer stack, or umux.Stream)
// to [net.Conn]. Read and Write block only the calling goroutine; the
// underlying connection's turns never block.
//
// Lock order (R1–R3):
//   - rmu (readers) and gate.wmu (writers) are acquired before mu.
//   - gate.mu is a leaf lock that never acquires any other lock.
//   - No transport method (PeekChunk, Discard, Pause, Resume, Write, Close,
//     Wake, OutboundBuffered, SendFile) is ever called while holding mu.
type Conn struct {
	raw      uio.Conn
	pause    *readcontrol.Pause
	bindOnce sync.Once
	bindErr  error

	rmu sync.Mutex // serializes Read callers

	mu      sync.Mutex
	rcond   sync.Cond // readers & Detach: input, end of stream, close, deadline, filling/reading
	head    *windowBlock
	tail    *windowBlock
	unread  int
	filling    bool      // turn is copying into window and discarding from raw
	reading    bool      // reader is copying out of head outside mu
	pausing    bool      // R2: turn decided to pause delivery; reader clears below half window
	handingOff bool      // DetachWith handoff holds pause until next consumer is installed
	rphase     readPhase // inbound stream phase
	rcause  error     // cause when rphase == readFailed
	life    lifePhase // adapter lifecycle phase
	rdl     time.Time
	rtimer  *time.Timer

	gate writeGate
}

func newConn() *Conn {
	c := &Conn{}
	c.rcond.L = &c.mu
	c.gate.init()
	return c
}

// bind attaches c to raw once across OnOpen, Dial, and Wrap.
func (c *Conn) bind(raw uio.Conn) error {
	c.bindOnce.Do(func() {
		pause := readcontrol.NewPause(raw)
		if pause == nil {
			c.bindErr = uio.ErrUnsupported
			return
		}
		if !c.gate.bind(raw) {
			c.bindErr = uio.ErrUnsupported
			return
		}
		c.raw = raw
		c.pause = pause
	})
	return c.bindErr
}

// onRead runs on the connection's turn. It moves arriving input into the
// pooled block window and pauses delivery once the window fills.
func (c *Conn) onRead(raw uio.Conn) {
	if c.pause == nil {
		return
	}
	full := false
	for {
		chunk := raw.PeekChunk()
		if len(chunk) == 0 {
			break
		}
		c.mu.Lock()
		if c.life != lifeOpen {
			c.mu.Unlock()
			return
		}
		room := readWindow - c.unread
		if room <= 0 {
			// Decided with the window in view (R2): a reader draining below half
			// sees the intent and takes it back.
			c.pausing = true
			full = true
			c.mu.Unlock()
			break
		}
		n := min(room, len(chunk))
		if n <= inlineCopyLimit {
			c.appendInlineLocked(chunk[:n])
			c.unread += n
			if n < len(chunk) {
				c.pausing = true
				full = true
			}
			c.filling = true
			c.rcond.Broadcast()
			c.mu.Unlock()

			runTestHook(&testHookBeforeDiscard)
			_, _ = raw.Discard(n)

			c.mu.Lock()
			c.filling = false
			if c.life != lifeOpen {
				full = false
			}
			if c.life == lifeDetached {
				c.rcond.Broadcast()
			}
			var discard *windowBlock
			if c.life == lifeClosed && !c.reading {
				discard = c.takeAllBlocksLocked()
			}
			c.mu.Unlock()
			putWindowBlocks(discard)
			if full {
				break
			}
			continue
		}

		t := c.tail
		if t != nil && t.r == t.w && !c.reading {
			t.r, t.w = 0, 0
		}
		var tw int
		if t != nil {
			tw = t.w
		}
		c.filling = true
		c.mu.Unlock()

		src := chunk[:n]
		if t != nil {
			k := copy(t.buf[tw:], src)
			src, tw = src[k:], tw+k
		}
		var first, last *windowBlock
		for len(src) > 0 {
			b := windowBlocks.Get().(*windowBlock)
			b.r, b.next = 0, nil
			b.w = copy(b.buf, src)
			src = src[b.w:]
			if first == nil {
				first = b
			} else {
				last.next = b
			}
			last = b
		}
		runTestHook(&testHookBeforeDiscard)
		_, _ = raw.Discard(n)

		c.mu.Lock()
		if t != nil {
			t.w = tw
		}
		if first != nil {
			if c.tail == nil {
				c.head = first
			} else {
				c.tail.next = first
			}
			c.tail = last
		}
		c.unread += n
		c.filling = false
		if c.life == lifeOpen && n < len(chunk) {
			c.pausing = true
			full = true
		}
		var discard *windowBlock
		if c.life == lifeClosed && !c.reading {
			discard = c.takeAllBlocksLocked()
		}
		c.rcond.Broadcast()
		c.mu.Unlock()
		putWindowBlocks(discard)

		if full {
			break
		}
	}

	if raw.State()&uio.StateReadEnded != 0 {
		c.mu.Lock()
		if c.life == lifeOpen && c.rphase == readOpen {
			c.rphase = readEnded
			c.rcond.Broadcast()
		}
		c.mu.Unlock()
	}

	if full {
		runTestHook(&testHookBeforePause)
		_ = c.pause.Pause()
		// R2: if a fast reader drained the window before this pause landed,
		// its Resume may have run before Pause; resume again (idempotent).
		c.mu.Lock()
		taken := !c.pausing && !c.handingOff
		c.mu.Unlock()
		if taken {
			_ = c.pause.Resume()
		}
	}
}

func (c *Conn) onClose(err error) {
	c.mu.Lock()
	if c.life == lifeDetached {
		c.mu.Unlock()
		return
	}
	if c.rphase == readOpen {
		if err == nil || errors.Is(err, io.EOF) {
			c.rphase = readEnded
		} else {
			c.rphase = readFailed
			c.rcause = err
		}
	}
	if c.life == lifeOpen {
		c.life = lifeReleased
	}
	if c.rtimer != nil {
		c.rtimer.Stop()
	}
	writeErr := err
	if writeErr == nil || errors.Is(writeErr, io.EOF) {
		writeErr = net.ErrClosed
	}
	c.gate.close(writeErr)
	c.rcond.Broadcast()
	c.mu.Unlock()
}

func (c *Conn) onTurn() bool {
	return onOwnTurn(c.raw)
}

func (c *Conn) onReadTimeout() {
	c.mu.Lock()
	c.rcond.Broadcast()
	c.mu.Unlock()
}

// Read reads data from the connection, blocking until bytes arrive, the stream
// ends, the connection closes, or the read deadline expires.
func (c *Conn) Read(p []byte) (int, error) {
	if c.onTurn() {
		return 0, ErrOnTurn
	}
	c.rmu.Lock()
	defer c.rmu.Unlock()

	c.mu.Lock()
	for {
		if c.life == lifeClosed || c.life == lifeDetached {
			c.mu.Unlock()
			return 0, net.ErrClosed
		}
		if expired(c.rdl) {
			c.mu.Unlock()
			return 0, os.ErrDeadlineExceeded
		}
		if c.unread > 0 || c.rphase != readOpen || len(p) == 0 {
			break
		}
		c.rcond.Wait()
	}
	if len(p) == 0 {
		c.mu.Unlock()
		return 0, nil
	}
	if c.unread == 0 {
		phase, cause := c.rphase, c.rcause
		c.mu.Unlock()
		if phase == readFailed {
			return 0, cause
		}
		return 0, io.EOF
	}

	h := c.head
	var drained *windowBlock
	for h.r == h.w {
		next := h.next
		h.next = drained
		drained = h
		h = next
	}
	c.head = h
	view := h.buf[h.r:h.w]

	if len(p) <= inlineCopyLimit || len(view) <= inlineCopyLimit {
		n := copy(p, view)
		h.r += n
		c.unread -= n
		if h.r == h.w {
			drained = c.unlinkDrainedHeadLocked(h, drained)
		}
		resume := c.takeResumeLocked()
		c.mu.Unlock()
		putWindowBlocks(drained)
		if resume {
			_ = c.pause.Resume()
		}
		return n, nil
	}

	c.reading = true
	c.mu.Unlock()
	putWindowBlocks(drained)

	runTestHook(&testHookReaderUnlocked)
	n := copy(p, view)

	c.mu.Lock()
	c.reading = false
	h.r += n
	c.unread -= n
	drained = nil
	if c.life == lifeClosed && !c.filling {
		drained = c.takeAllBlocksLocked()
	} else if h.r == h.w {
		drained = c.unlinkDrainedHeadLocked(h, nil)
	}
	resume := c.takeResumeLocked()
	if c.life == lifeDetached {
		c.rcond.Broadcast()
	}
	c.mu.Unlock()

	putWindowBlocks(drained)
	if resume {
		_ = c.pause.Resume()
	}
	return n, nil
}

// Write writes data to the connection, blocking while the outbound window is
// full instead of returning [uio.ErrOutboundOverflow].
func (c *Conn) Write(p []byte) (int, error) {
	return c.gate.write(p)
}

// WriteOwnedContext submits buf atomically without copying, blocking when
// outbound backpressure applies until space opens, ctx ends, the write
// deadline expires, or the connection closes. See [Writer.WriteOwnedContext]
// for ownership, concurrency, and framing semantics.
func (c *Conn) WriteOwnedContext(ctx context.Context, buf *uio.Buffer) (int, error) {
	return c.gate.writeOwnedContext(ctx, buf)
}

// Close closes the connection gracefully, unblocking any pending Read or Write
// calls with [net.ErrClosed]. The first Close on a peer-closed connection
// succeeds; subsequent Close calls return [net.ErrClosed].
func (c *Conn) Close() error {
	c.mu.Lock()
	if c.life == lifeClosed || c.life == lifeDetached {
		c.mu.Unlock()
		return net.ErrClosed
	}
	c.life = lifeClosed
	c.pausing = false
	if c.rtimer != nil {
		c.rtimer.Stop()
	}
	var discard *windowBlock
	if !c.filling && !c.reading {
		discard = c.takeAllBlocksLocked()
	}
	c.gate.close(net.ErrClosed)
	c.rcond.Broadcast()
	c.mu.Unlock()
	putWindowBlocks(discard)

	// The transport may have already ended (peer close or reset) and report
	// net.ErrClosed on a duplicate close; for this local caller it is the first
	// Close, so ignore net.ErrClosed.
	if err := c.raw.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		return err
	}
	return nil
}

// CloseWrite shuts down the writing half of the connection after all previously
// accepted bytes are sent.
func (c *Conn) CloseWrite() error {
	c.mu.Lock()
	closed := c.life == lifeClosed || c.life == lifeDetached
	c.mu.Unlock()
	if closed {
		return net.ErrClosed
	}
	return c.raw.CloseWrite()
}

// LocalAddr returns the local network address.
func (c *Conn) LocalAddr() net.Addr { return c.raw.LocalAddr() }

// RemoteAddr returns the remote network address.
func (c *Conn) RemoteAddr() net.Addr { return c.raw.RemoteAddr() }

// Unwrap returns the underlying [uio.Conn].
func (c *Conn) Unwrap() uio.Conn { return c.raw }

// SetDeadline sets both read and write deadlines without closing the connection
// when they expire.
func (c *Conn) SetDeadline(t time.Time) error {
	if err := c.SetReadDeadline(t); err != nil {
		return err
	}
	return c.SetWriteDeadline(t)
}

// SetReadDeadline sets the deadline for pending and future Read calls.
// Expiry unblocks Read with [os.ErrDeadlineExceeded] without closing the
// connection. A zero value clears the deadline.
func (c *Conn) SetReadDeadline(t time.Time) error {
	t = normalizeDeadline(t)
	c.mu.Lock()
	if c.life == lifeClosed || c.life == lifeDetached {
		c.mu.Unlock()
		return net.ErrClosed
	}
	c.rdl = t
	if t.IsZero() {
		if c.rtimer != nil {
			c.rtimer.Stop()
		}
		c.rcond.Broadcast()
		c.mu.Unlock()
		return nil
	}
	d := time.Until(t)
	if d <= 0 {
		if c.rtimer != nil {
			c.rtimer.Stop()
		}
		c.rcond.Broadcast()
		c.mu.Unlock()
		return nil
	}
	if c.rtimer == nil {
		c.rtimer = time.AfterFunc(d, c.onReadTimeout)
	} else {
		c.rtimer.Reset(d)
	}
	c.rcond.Broadcast()
	c.mu.Unlock()
	return nil
}

// SetWriteDeadline sets the deadline for pending and future Write calls.
// Expiry unblocks Write with [os.ErrDeadlineExceeded] without closing the
// connection. A zero value clears the deadline.
func (c *Conn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	if c.life == lifeClosed || c.life == lifeDetached {
		c.mu.Unlock()
		return net.ErrClosed
	}
	c.gate.setWriteDeadline(t)
	c.mu.Unlock()
	return nil
}

var _ net.Conn = (*Conn)(nil)
