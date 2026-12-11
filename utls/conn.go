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

package utls

import (
	stdtls "crypto/tls"
	"errors"
	"io"
	"iter"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/internal/writecontrol"
)

// conn is TLS on one connection. Everything but the writes runs on the
// connection's turns, which UIO serializes: the handshake as a coroutine
// those turns resume, the records straight in the turn. Decrypted bytes go
// straight into the layer's delivery space, so the layer above reads them
// where crypto/tls wrote them.
type conn struct {
	tlsLayer *tlsLayer
	ctx      uio.LayerContext

	// tls is published once in OnOpen before ready becomes true and read by
	// writers after ready.Load().
	tls *stdtls.Conn
	// Turn-owned read state: OnOpen, OnRead, pump, finishLive, transport.Read
	// (including the handshake coroutine run synchronously via iter.Pull) and
	// OnClose are all serialized by UIO's connection turn, so these fields
	// need no lock.
	rec recordCursor
	// pending is ciphertext the connection below delivered that the engine
	// has not read, from readAt on. live is the current turn's chunk, lent by
	// the layer below and served before any copy: whatever the turn leaves of
	// it is appended to pending as the turn ends, so a turn that reads all it
	// took copies nothing.
	pending []byte
	readAt  int
	live    []byte
	liveAt  int

	// resume continues the handshake's coroutine, and stop ends it; both
	// nil once the handshake settled. yield is the suspension inside the
	// coroutine's reads.
	resume func() (struct{}, bool)
	stop   func()
	yield  func(struct{}) bool

	ready           atomic.Bool // the handshake settled (publishes tls)
	ended           atomic.Bool // the connection's OnClose ran
	transportClosed atomic.Bool // crypto/tls closed the transport
	readEnded       bool        // turn-owned: the peer's close_notify or a read failure
	lowerEnded      bool        // turn-owned: the stream below ended; read below reports io.EOF

	// writeMu serializes OnWrite, OnWritev, and OnWriteDirect so multi-record
	// writes cannot interleave with concurrent writers. The directDst/Claimed/
	// Written/Overflow fields are touched only by opt-in off-turn OnWriteDirect
	// under writeMu (and transport.Write when !c.inOwnTurn()) so OnBytesWritten
	// runs after writeMu and layerNode.leave have both released.
	writeMu        sync.Mutex
	turnCheck      interface{ DeferTurnFlush() bool }
	directDst      writecontrol.DirectSocket
	directClaimed  bool
	directWritten  int
	directOverflow bool

	// outMu guards outPending and directBuf (lock order: writeMu -> tls.out ->
	// outMu). outPending stages encrypted TLS records when a windowed lower
	// layer (such as ukcp) transiently returns uio.ErrOutboundOverflow, keeping
	// crypto/tls AEAD sequence numbers intact instead of poisoning c.tls.out.
	// When directBuf is non-nil during multi-record OnWriteDirect/OnWritevDirect,
	// ALL transport.Write calls (including on-turn alerts/KeyUpdate replies)
	// append into directBuf under outMu so ciphertext records stay strictly
	// ordered on the wire.
	outMu             sync.Mutex
	outPending        []byte
	directBuf         *uio.Buffer
	outHeld           atomic.Int64
	outWatchOnce      sync.Once
	readBlockedByOut  atomic.Bool
	closeWritePending atomic.Bool
}

var (
	_ uio.LayerHandler             = (*conn)(nil)
	_ uio.CloseWriter              = (*conn)(nil)
	_ uio.LayerCloser              = (*conn)(nil)
	_ uio.OutboundHolder           = (*conn)(nil)
	_ writecontrol.DirectLayerWriter = (*conn)(nil)
	_ interface {
		OnWritev(uio.LayerContext, [][]byte) (int, error)
	} = (*conn)(nil)
	_ interface{ State() ConnectionState } = (*conn)(nil)
)

// OnOpen starts the handshake: its coroutine, and the deadline that bounds
// it.
func (c *conn) OnOpen(ctx uio.LayerContext) {
	if err := c.tlsLayer.err; err != nil {
		_ = ctx.Abort(err)
		return
	}
	engine := &transport{c: c}
	if c.tlsLayer.client {
		c.tls = stdtls.Client(engine, c.tlsLayer.config)
	} else {
		c.tls = stdtls.Server(engine, c.tlsLayer.config)
	}
	c.resume, c.stop = iter.Pull(handshake(c))
	// The layer's own timer bounds the handshake: OnTimer closes a
	// connection still negotiating, and the close ends the handshake.
	if timeout := c.tlsLayer.handshakeTimeout; timeout >= 0 {
		_ = ctx.SetTimer(time.Now().Add(c.handshakeTimeout()))
	}
	// The first flight needs no data: a client writes its ClientHello here.
	// A server's handshake asks to read at once and suspends until a turn
	// brings bytes.
	if _, waiting := c.resume(); !waiting {
		c.settle(ctx)
	}
}

// settle takes a handshake coroutine that has finished: its result is read
// out, the deadline it ran under is cleared, and the layers above open — or
// a failure ends the connection with its cause. It runs on a turn.
func (c *conn) settle(ctx uio.LayerContext) {
	c.resume, c.stop, c.yield = nil, nil, nil
	if err := c.tls.Handshake(); err != nil { // the settled result
		_ = ctx.Abort(err)
		return
	}
	c.ready.Store(true)
	_ = ctx.SetTimer(time.Time{}) // the handshake's bound
	// What arrived with the last flight may hold records already.
	if err := c.pump(ctx); err != nil {
		_ = ctx.Abort(err)
		return
	}
	ctx.Open()
}

func (c *conn) handshakeTimeout() time.Duration {
	if timeout := c.tlsLayer.handshakeTimeout; timeout != 0 {
		return timeout
	}
	return DefaultHandshakeTimeout
}

// handshake is what the coroutine runs; yield is its suspension, stored
// where the transport's reads find it.
func handshake(c *conn) func(func(struct{}) bool) {
	return func(yield func(struct{}) bool) {
		c.yield = yield
		_ = c.tls.Handshake() // the settled result is read where it ends
	}
}

// OnRead is a turn: the handshake's coroutine runs on what arrived until
// it settles, and from then on the turn's bytes are decrypted and delivered,
// as far as the staging bound leaves room.
func (c *conn) OnRead(ctx uio.LayerContext) error {
	lower := ctx.Lower()
	if c.resume != nil {
		// Take no more than the staging bound unread: the handshake reads
		// what arrives as it arrives, so this binds only what a flood sends
		// past it, and leaves that below, where the connection's own limits
		// apply. Taking less than all of it, the turn calls again once the
		// handshake read this.
		chunk := lower.PeekChunk()
		if len(chunk) == 0 {
			c.noteLowerEnd(lower)
		}
		bound := max(c.stagingBound(), handshakeTakeFloor)
		if room := bound - (len(c.pending) - c.readAt); len(chunk) > room {
			chunk = chunk[:max(room, 0)]
		}
		c.live, c.liveAt = chunk, 0
		resume := c.resume
		_, waiting := resume()
		if !waiting {
			c.settle(ctx)
		}
		if c.finishLive(lower) {
			// The chunk held the stream's end: read it out now, on the turn
			// that saw it, not on one that may never come.
			if waiting {
				if _, waiting = resume(); !waiting {
					c.settle(ctx)
				}
			} else if err := c.pump(ctx); err != nil {
				_ = ctx.Abort(err)
			}
		}
		return nil
	}
	if !c.ready.Load() || c.readEnded {
		return nil
	}
	bound := c.stagingBound()
	if ctx.Upper().Buffered() >= bound {
		// A full upper staging buffer leaves what arrived below unread until
		// the consumer above reads or discards and roomMade wakes a new turn.
		ctx.Upper().Yield()
		return nil
	}
	if int(c.outHeld.Load()) >= bound {
		// Backed-up outbound ciphertext pauses decryption without calling
		// Upper().Yield(): Yield sets layer.stalled, which only an upper
		// Read/Discard can clear (impossible when Upper().Buffered() == 0).
		// flushOutPendingLocked wakes a follow-up turn once outHeld drops
		// below bound.
		c.readBlockedByOut.Store(true)
		if int(c.outHeld.Load()) >= bound {
			return nil
		}
		c.readBlockedByOut.Store(false)
	}
	c.live, c.liveAt = lower.PeekChunk(), 0
	err := c.pump(ctx)
	if c.finishLive(lower) && err == nil && !c.readEnded {
		// The chunk held the stream's end: this turn reads it out, so the
		// handler hears io.EOF here rather than on a turn that may never
		// come.
		err = c.pump(ctx)
	}
	if err != nil {
		_ = ctx.Abort(err)
	}
	return nil
}

// finishLive appends what the turn left of its chunk to pending and hands the
// chunk back below. The chunk belongs to the layer below's delivery buffer:
// valid until the turn returns, and Discarded here. It reports whether the
// stream's end became visible with the discard.
func (c *conn) finishLive(lower uio.Lower) bool {
	if !c.readEnded {
		if tail := c.live[c.liveAt:]; len(tail) > 0 {
			c.pending = append(c.pending, tail...)
		}
	}
	length := len(c.live)
	c.live, c.liveAt = nil, 0
	if length > 0 {
		_, _ = lower.Discard(length)
	}
	// A held chunk is unread bytes by definition: the end below shows only
	// once it is consumed.
	ended := c.lowerEnded
	c.noteLowerEnd(lower)
	return !ended && c.lowerEnded
}

// pump decrypts into the layer's delivery space, one record at a time,
// until the end of what the round holds. The delivery bound paces the
// rounds — OnRead takes a new chunk only while the layer above's unread
// bytes are below it — not what one round decrypts: stopping short of the
// chunk would carry its tail through a copy into the next round. It runs on
// a turn.
func (c *conn) pump(ctx uio.LayerContext) error {
	upper := ctx.Upper()
	reserveBound := max(c.stagingBound(), readBufferSize)
	for {
		avail := (len(c.pending) - c.readAt) + (len(c.live) - c.liveAt)
		if c.readEnded || !c.ready.Load() || (avail == 0 && !c.lowerEnded) {
			// Nothing left for the engine to read: a Read here could only
			// report errWouldBlock. Once the stream below ended it reads on,
			// to learn whether it ended at a record's edge or inside one.
			return nil
		}
		want := readBufferSize
		if upper.Buffered() == 0 && avail > readBufferSize {
			want = min(avail, reserveBound)
		}
		n, err := c.tls.Read(upper.Reserve(want)[:readBufferSize])
		if n > 0 {
			upper.Commit(n)
		}
		c.compact()
		if err != nil {
			if err == errWouldBlock {
				return nil
			}
			if err == io.EOF { // the peer's close_notify
				c.readEnded = true
				c.pending, c.readAt = nil, 0
				upper.End()
				return nil
			}
			return err
		}
	}
}

// noteLowerEnd records that the stream below ended, once it holds nothing
// more: the transport then reports io.EOF to crypto/tls, which tells an end at
// a record's edge — io.EOF, handed up as the end of the stream — from one
// inside a record, a truncation it reports as an error.
func (c *conn) noteLowerEnd(lower uio.Lower) {
	if lower.State()&uio.StateReadEnded != 0 {
		c.lowerEnded = true
	}
}

// OnTimer is the handshake's bound: any handshake bytes already buffered
// below on this turn are processed first so a delayed turn never aborts a
// completed flight; a connection still negotiating after draining closes.
func (c *conn) OnTimer(ctx uio.LayerContext) error {
	if c.ready.Load() {
		return nil
	}
	if ctx.Lower().InboundBuffered() > 0 {
		if err := c.OnRead(ctx); err != nil {
			return err
		}
		if c.ready.Load() {
			return nil
		}
	}
	return errHandshakeTimeout
}

// OnClose is the connection's end: a handshake still running is stopped
// with it.
func (c *conn) OnClose(uio.LayerContext, error) {
	c.ended.Store(true)
	stop := c.stop
	c.resume, c.stop, c.yield = nil, nil, nil
	c.pending, c.readAt = nil, 0
	c.outMu.Lock()
	c.outPending = nil
	c.outHeld.Store(0)
	c.outMu.Unlock()
	if stop != nil {
		stop() // a handshake waiting for data ends with the connection
	}
}

func (c *conn) OutboundHeld(uio.LayerContext) int {
	return int(c.outHeld.Load())
}

func (c *conn) OnTurnEnd(ctx uio.LayerContext) {
	if c.outHeld.Load() > 0 {
		if err := c.flushOutPending(); err != nil {
			_ = ctx.Abort(err)
			return
		}
	}
	c.finishDeferredCloseWrite(ctx)
}

func (c *conn) ensureOutWatch() {
	c.outWatchOnce.Do(func() {
		if c.ctx == nil {
			return
		}
		writecontrol.Watch(c.ctx.Lower(), func(int) {
			if !c.isGone() && c.outHeld.Load() > 0 {
				_ = c.ctx.Wake()
			}
		})
	})
}

func (c *conn) finishDeferredCloseWrite(ctx uio.LayerContext) {
	if c.outHeld.Load() > 0 || !c.closeWritePending.CompareAndSwap(true, false) {
		return
	}
	if err := ctx.Lower().CloseWrite(); err != nil && !errors.Is(err, net.ErrClosed) {
		_ = ctx.Abort(err)
	}
}

func (c *conn) flushOutPending() error {
	c.outMu.Lock()
	err := c.flushOutPendingLocked()
	c.outMu.Unlock()
	if err != nil && c.ctx != nil {
		_ = c.ctx.Abort(err)
	}
	return err
}

// lowerWriteChunkCap bounds each Lower().Write call so ciphertext staged in
// outPending always fits below a tight MaxOutboundBuffered limit rather than
// hitting ErrOutboundOverflow forever.
func (c *conn) lowerWriteChunkCap() int {
	chunkCap := readBufferSize + 256
	if limit := writecontrol.ControlOf(c.ctx.Lower()).OutboundLimit(); limit > 0 && limit < chunkCap {
		chunkCap = limit
	}
	return chunkCap
}

func (c *conn) flushOutPendingLocked() error {
	chunkCap := c.lowerWriteChunkCap()
	for len(c.outPending) > 0 {
		chunk := c.outPending[:min(len(c.outPending), chunkCap)]
		n, err := c.ctx.Lower().Write(chunk)
		if n > 0 {
			n = copy(c.outPending, c.outPending[n:])
			c.outPending = c.outPending[:n]
			c.outHeld.Store(int64(len(c.outPending)))
		}
		if err != nil {
			if errors.Is(err, uio.ErrOutboundOverflow) {
				if n == 0 && len(chunk) > 1 && c.ctx.Lower().OutboundBuffered() == 0 {
					chunkCap = max(len(chunk)/2, 1)
					continue
				}
				if len(c.outPending) < c.stagingBound() && c.readBlockedByOut.Swap(false) {
					_ = c.ctx.Wake()
				}
				return nil
			}
			c.outPending = nil
			c.outHeld.Store(0)
			c.transportShutdown()
			return err
		}
	}
	if cap(c.outPending) > 64<<10 {
		c.outPending = nil
	}
	if c.readBlockedByOut.Swap(false) {
		_ = c.ctx.Wake()
	}
	return nil
}

// writeLowerOrStageLocked writes ciphertext to the lower connection in
// record-sized slices, dynamically halving when an empty lower layer enforces a
// smaller per-write cap and staging any tail into outPending on
// ErrOutboundOverflow so crypto/tls AEAD sequence numbers stay intact.
// Caller holds outMu.
func (c *conn) writeLowerOrStageLocked(data []byte) error {
	chunkCap := c.lowerWriteChunkCap()
	for len(data) > 0 {
		chunk := data[:min(len(data), chunkCap)]
		n, err := c.ctx.Lower().Write(chunk)
		data = data[n:]
		if err != nil {
			if errors.Is(err, uio.ErrOutboundOverflow) {
				if n == 0 && len(chunk) > 1 && c.ctx.Lower().OutboundBuffered() == 0 {
					chunkCap = max(len(chunk)/2, 1)
					continue
				}
				// Arm the drain watcher and publish outHeld before re-probing via
				// flushOutPendingLocked: otherwise a concurrent drain that empties
				// the lower queue between Lower().Write failing and outHeld/watch
				// publication misses the Wake and strands outPending forever.
				c.ensureOutWatch()
				c.outPending = append(c.outPending, data...)
				c.outHeld.Store(int64(len(c.outPending)))
				return c.flushOutPendingLocked()
			}
			return err
		}
	}
	return nil
}

// flushDirectBuf detaches directBuf under outMu and sends all coalesced
// multi-record ciphertext straight to dst in a single syscall, falling back to
// Lower().Write / outPending when the socket queue is busy or bounded below
// len(data). Because transport.Write routes every record (including on-turn
// alerts/KeyUpdate replies) into directBuf under outMu while it is installed,
// AEAD record ordering is strictly preserved. Caller holds writeMu and !inOwnTurn().
func (c *conn) flushDirectBuf(dst writecontrol.DirectSocket, stage *uio.Buffer) error {
	c.outMu.Lock()
	defer c.outMu.Unlock()
	c.directBuf = nil
	data := stage.Bytes()
	if len(data) == 0 {
		return nil
	}
	if c.isGone() {
		return errClosed
	}
	if len(c.outPending) > 0 {
		if err := c.flushOutPendingLocked(); err != nil {
			if c.ctx != nil {
				defer func() { _ = c.ctx.Abort(err) }()
			}
			return err
		}
		if len(c.outPending) > 0 {
			c.outPending = append(c.outPending, data...)
			c.outHeld.Store(int64(len(c.outPending)))
			return nil
		}
	}
	wn, written, direct, claimed, werr := dst.WriteDirectNoReport(data)
	if direct {
		if claimed {
			c.directClaimed = true
			c.directWritten = written
			c.directOverflow = werr != nil && errors.Is(werr, io.ErrShortWrite)
		}
		if werr != nil {
			if errors.Is(werr, uio.ErrOutboundOverflow) {
				return c.writeLowerOrStageLocked(data[wn:])
			}
			return werr
		}
		return nil
	}
	return c.writeLowerOrStageLocked(data)
}

// OnWrite encrypts what the layer above writes, from any goroutine.
func (c *conn) OnWrite(_ uio.LayerContext, p []byte) (int, error) {
	engine, err := c.engine()
	if err != nil {
		return 0, err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.outHeld.Load() > 0 {
		if err := c.flushOutPending(); err != nil {
			return 0, err
		}
		if c.outHeld.Load() > 0 {
			return 0, uio.ErrOutboundOverflow
		}
	}
	return engine.Write(p)
}

// OnWritev encrypts a vectored write without copying large trailing payloads:
// leading segments are packed into at most one 16 KiB TLS record buffer so
// small headers coalesce with the body into a single record, while any
// >= 16 KiB remainder of a segment goes straight to crypto/tls zero-copy.
func (c *conn) OnWritev(_ uio.LayerContext, vec [][]byte) (int, error) {
	engine, err := c.engine()
	if err != nil {
		return 0, err
	}
	totalSize := 0
	for _, seg := range vec {
		totalSize += len(seg)
	}
	if totalSize == 0 {
		return 0, nil
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.outHeld.Load() > 0 {
		if err := c.flushOutPending(); err != nil {
			return 0, err
		}
		if c.outHeld.Load() > 0 {
			return 0, uio.ErrOutboundOverflow
		}
	}
	return writevEngine(engine, vec, totalSize)
}

// writevEngine feeds vec to engine while coalescing small leading segments
// into at most one 16 KiB TLS record and writing >= 16 KiB segments zero-copy.
func writevEngine(engine *stdtls.Conn, vec [][]byte, totalSize int) (int, error) {
	var (
		buf   *uio.Buffer
		dst   []byte
		total int
		werr  error
	)
	for _, seg := range vec {
		for len(seg) > 0 {
			if len(dst) == 0 && len(seg) >= readBufferSize {
				var n int
				n, werr = engine.Write(seg)
				total += n
				if werr != nil {
					goto done
				}
				break
			}
			if buf == nil {
				buf = uio.AcquireBuffer(min(totalSize, readBufferSize))
				dst = buf.AvailableBuffer()[:0]
			}
			room := readBufferSize - len(dst)
			if len(seg) <= room {
				dst = append(dst, seg...)
				break
			}
			dst = append(dst, seg[:room]...)
			seg = seg[room:]
			var n int
			n, werr = engine.Write(dst)
			total += n
			dst = dst[:0]
			if werr != nil {
				goto done
			}
		}
	}
	if len(dst) > 0 {
		var n int
		n, werr = engine.Write(dst)
		total += n
	}
done:
	if buf != nil {
		uio.ReleaseBuffer(buf)
	}
	return total, werr
}

// directMaxPlaintext caps multi-record coalesced direct sends so writeMu is
// held for at most a few records (~68 KiB = 64 KiB body block + HTTP headers)
// while avoiding per-record queue clones and write-turn wakeups on large TLS
// responses.
const directMaxPlaintext = 64<<10 + 4<<10

// OnWriteDirect implements writecontrol.DirectLayerWriter for opt-in off-turn
// direct writes (<= directMaxPlaintext): single-record writes (<= 16 KiB) send
// straight from crypto/tls's buffer without staging; multi-record writes stage
// ciphertext into one pooled buffer and flush in a single syscall. OnBytesWritten
// is deferred so layerNode calls leave() before FinishDirectReport.
func (c *conn) OnWriteDirect(p []byte, dst writecontrol.DirectSocket) (n int, written int, direct bool, claimed bool, overflow bool, err error) {
	if dst == nil || c.turnCheck == nil || c.inOwnTurn() || len(p) > directMaxPlaintext {
		return 0, 0, false, false, false, nil
	}
	engine, err := c.engine()
	if err != nil {
		return 0, 0, true, false, false, err
	}
	var stage *uio.Buffer
	if len(p) > readBufferSize {
		stage = uio.AcquireBuffer(len(p) + (len(p)/readBufferSize+2)*64)
	}
	c.writeMu.Lock()
	if c.outHeld.Load() > 0 {
		c.writeMu.Unlock()
		if stage != nil {
			uio.ReleaseBuffer(stage)
		}
		return 0, 0, false, false, false, nil
	}
	if stage != nil {
		c.outMu.Lock()
		c.directBuf = stage
		c.outMu.Unlock()
	} else {
		c.directDst = dst
	}
	c.directClaimed = false
	c.directWritten = 0
	c.directOverflow = false
	panicked := true
	defer func() {
		c.directDst = nil
		if stage != nil {
			c.outMu.Lock()
			if c.directBuf == stage {
				c.directBuf = nil
			}
			c.outMu.Unlock()
		}
		cl, wr, ov := c.directClaimed, c.directWritten, c.directOverflow
		c.directClaimed, c.directWritten, c.directOverflow = false, 0, false
		c.writeMu.Unlock()
		if stage != nil {
			uio.ReleaseBuffer(stage)
		}
		if panicked {
			if cl {
				dst.FinishDirectReport(wr, ov)
			}
			return
		}
		claimed, written, overflow = cl, wr, ov
	}()
	n, err = engine.Write(p)
	if stage != nil {
		if ferr := c.flushDirectBuf(dst, stage); ferr != nil {
			if err == nil {
				err = ferr
			}
			n = 0
		}
	}
	panicked = false
	return n, 0, true, false, false, err
}

// OnWritevDirect coalesces vectored writes up to directMaxPlaintext: single-record
// vectors (<= 16 KiB) pack into one plaintext record; larger vectors up to
// directMaxPlaintext stream through writevEngine into one pooled ciphertext buffer
// and flush in a single direct syscall.
func (c *conn) OnWritevDirect(vec [][]byte, dst writecontrol.DirectSocket) (n int, written int, direct bool, claimed bool, overflow bool, err error) {
	if dst == nil || c.turnCheck == nil || c.inOwnTurn() {
		return 0, 0, false, false, false, nil
	}
	if len(vec) == 1 {
		return c.OnWriteDirect(vec[0], dst)
	}
	total := 0
	for _, seg := range vec {
		total += len(seg)
		if total > directMaxPlaintext {
			return 0, 0, false, false, false, nil
		}
	}
	if total == 0 {
		return 0, 0, true, false, false, nil
	}
	if total <= readBufferSize {
		buf := uio.AcquireBuffer(total)
		defer uio.ReleaseBuffer(buf)
		joined := buf.AvailableBuffer()[:0]
		for _, seg := range vec {
			joined = append(joined, seg...)
		}
		return c.OnWriteDirect(joined, dst)
	}
	engine, err := c.engine()
	if err != nil {
		return 0, 0, true, false, false, err
	}
	stage := uio.AcquireBuffer(total + (total/readBufferSize+2)*64)
	c.writeMu.Lock()
	if c.outHeld.Load() > 0 {
		c.writeMu.Unlock()
		uio.ReleaseBuffer(stage)
		return 0, 0, false, false, false, nil
	}
	c.outMu.Lock()
	c.directBuf = stage
	c.outMu.Unlock()
	c.directClaimed = false
	c.directWritten = 0
	c.directOverflow = false
	panicked := true
	defer func() {
		c.outMu.Lock()
		if c.directBuf == stage {
			c.directBuf = nil
		}
		c.outMu.Unlock()
		cl, wr, ov := c.directClaimed, c.directWritten, c.directOverflow
		c.directClaimed, c.directWritten, c.directOverflow = false, 0, false
		c.writeMu.Unlock()
		uio.ReleaseBuffer(stage)
		if panicked {
			if cl {
				dst.FinishDirectReport(wr, ov)
			}
			return
		}
		claimed, written, overflow = cl, wr, ov
	}()
	n, err = writevEngine(engine, vec, total)
	if ferr := c.flushDirectBuf(dst, stage); ferr != nil {
		if err == nil {
			err = ferr
		}
		n = 0
	}
	panicked = false
	return n, 0, true, false, false, err
}

// OnClosing sends the peer close_notify, once what was accepted has left, as
// the layer above closes the connection.
func (c *conn) OnClosing(_ uio.LayerContext, cause error) {
	if cause == nil || errors.Is(cause, io.EOF) {
		c.writeMu.Lock()
		_ = c.flushOutPending()
		if engine, err := c.engine(); err == nil {
			_ = engine.Close()
		}
		_ = c.flushOutPending()
		c.writeMu.Unlock()
	}
}

// CloseWrite sends close_notify one way, then shuts the socket's writing
// half behind it: the peer's reads end, this end's go on.
func (c *conn) CloseWrite(ctx uio.LayerContext) error {
	c.writeMu.Lock()
	if err := c.flushOutPending(); err != nil {
		c.writeMu.Unlock()
		return err
	}
	engine, err := c.engine()
	if err != nil {
		c.writeMu.Unlock()
		return err
	}
	err = engine.CloseWrite()
	if err == nil {
		err = c.flushOutPending()
	}
	deferLower := err == nil && c.outHeld.Load() > 0
	if deferLower {
		c.closeWritePending.Store(true)
	}
	c.writeMu.Unlock()
	if err != nil {
		return err
	}
	if deferLower {
		// Lower write half shuts in OnTurnEnd once outPending (including
		// close_notify) finishes draining; recheck now in case a concurrent
		// turn flushed outPending to 0 before closeWritePending was published.
		if c.outHeld.Load() == 0 {
			c.finishDeferredCloseWrite(ctx)
		}
		return nil
	}
	// Once close_notify has been flushed below, a non-half-open peer may
	// immediately reply with its own close_notify and FIN, closing the lower
	// socket before this call reaches lower.CloseWrite. That race is benign:
	// the lower write half is already shut.
	if err := ctx.Lower().CloseWrite(); err != nil && !errors.Is(err, net.ErrClosed) {
		return err
	}
	return nil
}

// State reports what the handshake settled on; before it settles, the zero
// ConnectionState. The connection the layer above holds reports it through
// uio.LayerOf.
//
// Before the handshake settles it reports the zero state without asking
// crypto/tls: the handshake's coroutine, suspended for input, holds the
// engine's handshake lock, so calling ConnectionState would block on it.
func (c *conn) State() ConnectionState {
	if !c.ready.Load() || c.tls == nil {
		return ConnectionState{}
	}
	return c.tls.ConnectionState()
}

func (c *conn) engine() (*stdtls.Conn, error) {
	if !c.ready.Load() || c.ended.Load() || c.tls == nil {
		return nil, net.ErrClosed
	}
	return c.tls, nil
}

// transportShutdown is crypto/tls abandoning the transport.
func (c *conn) transportShutdown() {
	c.transportClosed.Store(true)
}

func (c *conn) isGone() bool {
	return c.ended.Load() || c.transportClosed.Load()
}

func (c *conn) inOwnTurn() bool {
	return c.turnCheck != nil && c.turnCheck.DeferTurnFlush()
}

func (c *conn) stagingBound() int {
	if bound := c.tlsLayer.stagingBound; bound > 0 {
		return bound
	}
	return DefaultStagingBound
}

// compact drops the ciphertext the engine read. Turn-only.
func (c *conn) compact() {
	if c.readAt > 0 {
		c.pending = c.pending[:copy(c.pending, c.pending[c.readAt:])]
		c.readAt = 0
	}
}

// releasePending drops the ciphertext buffer once the engine drained it.
// The capacity goes with it: a turn's ciphertext is at most one socket read,
// and keeping it would cost every settled connection a buffer it never fills.
func (c *conn) releasePending() {
	c.pending, c.readAt = nil, 0
}
