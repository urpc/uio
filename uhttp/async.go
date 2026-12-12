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
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/internal/readcontrol"
	"github.com/urpc/uio/internal/writecontrol"
)

// streamWindow bounds the request body an async handler has not read yet. The
// connection's turn moves arriving body bytes into the window; once it is full
// the turn pauses the connection's input, so TCP flow control slows the sender
// instead of the body piling up in memory. A layered connection's stack stops
// pulling at DefaultDeliverBound while the Handler is paused, so the bound
// holds there too: the window plus a few delivery bounds, not MaxBodyBytes.
const streamWindow = 256 << 10

// bodyBlockSize is the size of the window's pooled blocks.
const bodyBlockSize = 64 << 10

// responseWindow bounds the output an async handler's writes leave queued on
// the connection; past it a write waits for the queue to drain. On a 1 GiB
// response to a fast client it ran slightly faster than unbounded queueing,
// where a 256 KiB bound cost a quarter of the throughput. A smaller
// MaxOutboundBuffered on the server's Events is the window instead: past that
// limit uio refuses a write rather than let it wait.
const responseWindow = 1 << 20

// streamPhase is where a streamed body stands.
type streamPhase uint8

const (
	streamOpen   streamPhase = iota // more of the body may arrive
	streamDone                      // all of it was produced: Read reports io.EOF once drained
	streamFailed                    // it never will be: Read reports the cause once drained
)

// streamBody carries a request body from the connection's turn, which produces
// arriving bytes into it, to an async handler, which reads them out. It is a
// list of pooled blocks: the turn is the only writer of tail, of next and of
// each block's w, while the reader only advances r and unlinks drained blocks
// other than the tail, so each side copies outside the lock without touching
// the other's bytes. A full window pauses the connection's input through the
// window's own pause owner, and the reader releases that pause once it has
// drained half the window — rather than waking the turn on every Read, or
// leaving the bytes in the connection's inbound buffer, which only the read
// hold at MaxBodyBytes would bound.
type streamBody struct {
	mu      sync.Mutex
	cond    sync.Cond
	head    *bodyBlock
	tail    *bodyBlock
	unread   int
	waiting  int // readers parked in cond.Wait under mu
	phase    streamPhase
	pausing  bool  // the turn found the window full and pauses reads; the reader takes it back
	released bool  // the handler finished or hijacked; no turn pause may outlive it
	closing  bool  // the connection is closing directly without lingering; keep reads paused
	err      error // streamFailed's cause
	pause *readcontrol.Pause
	// conn asks for a turn when the connection has no pause owner. Defensive:
	// every connection uhttp serves comes from its Events, which have one.
	conn uio.Conn
}

// bodyBlock is one block of a streamBody; see streamBody for who writes what.
type bodyBlock struct {
	buf  []byte
	r, w int
	next *bodyBlock
}

var bodyBlocks = sync.Pool{New: func() any { return &bodyBlock{buf: make([]byte, bodyBlockSize)} }}

func newStreamBody(conn uio.Conn) *streamBody {
	s := &streamBody{pause: readcontrol.NewPause(conn), conn: conn}
	s.cond.L = &s.mu
	return s
}

// produce takes what fits of p into the window, reporting full when the window
// could not take all of it; the turn then holds (holdTurn). It runs on the
// connection's turn.
func (s *streamBody) produce(p []byte) (n int, full bool) {
	return s.produceWithWake(p, true)
}

// produceNoWake is produce for a caller batching several slices in one turn
// that will call notifyReaders once at the end of the turn.
func (s *streamBody) produceNoWake(p []byte) (n int, full bool) {
	return s.produceWithWake(p, false)
}

// notifyReaders wakes any handler waiting in Read or WriteTo after a turn
// pushed one or more slices via produceNoWake.
func (s *streamBody) notifyReaders() {
	s.mu.Lock()
	if s.waiting > 0 {
		s.cond.Broadcast()
	}
	s.mu.Unlock()
}

func (s *streamBody) produceWithWake(p []byte, wake bool) (n int, full bool) {
	s.mu.Lock()
	room := streamWindow - s.unread
	if room <= 0 {
		// Decided with the window in view: a reader draining it from here on
		// sees the intent and takes it back.
		s.pausing = true
		s.mu.Unlock()
		return 0, true
	}
	t := s.tail
	if t != nil && t.r == t.w {
		// Drained, so no reader holds a view of it: a small body reuses the
		// block's first bytes instead of marching through it.
		t.r, t.w = 0, 0
	}
	if len(p) <= 2048 && room >= len(p) && t != nil && len(t.buf)-t.w >= len(p) {
		t.w += copy(t.buf[t.w:], p)
		s.unread += len(p)
		if wake && s.waiting > 0 {
			s.cond.Broadcast()
		}
		s.mu.Unlock()
		return len(p), false
	}
	s.mu.Unlock()
	n = min(room, len(p))
	src := p[:n]
	tw := 0
	if t != nil {
		tw = t.w
		k := copy(t.buf[tw:], src)
		src, tw = src[k:], tw+k
	}
	var first, last *bodyBlock
	for len(src) > 0 {
		b := bodyBlocks.Get().(*bodyBlock)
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
	s.mu.Lock()
	if t != nil {
		t.w = tw
	}
	if first != nil {
		if s.tail == nil {
			s.head = first
		} else {
			s.tail.next = first
		}
		s.tail = last
	}
	s.unread += n
	full = n < len(p)
	if full {
		s.pausing = true
	}
	if wake && s.waiting > 0 {
		s.cond.Broadcast()
	}
	s.mu.Unlock()
	return n, full
}

// holdTurn pauses the connection's reads for a full window. A reader that
// drained the window between produce and here took the intent back, and its
// resume may have come before this pause: resume again (a pause is a switch,
// not a count). It runs on the connection's turn.
func (s *streamBody) holdTurn() {
	if s.pause == nil {
		return // the bytes stay inbound; the reader wakes the turn
	}
	_ = s.pause.Pause()
	s.mu.Lock()
	taken := (!s.pausing || s.released) && !s.closing
	s.mu.Unlock()
	if taken {
		_ = s.pause.Resume()
	}
}

// testHookFailBodyHold runs on the turn right before holdFailed pauses reads,
// allowing tests to complete the handler (and its release) inside that gap.
var testHookFailBodyHold atomic.Pointer[func()]

// holdFailed pauses the connection's reads for good once the body failed: no
// reader takes this pause back, release does. Re-checked after Pause because a
// handler woken by fail() can finish and run release() before Pause lands, and
// a paused connection runs no OnRead to finalize.
func (s *streamBody) holdFailed() {
	if s.pause == nil {
		return
	}
	s.mu.Lock()
	released := s.released
	s.mu.Unlock()
	if released {
		return
	}
	if hook := testHookFailBodyHold.Load(); hook != nil {
		(*hook)()
	}
	_ = s.pause.Pause()
	s.mu.Lock()
	released = s.released && !s.closing
	s.mu.Unlock()
	if released {
		_ = s.pause.Resume()
	}
}

// finish marks the body fully produced.
func (s *streamBody) finish() {
	s.mu.Lock()
	if s.phase == streamOpen {
		s.phase = streamDone
	}
	if s.waiting > 0 {
		s.cond.Broadcast()
	}
	s.mu.Unlock()
}

// fail ends a body that will not arrive whole: the connection closed, or the
// body timed out. Read reports err once the bytes already produced are read.
func (s *streamBody) fail(err error) {
	s.mu.Lock()
	if s.phase == streamOpen {
		s.phase, s.err = streamFailed, err
	}
	if s.waiting > 0 {
		s.cond.Broadcast()
	}
	s.mu.Unlock()
}

// failErr reports the error recorded by fail, or nil when the body did not
// fault. Safe to call from the handler goroutine during finishRequest.
func (s *streamBody) failErr() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	var err error
	if s.phase == streamFailed {
		err = s.err
	}
	s.mu.Unlock()
	return err
}

// release ends the handler's use of the window and its pause, so the turn can
// finish the request. It must come before the handler's completion wakes the
// connection: a paused turn runs no OnRead, so the finalize would never come.
func (s *streamBody) release() {
	s.mu.Lock()
	s.pausing = false
	s.released = true
	s.mu.Unlock()
	if s.pause != nil {
		_ = s.pause.Resume()
	}
}

// releaseForClose marks the window finished when the connection is closing
// directly without lingering, keeping inbound reads paused so no extra read
// turn runs before close completes.
func (s *streamBody) releaseForClose() {
	s.mu.Lock()
	s.pausing = false
	s.released = true
	s.closing = true
	s.mu.Unlock()
	if s.pause != nil {
		_ = s.pause.Pause()
	}
}

// Read consumes body bytes, blocking while the window is empty and more may
// come. It copies one block's bytes at most, outside the lock.
func (s *streamBody) Read(p []byte) (int, error) {
	s.mu.Lock()
	for s.unread == 0 && s.phase == streamOpen {
		s.waiting++
		s.cond.Wait()
		s.waiting--
	}
	if s.unread == 0 || len(p) == 0 {
		phase, err := s.phase, s.err
		s.mu.Unlock()
		switch {
		case len(p) == 0:
			return 0, nil
		case phase == streamFailed:
			return 0, err
		}
		return 0, io.EOF
	}
	h := s.head
	var drained *bodyBlock
	for h.r == h.w { // drained blocks ahead of the data; never the tail while unread > 0
		next := h.next
		h.next = drained
		drained = h
		h = next
	}
	s.head = h
	view := h.buf[h.r:h.w]
	s.mu.Unlock()
	putBodyBlocks(drained)
	n := copy(p, view)
	s.mu.Lock()
	h.r += n
	s.unread -= n
	drained = nil
	if h.r == h.w && h != s.tail {
		s.head = h.next
		h.next = nil
		drained = h
	}
	resume := s.pausing && s.unread <= streamWindow/2
	if resume {
		s.pausing = false
	}
	s.mu.Unlock()
	putBodyBlocks(drained)
	if resume {
		if s.pause != nil {
			_ = s.pause.Resume()
		} else if s.conn != nil {
			_ = s.conn.Wake()
		}
	}
	return n, nil
}

// readDrain is Read bounded by a hard deadline and an optional shutdown flag
// for post-handler unread body draining. When bytes are already buffered or the
// stream has ended, no timer is allocated.
func (s *streamBody) readDrain(p []byte, deadline time.Time, abort *atomic.Bool) (int, error) {
	s.mu.Lock()
	if s.unread == 0 && s.phase == streamOpen {
		if (abort != nil && abort.Load()) || !time.Now().Before(deadline) {
			s.mu.Unlock()
			return 0, ErrBodyTimeout
		}
		timer := time.AfterFunc(time.Until(deadline), func() {
			s.mu.Lock()
			if s.waiting > 0 {
				s.cond.Broadcast()
			}
			s.mu.Unlock()
		})
		for s.unread == 0 && s.phase == streamOpen {
			if (abort != nil && abort.Load()) || !time.Now().Before(deadline) {
				timer.Stop()
				s.mu.Unlock()
				return 0, ErrBodyTimeout
			}
			s.waiting++
			s.cond.Wait()
			s.waiting--
		}
		timer.Stop()
	}
	if s.unread == 0 || len(p) == 0 {
		phase, err := s.phase, s.err
		s.mu.Unlock()
		switch {
		case len(p) == 0:
			return 0, nil
		case phase == streamFailed:
			return 0, err
		}
		return 0, io.EOF
	}
	h := s.head
	var drained *bodyBlock
	for h.r == h.w {
		next := h.next
		h.next = drained
		drained = h
		h = next
	}
	s.head = h
	view := h.buf[h.r:h.w]
	s.mu.Unlock()
	putBodyBlocks(drained)
	n := copy(p, view)
	s.mu.Lock()
	h.r += n
	s.unread -= n
	drained = nil
	if h.r == h.w && h != s.tail {
		s.head = h.next
		h.next = nil
		drained = h
	}
	resume := s.pausing && s.unread <= streamWindow/2
	if resume {
		s.pausing = false
	}
	s.mu.Unlock()
	putBodyBlocks(drained)
	if resume {
		if s.pause != nil {
			_ = s.pause.Resume()
		} else if s.conn != nil {
			_ = s.conn.Wake()
		}
	}
	return n, nil
}

// putBodyBlocks returns a chain of drained blocks to the pool.
func putBodyBlocks(b *bodyBlock) {
	for b != nil {
		next := b.next
		b.next = nil
		bodyBlocks.Put(b)
		b = next
	}
}

// retire returns the window's remaining blocks to the pool once its reader has
// taken the whole body. Every byte was published by the turn's last produce,
// whose copies are done by then, and the turn produces nothing past the body,
// so no copy can still touch them. A body read only in part leaves its blocks
// to the garbage collector instead: the turn may still be filling them.
func (s *streamBody) retire() {
	s.mu.Lock()
	b := s.head
	s.head, s.tail = nil, nil
	s.mu.Unlock()
	putBodyBlocks(b)
}

// asyncBody is a reader over a streamBody: content-length-framed when the
// length is known (remaining >= 0), or to the stream's end for a chunked body
// (remaining < 0), whose end the turn's decoder finds.
type asyncBody struct {
	src       *streamBody
	remaining int64
	done      bool
	send100   func() // lazy 100-continue, fired on the first read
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
	if b.remaining < 0 {
		n, err := b.src.Read(p)
		if err == io.EOF {
			b.done = true
			b.src.retire()
			if b.consumed != nil {
				b.consumed.Store(true)
			}
		}
		return n, err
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
		b.src.retire()
		if b.consumed != nil {
			b.consumed.Store(true)
		}
		if err == io.EOF {
			err = nil
		}
	}
	return n, err
}

func (b *asyncBody) readDrain(p []byte, deadline time.Time, abort *atomic.Bool) (int, error) {
	if b.done {
		return 0, io.EOF
	}
	if b.remaining < 0 {
		n, err := b.src.readDrain(p, deadline, abort)
		if err == io.EOF {
			b.done = true
			b.src.retire()
			if b.consumed != nil {
				b.consumed.Store(true)
			}
		}
		return n, err
	}
	if b.remaining == 0 {
		b.done = true
		return 0, io.EOF
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.src.readDrain(p, deadline, abort)
	b.remaining -= int64(n)
	if b.remaining == 0 {
		b.done = true
		b.src.retire()
		if b.consumed != nil {
			b.consumed.Store(true)
		}
		if err == io.EOF {
			err = nil
		}
	}
	return n, err
}

// WriteTo implements io.WriterTo so io.Copy and Request.SpliceTo stream
// pooled body blocks directly into w without allocating a 32 KiB copy buffer
// or performing an intermediate memcpy.
func (b *asyncBody) WriteTo(w io.Writer) (int64, error) {
	if b.send100 != nil {
		b.once.Do(b.send100)
	}
	if b.done {
		return 0, nil
	}
	if b.remaining == 0 {
		b.done = true
		b.src.retire()
		if b.consumed != nil {
			b.consumed.Store(true)
		}
		return 0, nil
	}
	s := b.src
	var written int64
	for {
		s.mu.Lock()
		for s.unread == 0 && s.phase == streamOpen {
			s.waiting++
			s.cond.Wait()
			s.waiting--
		}
		if s.unread == 0 {
			phase, err := s.phase, s.err
			s.mu.Unlock()
			if phase == streamFailed {
				return written, err
			}
			if b.remaining < 0 {
				b.done = true
				b.src.retire()
				if b.consumed != nil {
					b.consumed.Store(true)
				}
			}
			return written, nil
		}
		h := s.head
		var drained *bodyBlock
		for h.r == h.w { // drained blocks ahead of the data; never the tail while unread > 0
			next := h.next
			h.next = drained
			drained = h
			h = next
		}
		s.head = h
		view := h.buf[h.r:h.w:h.w]
		if b.remaining >= 0 && int64(len(view)) > b.remaining {
			view = view[:b.remaining:b.remaining]
		}
		s.mu.Unlock()
		putBodyBlocks(drained)

		n, werr := w.Write(view)
		if n < 0 {
			n = 0
		} else if n > len(view) {
			n = len(view)
		}
		written += int64(n)

		s.mu.Lock()
		h.r += n
		s.unread -= n
		drained = nil
		if h.r == h.w && h != s.tail {
			s.head = h.next
			h.next = nil
			drained = h
		}
		resume := s.pausing && s.unread <= streamWindow/2
		if resume {
			s.pausing = false
		}
		s.mu.Unlock()
		putBodyBlocks(drained)
		if resume {
			if s.pause != nil {
				_ = s.pause.Resume()
			} else if s.conn != nil {
				_ = s.conn.Wake()
			}
		}

		if b.remaining >= 0 {
			b.remaining -= int64(n)
			if b.remaining == 0 {
				b.done = true
				b.src.retire()
				if b.consumed != nil {
					b.consumed.Store(true)
				}
				if werr != nil {
					return written, werr
				}
				return written, nil
			}
		}
		if werr != nil {
			return written, werr
		}
		if n < len(view) {
			return written, io.ErrShortWrite
		}
	}
}

var _ io.WriterTo = (*asyncBody)(nil)

// writeGate holds a handler's writes while the connection's output is over the
// window — responseWindow, or a smaller MaxOutboundBuffered. The server's write
// observer signals it on every report of bytes written, and the connection's
// close ends it — which also ends a write to a client that stopped reading, as
// the write deadline closes the connection. A writer arms that deadline itself
// before it waits: the flush that stalled may have reported nothing.
type writeGate struct {
	hc      *httpConn
	window  int           // the output a gated writer may leave queued
	waiting atomic.Int32  // > 0 while a writer is parked in wait
	kick    chan struct{} // a write report since the waiter last looked
	done    chan struct{} // closed when the connection closes with an active worker
	once    sync.Once
}

func gateWindow(limit int) int {
	window := responseWindow
	if limit > 0 && limit < window {
		window = limit
	}
	return window
}

// newWriteGate builds a connection's gate. limit is the connection's
// MaxOutboundBuffered: when it is below responseWindow it is the window, so
// every write the gate lets through fits it.
func newWriteGate(hc *httpConn, limit int) *writeGate {
	return &writeGate{hc: hc, window: gateWindow(limit), kick: make(chan struct{}, 1), done: make(chan struct{})}
}

// piece is the most one gated write sends at a time: half the window, so the
// next piece can queue while the last one drains.
func (g *writeGate) piece() int { return max(g.window/2, 1) }

// signal reports bytes written. It never blocks: it runs in the observer.
func (g *writeGate) signal() {
	if g.waiting.Load() == 0 {
		return
	}
	select {
	case g.kick <- struct{}{}:
	default:
	}
}

// end releases every waiter for good.
func (g *writeGate) end() { g.once.Do(func() { close(g.done) }) }

// wait returns once n more bytes fit the window on conn. A write larger than
// the window waits for the queue to drain and then goes whole.
func (g *writeGate) wait(conn uio.Conn, n int) error {
	n = min(n, g.window)
	if conn.OutboundBuffered()+n <= g.window {
		select {
		case <-g.done:
			return net.ErrClosed
		default:
			return nil
		}
	}
	g.waiting.Add(1)
	g.hc.srv.activeWriteWaiters.Add(1)
	if g.hc.layered && g.hc.gateWatched.CompareAndSwap(false, true) {
		// On layered connections, layer-held output (e.g. reliable layers or
		// stdio layered SendFile accounting) may retire on a stack turn after
		// the underlying socket's OnBytesWritten already fired. Bind
		// writecontrol lazily only when a layered writer actually parks so
		// plain and un-stalled requests pay zero cost.
		writecontrol.Watch(conn, func(int) { g.signal() })
	}
	defer func() {
		g.waiting.Add(-1)
		g.hc.srv.activeWriteWaiters.Add(-1)
	}()
	for {
		select {
		case <-g.done:
			return net.ErrClosed
		default:
		}
		if conn.OutboundBuffered()+n <= g.window {
			return nil
		}
		g.hc.armWriteDeadline()
		select {
		case <-g.kick:
		case <-g.done:
			return net.ErrClosed
		}
	}
}
