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
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/internal/readcontrol"
	"github.com/urpc/uio/uws/internal/compress"
	"github.com/urpc/uio/uws/internal/extension"
	"github.com/urpc/uio/uws/internal/frame"
	"github.com/urpc/uio/uws/internal/handshake"
)

// initServerHandshake initializes a freshly acquired server handshakeState
// before the handshake state is published to c.handshake or the deadline
// registry, combining handshake counting and timer arming without redundant
// state.mu round-trips.
func (c *Conn) initServerHandshake(state *handshakeState, timeout time.Duration) {
	if timeout <= 0 {
		timeout = DefaultHandshakeTimeout
	}
	state.epoch++
	epoch := state.epoch
	shard := deadlineShardIndexFor(c)
	state.shard = shard
	state.shardSet = true
	state.expired = false
	if c.config != nil {
		state.counted = true
		c.config.stats.noteHandshaking(c)
	}
	c.handshake.Store(state)
	deadlineShardAt(shard).armNode(&state.deadline, c, deadlineKindHandshake, time.Now().Add(timeout).UnixNano(), epoch, true)
}

// startHandshakeTimer advances the handshake epoch before installing a timer.
// Epoch checks make callbacks from replaced timers harmless. Holding state.mu
// across armNode keeps arm and cancel strictly ordered on state.deadline.
func (c *Conn) startHandshakeTimer(timeout time.Duration) {
	if timeout <= 0 {
		timeout = DefaultHandshakeTimeout
	}
	state := c.ensureHandshakeState()
	at := time.Now().Add(timeout).UnixNano()
	state.mu.Lock()
	state.epoch++
	epoch := state.epoch
	stopContext := state.contextStop
	state.contextStop = nil
	// The shard is picked once per connection: arming and canceling must agree,
	// and a second arm must land where the cancel can reach it.
	if !state.shardSet {
		state.shard = deadlineShardIndexFor(c)
		state.shardSet = true
	}
	state.expired = false
	deadlineShardAt(state.shard).armNode(&state.deadline, c, deadlineKindHandshake, at, epoch, true)
	state.mu.Unlock()
	if stopContext != nil {
		stopContext()
	}
}

// watchHandshakeContext links one dial attempt to the same epoch as its timer.
// Whichever completion path wins removes and stops the other callback.
func (c *Conn) watchHandshakeContext(ctx context.Context) {
	if ctx == nil || ctx.Done() == nil {
		return
	}
	state := c.handshake.Load()
	if state == nil {
		return
	}
	state.mu.Lock()
	epoch := state.epoch
	if state.expired || c.state.Load()&(stateOpened|stateClosed) != 0 {
		state.mu.Unlock()
		return
	}
	state.mu.Unlock()

	stop := context.AfterFunc(ctx, func() {
		c.expireHandshake(state, epoch, context.Cause(ctx))
	})
	state.mu.Lock()
	stale := c.handshake.Load() != state || epoch != state.epoch || state.expired || c.state.Load()&(stateOpened|stateClosed) != 0
	var previous func() bool
	if !stale {
		previous = state.contextStop
		state.contextStop = stop
	}
	state.mu.Unlock()
	if previous != nil {
		previous()
	}
	if stale {
		stop()
	}
}

// expireHandshake wins only for the currently published state and epoch. It
// detaches all handshake resources before closing the transport so OnClose
// cannot observe half-cleaned state.
func (c *Conn) expireHandshake(state *handshakeState, epoch uint64, cause error) {
	if cause == nil {
		cause = context.Canceled
	}
	state.mu.Lock()
	if c.handshake.Load() != state || epoch != state.epoch || state.expired || c.state.Load()&(stateOpened|stateClosed) != 0 {
		state.mu.Unlock()
		return
	}
	state.expired = true
	wasHandshaking := state.counted
	state.counted = false
	resources := state.detachResourcesLocked(c)
	c.handshake.CompareAndSwap(state, nil)
	state.mu.Unlock()
	if wasHandshaking && c.config != nil {
		c.config.stats.stripeFor(c).handshaking.Add(-1)
	}
	resources.stop()
	_ = c.requestClose(cause)
}

func (c *Conn) beginHandshakeCount(state *handshakeState) {
	if c == nil || c.config == nil || state == nil {
		return
	}
	state.mu.Lock()
	if !state.counted {
		state.counted = true
		c.config.stats.noteHandshaking(c)
	}
	state.mu.Unlock()
}

// stopHandshakeTimer tears down the complete handshake state on rejection or
// transport close, including dial context hooks and hijack cleanup.
func (c *Conn) stopHandshakeTimer() {
	state := c.handshake.Load()
	if state == nil {
		return
	}
	state.mu.Lock()
	if c.handshake.Load() != state {
		state.mu.Unlock()
		return
	}
	state.expired = true
	wasHandshaking := state.counted
	state.counted = false
	resources := state.detachResourcesLocked(c)
	c.handshake.CompareAndSwap(state, nil)
	state.mu.Unlock()
	if wasHandshaking && c.config != nil {
		c.config.stats.stripeFor(c).handshaking.Add(-1)
	}
	resources.stop()
}

// markOpened atomically transitions a live handshake to open and stops its
// timeout sources. The state itself remains published through OnOpen so
// Conn.Request can expose an adopted HTTP request during that callback.
func (c *Conn) markOpened() bool {
	return c.markOpenedWithRequest(nil)
}

// markOpenedWithRequest is markOpened that also publishes a parsed native
// upgrade request under the same state.mu critical section before OnOpen runs.
func (c *Conn) markOpenedWithRequest(req *handshake.Request) bool {
	state := c.handshake.Load()
	if state == nil {
		return false
	}
	state.mu.Lock()
	if state.expired || c.handshake.Load() != state || c.state.Load()&(stateOpened|stateClosed) != 0 {
		state.mu.Unlock()
		return false
	}
	if req != nil {
		slot := state.requestSlot()
		*slot = *req
		state.request = slot
	}
	wasHandshaking := state.counted
	state.counted = false
	resources := state.detachResourcesLocked(c)
	c.state.Or(stateOpened)
	state.mu.Unlock()
	if c.config != nil {
		c.config.stats.noteUpgraded(c, wasHandshaking)
	}
	resources.stop()
	return true
}

type handshakeResources struct {
	contextStop func() bool
	cleanup     func()
}

// detachResourcesLocked invalidates timer/context callbacks while ownership of
// the handshake state is still serialized by its mutex, unlinking state.deadline
// before state.mu is released so a pooled state can never race arm/cancel.
func (state *handshakeState) detachResourcesLocked(c *Conn) handshakeResources {
	epoch := state.epoch
	state.epoch = epoch + 1
	if state.shardSet {
		deadlineShardAt(state.shard).cancelNode(&state.deadline, epoch)
	}
	resources := handshakeResources{
		contextStop: state.contextStop,
		cleanup:     state.cleanup,
	}
	state.contextStop = nil
	state.cleanup = nil
	return resources
}

func (resources handshakeResources) stop() {
	if resources.contextStop != nil {
		resources.contextStop()
	}
	if resources.cleanup != nil {
		resources.cleanup()
	}
}

func (c *Conn) ensureHandshakeState() *handshakeState {
	for {
		if state := c.handshake.Load(); state != nil {
			return state
		}
		state := &handshakeState{}
		if c.handshake.CompareAndSwap(nil, state) {
			return state
		}
	}
}

func (c *Conn) releaseHandshakeState(state *handshakeState) {
	if state != nil && c.handshake.CompareAndSwap(state, nil) {
		state.recycle()
	}
}

// readAvailable consumes borrowed UIO inbound chunks without copying complete
// frames. It yields after the connection's frame budget for one chunk so a
// hot connection returns to the scheduler and cannot monopolize one worker.
// A round that carries several frames batches the small replies they send and
// hands them to the transport together when it ends.
func (c *Conn) readAvailable() error {
	panicked := true
	defer func() {
		if panicked {
			c.finishReadAvailable(c.state.Load())
		}
	}()
	err := c.readRound()
	panicked = false
	if st := c.state.Load(); st&(stateBatching|stateDeferredClose) != 0 {
		c.finishReadAvailable(st)
	}
	if c.heartbeat != nil {
		c.heartbeatTick(time.Now())
	}
	return err
}

func (c *Conn) finishReadAvailable(st uint32) {
	if st&stateBatching != 0 {
		c.endRound(st)
		st = c.state.Load()
	}
	if st&stateDeferredClose != 0 {
		c.sendDeferredClose()
	}
}

func (c *Conn) readRound() error {
	c.readFrames = 0
	for {
		data := c.raw.PeekChunk()
		if len(data) == 0 {
			return nil
		}
		if !c.isOpened() {
			discard, err := c.consumeHandshake(data)
			if err != nil {
				_, _ = c.raw.Discard(len(data))
				return c.rejectHandshake(err)
			}
			_, _ = c.raw.Discard(discard)
			if !c.isOpened() {
				continue
			}
			if _, asLayer := c.handler.(layerSink); asLayer {
				// Layers above open after this callback returns; any trailing
				// frames remain in Lower() for the woken turn after open.
				return nil
			}
			continue
		}

		var consumed int
		var err error
		if c.parser == nil && c.assembler == nil && c.heartbeat == nil && c.config != nil && c.config.shortFramesMax >= 0 {
			var done bool
			consumed, done, err = c.consumeShortFrames(data)
			if !done && err == nil {
				var n int
				n, err = c.consumeFramesSlow(data[consumed:])
				consumed += n
			}
		} else {
			consumed, err = c.consumeFramesSlow(data)
		}
		if consumed > 0 {
			_, _ = c.raw.Discard(consumed)
		}
		if err != nil {
			if err == errReadPaused {
				return nil
			}
			if err == errReadBudget || errors.Is(err, errReadBudget) {
				if c.raw.InboundBuffered() > 0 {
					if wakeErr := c.raw.Wake(); wakeErr != nil {
						return fmt.Errorf("uws: wake buffered read: %w", wakeErr)
					}
				}
				return nil
			}
			if errors.Is(err, ErrClosed) {
				// This end's transport is closing or closed: stop consuming
				// instead of treating it as a protocol error, which would
				// close the transport before the peer completes the close
				// handshake.
				return nil
			}
			return c.protocolClose(err)
		}
		if consumed == 0 {
			return nil
		}
	}
}

// connFrameSink delivers a read round's frames to its connection and charges
// them against the round's budget. It is the Conn itself, so handing it to the
// incremental parser as a frame.Sink allocates nothing.
type connFrameSink Conn

func (sink *connFrameSink) AcceptFrame(f frame.Frame) error {
	c := (*Conn)(sink)
	if err := c.acceptFrame(f); err != nil {
		return err
	}
	return c.countFrame()
}

// consumeShortFrame delivers the frame a server reads most: complete, masked,
// unfragmented text or binary of seven-bit length, or of 16-bit length within
// the frame and message limits, with no message being reassembled. It makes
// ParseFrame's and acceptFrame's checks for that one shape directly,
// unmasking in place, and reports false, having consumed nothing, for any
// other frame or a frame that is not complete yet. When more input follows
// the frame, the round's replies are batched.
//
// limit is the connection's shortReadLimit: the largest seven-bit payload
// within the frame and message limits, or -1 when frames are not expected
// masked.
func (c *Conn) consumeShortFrame(src []byte, limit int) (int, bool, error) {
	if len(src) < 6 || c.assembler != nil {
		return 0, false, nil
	}
	b0, b1 := src[0], src[1]
	if b0-(0x80|byte(frame.Text)) > 1 || b1&0x80 == 0 {
		return 0, false, nil
	}
	n := int(b1 &^ 0x80)
	head := 2
	if n == 126 {
		// A 16-bit length, one header step wider at the same fused cost: the
		// length moves the mask key and payload two bytes on. The frame and
		// message limits gate this branch, where the seven-bit one is
		// bounded by its encoding. 64-bit lengths keep the generic path.
		if limit < 0 || len(src) < 8 {
			return 0, false, nil
		}
		n = int(binary.BigEndian.Uint16(src[2:4]))
		head = 4
		// A length under 126 encoded in 16 bits is not canonical: the
		// generic parser refuses it with a protocol error.
		if n < 126 || (c.config.parser.MaxFramePayload != 0 && uint64(n) > c.config.parser.MaxFramePayload) ||
			(c.config.assembler.MaxMessage != 0 && uint64(n) > c.config.assembler.MaxMessage) {
			return 0, false, nil
		}
	} else if n > limit {
		return 0, false, nil
	}
	if len(src) < head+4+n {
		return 0, false, nil
	}
	size := head + 4 + n
	payload := src[head+4 : size : size]
	// From VectorUnmaskMin bytes the frame package's vector unmask beats the
	// fused word loop: a binary payload needs no ASCII verdict for the UTF-8
	// check below, and a text payload takes it from the same pass.
	ascii := false
	switch {
	case n < frame.VectorUnmaskMin:
		ascii = unmaskShort(payload, binary.LittleEndian.Uint32(src[head:head+4]))
	case b0 == 0x80|byte(frame.Binary):
		frame.Unmask(payload, [4]byte(src[head:head+4]))
	default:
		ascii = frame.UnmaskASCII(payload, [4]byte(src[head:head+4]))
	}
	if size < len(src) {
		c.beginWriteBatch()
	}
	st := c.state.Load()
	if st&stateClosed != 0 {
		return size, true, ErrClosed
	}
	opcode := frame.OpCode(b0 & 0x0f)
	if opcode == frame.Text && !ascii && c.config.assembler.ValidateUTF8 && !frame.ValidUTF8(payload) {
		return size, true, frame.ErrInvalidUTF8
	}
	// notifyMessage, inline: this runs for every frame of a pipelined round.
	// A close in progress drops the data without a callback, so the round
	// keeps consuming and the peer's Close still completes the handshake.
	if st&stateClosing != 0 {
		return size, true, nil
	}
	if st&stateControlActive != 0 {
		c.clearControlBurst()
	}
	if handler := c.handler; handler != nil {
		handler.OnMessage(c, Message{typ: messageType(opcode), payload: payload})
	}
	return size, true, nil
}

// unmaskShort unmasks a short payload in place a word at a time, key being the
// four mask bytes read little-endian, and reports whether the result is all
// ASCII, which settles a text payload's UTF-8 check in the same pass.
func unmaskShort(payload []byte, key uint32) bool {
	key64 := uint64(key) | uint64(key)<<32
	var seen uint64
	for len(payload) >= 8 {
		word := binary.LittleEndian.Uint64(payload) ^ key64
		binary.LittleEndian.PutUint64(payload, word)
		seen |= word
		payload = payload[8:]
	}
	if len(payload) >= 4 {
		word := binary.LittleEndian.Uint32(payload) ^ key
		binary.LittleEndian.PutUint32(payload, word)
		seen |= uint64(word)
		payload = payload[4:]
	}
	for i := range payload {
		b := payload[i] ^ byte(key)
		key >>= 8
		payload[i] = b
		seen |= uint64(b)
	}
	return seen&0x8080808080808080 == 0
}

// maxFragmentReadFrames caps the frames one read round consumes while a
// fragmented message is open, yielding via Wake so multi-fragment streams
// interleave fairly with pending handshakes and short requests on the shard.
const maxFragmentReadFrames = 8

// countFrame charges a delivered frame against the round's budget.
func (c *Conn) countFrame() error {
	c.readFrames++
	if c.heartbeat != nil {
		c.heartbeat.parsed.Add(1)
	}
	if c.state.Load()&stateAnyReadPaused != 0 {
		return errReadPaused
	}
	frameBudget := int32(minFramesPerDataEvent)
	if c.config != nil && c.config.maxFramesPerDataEvent > 0 {
		frameBudget = int32(c.config.maxFramesPerDataEvent)
	}
	if c.assembler != nil && frameBudget > maxFragmentReadFrames {
		frameBudget = maxFragmentReadFrames
	}
	if c.readFrames >= frameBudget {
		return errReadBudget
	}
	return nil
}

// consumeFrames is feedFrames for a read round: complete frames are parsed in
// place and delivered without an intermediate callback, and only a frame that
// spans input chunks takes a pooled incremental parser. That parser finishes
// the one frame it holds and no more: a pipelining peer keeps several batches
// in flight, so most reads of a busy round start inside a frame, and the
// frames after it belong on the paths below like any others.
//
// The hot short-frame loop lives in its own small function (consumeShortFrames)
// so its stack frame stays tiny and avoids spilling and reloading loop state
// across every handler.OnMessage call.
func (c *Conn) consumeFrames(data []byte) (int, error) {
	if c.parser == nil && c.assembler == nil && c.heartbeat == nil && c.config != nil && c.config.shortFramesMax >= 0 {
		prevFrames := c.readFrames
		consumed, done, err := c.consumeShortFrames(data)
		// consumeShortFrames only delivers short data frames and never handles
		// Ping/Pong, so clearing any active control-burst state once per batch
		// is equivalent to checking on every frame while keeping the tight loop
		// branch-free.
		if c.readFrames > prevFrames && c.state.Load()&(stateControlActive|stateClosing) == stateControlActive {
			c.clearControlBurst()
		}
		if done || err != nil {
			return consumed, err
		}
		n, err := c.consumeFramesSlow(data[consumed:])
		return consumed + n, err
	}
	return c.consumeFramesSlow(data)
}

// consumeShortFrames consumes complete, masked, unfragmented 7-bit server data
// frames below frame.VectorUnmaskMin. It stops and returns done=false on any
// other frame shape or incomplete frame so consumeFramesSlow can take over.
func (c *Conn) consumeShortFrames(data []byte) (int, bool, error) {
	st := c.state.Load()
	if st&stateAnyReadPaused != 0 {
		return 0, true, errReadPaused
	}
	cfg := c.config
	shortMax := cfg.shortFramesMax
	frameBudget := cfg.frameBudget
	validateUTF8 := cfg.assembler.ValidateUTF8
	handler := c.handler
	frames := c.readFrames
	batching := st&stateBatching != 0
	pos := 0
	total := len(data)
	for pos < total {
		if pos != 0 {
			st = c.state.Load()
		}
		if st&(stateAnyReadPaused|stateClosed) != 0 {
			c.readFrames = frames
			if st&stateAnyReadPaused != 0 {
				return pos, true, errReadPaused
			}
			return pos, true, ErrClosed
		}
		rem := total - pos
		if rem < 6 {
			c.readFrames = frames
			return pos, false, nil
		}
		b0, b1 := data[pos], data[pos+1]
		if b0-(0x80|byte(frame.Text)) > 1 || b1&0x80 == 0 {
			c.readFrames = frames
			return pos, false, nil
		}
		n := int(b1 & 0x7f)
		size := 6 + n
		if n > shortMax || rem < size {
			c.readFrames = frames
			return pos, false, nil
		}
		payloadStart := pos + 6
		payloadEnd := pos + size
		payload := data[payloadStart:payloadEnd:payloadEnd]
		key := binary.LittleEndian.Uint32(data[pos+2 : payloadStart])
		var seen uint64
		p := payload
		if len(p) >= 8 {
			key64 := uint64(key) | uint64(key)<<32
			for len(p) >= 8 {
				w := binary.LittleEndian.Uint64(p) ^ key64
				binary.LittleEndian.PutUint64(p, w)
				seen |= w
				p = p[8:]
			}
		}
		if len(p) >= 4 {
			w := binary.LittleEndian.Uint32(p) ^ key
			binary.LittleEndian.PutUint32(p, w)
			seen |= uint64(w)
			p = p[4:]
		}
		switch len(p) {
		case 3:
			x0, x1, x2 := p[0]^byte(key), p[1]^byte(key>>8), p[2]^byte(key>>16)
			p[0], p[1], p[2] = x0, x1, x2
			seen |= uint64(x0 | x1 | x2)
		case 2:
			x0, x1 := p[0]^byte(key), p[1]^byte(key>>8)
			p[0], p[1] = x0, x1
			seen |= uint64(x0 | x1)
		case 1:
			x0 := p[0] ^ byte(key)
			p[0] = x0
			seen |= uint64(x0)
		}
		pos = payloadEnd
		if !batching && pos < total {
			c.beginWriteBatch()
			batching = true
		}
		op := b0 & 0x0f
		if op == byte(frame.Text) && seen&0x8080808080808080 != 0 && validateUTF8 && !frame.ValidUTF8(payload) {
			c.readFrames = frames
			return pos, true, frame.ErrInvalidUTF8
		}
		if st&stateClosing == 0 && handler != nil {
			// frame.Text == 1 == TextMessage and frame.Binary == 2 == BinaryMessage.
			handler.OnMessage(c, Message{typ: MessageType(op), payload: payload})
		}
		frames++
		if frames >= frameBudget {
			c.readFrames = frames
			if c.state.Load()&stateAnyReadPaused != 0 {
				return pos, true, errReadPaused
			}
			return pos, true, errReadBudget
		}
	}
	c.readFrames = frames
	return pos, true, nil
}

func (c *Conn) consumeFramesSlow(data []byte) (int, error) {
	if c.state.Load()&stateAnyReadPaused != 0 {
		return 0, errReadPaused
	}
	sink := (*connFrameSink)(c)
	consumed := 0
	batching := c.state.Load()&stateBatching != 0
	if c.parser != nil {
		if !batching {
			c.beginWriteBatch()
			batching = true
		}
		c.parser.AttachAssembler(c.assembler)
		n, err := c.parser.FinishFrame(data, sink)
		consumed = n
		if err != nil || c.parser.AtFrameBoundary() {
			releaseIncrementalParser(c.parser)
			c.parser = nil
		}
		if err != nil || c.parser != nil {
			return consumed, err
		}
	}
	cfg := c.frameParserConfig()
	limit := -1
	frameBudget := int32(minFramesPerDataEvent)
	if c.config != nil {
		limit = c.config.shortReadLimit
		if c.config.maxFramesPerDataEvent > 0 {
			frameBudget = int32(c.config.maxFramesPerDataEvent)
		}
	}
	heartbeat := c.heartbeat
	frames := c.readFrames
	for consumed < len(data) {
		if c.state.Load()&stateAnyReadPaused != 0 {
			c.readFrames = frames
			return consumed, errReadPaused
		}
		src := data[consumed:]
		c.readFrames = frames
		if size, ok, err := c.consumeShortFrame(src, limit); ok {
			consumed += size
			if err == nil {
				frames++
				c.readFrames = frames
				if heartbeat != nil {
					heartbeat.parsed.Add(1)
				}
				if c.state.Load()&stateAnyReadPaused != 0 {
					return consumed, errReadPaused
				}
				if frames >= frameBudget {
					return consumed, errReadBudget
				}
				continue
			}
			return consumed, err
		}
		parsed, size, complete, err := frame.ParseFrame(src, cfg)
		if err != nil {
			return consumed, err
		}
		if !complete {
			if !batching {
				c.beginWriteBatch()
				batching = true
			}
			parser := acquireIncrementalParser(cfg)
			parser.AttachAssembler(c.assembler)
			n, err := parser.FeedTo(src, sink)
			consumed += n
			if err != nil || parser.AtFrameBoundary() {
				releaseIncrementalParser(parser)
			} else {
				c.parser = parser
			}
			return consumed, err
		}
		consumed += size
		if !batching && consumed < len(data) {
			// More input follows this frame: batch the round's replies.
			c.beginWriteBatch()
			batching = true
		}
		if err := sink.AcceptFrame(parsed); err != nil {
			return consumed, err
		}
		frames = c.readFrames
	}
	c.readFrames = frames
	return consumed, nil
}

// Complete frames bypass this pool; only state spanning input reads is stored.
var incrementalParserPool sync.Pool
var fragmentedMessagePool sync.Pool

func acquireIncrementalParser(cfg *frame.ParserConfig) *frame.Parser {
	parser, _ := incrementalParserPool.Get().(*frame.Parser)
	if parser == nil {
		parser = &frame.Parser{}
	}
	parser.Init(cfg)
	return parser
}

func releaseIncrementalParser(parser *frame.Parser) {
	if parser == nil {
		return
	}
	parser.Init(nil)
	incrementalParserPool.Put(parser)
}

func acquireMessageAssembler(cfg *frame.AssemblerConfig) *frame.Assembler {
	assembler, _ := fragmentedMessagePool.Get().(*frame.Assembler)
	if assembler == nil {
		assembler = &frame.Assembler{}
	}
	assembler.InitReuse(cfg)
	return assembler
}

func releaseMessageAssembler(assembler *frame.Assembler) {
	if assembler == nil {
		return
	}
	assembler.InitReuse(nil)
	fragmentedMessagePool.Put(assembler)
}

// feedFrames keeps the zero-allocation ParseFrame path for complete frames and
// acquires a stateful parser only when a frame spans inbound chunks.
func (c *Conn) feedFrames(data []byte, emit func(frame.Frame) error) (int, error) {
	if c.parser != nil {
		consumed, err := c.parser.Feed(data, emit)
		if err != nil || c.parser.AtFrameBoundary() {
			releaseIncrementalParser(c.parser)
			c.parser = nil
		}
		return consumed, err
	}

	consumed := 0
	cfg := c.frameParserConfig()
	for consumed < len(data) {
		parsed, size, complete, err := frame.ParseFrame(data[consumed:], cfg)
		if err != nil {
			return consumed, err
		}
		if !complete {
			parser := acquireIncrementalParser(cfg)
			n, err := parser.Feed(data[consumed:], emit)
			consumed += n
			if err != nil || parser.AtFrameBoundary() {
				releaseIncrementalParser(parser)
			} else {
				c.parser = parser
			}
			return consumed, err
		}
		consumed += size
		if err := emit(parsed); err != nil {
			return consumed, err
		}
	}
	return consumed, nil
}

func (c *Conn) releaseParser() {
	if c.parser == nil {
		return
	}
	releaseIncrementalParser(c.parser)
	c.parser = nil
}

// releaseReadState runs in the serialized terminal callback.
func (c *Conn) releaseReadState() {
	c.releaseParser()
	c.releaseAssembler()
}

// consumeHandshake incrementally accumulates the bounded HTTP header, installs
// negotiated compression, writes the server response, and reports how many
// bytes of data belonged to the HTTP handshake (leaving any trailing WebSocket
// frame bytes in the transport's inbound buffer).
func (c *Conn) consumeHandshake(data []byte) (int, error) {
	state := c.handshake.Load()
	if state == nil {
		return len(data), ErrClosed
	}
	if c.isClient() {
		state.data = append(state.data, data...)
		tail, err := c.consumeClientHandshake()
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return len(data), nil
		}
		if err != nil {
			return len(data), err
		}
		return len(data) - tail, nil
	}
	// A request that arrived in one read is parsed where it lies: the read
	// round discards it only after this returns, and OnOpen, the last user of
	// the request, runs before. Only a request split across reads is gathered
	// into state.data.
	input := data
	if len(state.data) > 0 {
		state.data = append(state.data, data...)
		input = state.data
	}
	req, consumed, err := handshake.ParseServerRequest(input, handshake.ServerOptions{
		MaxHeaderBytes: c.config.maxHeaderBytes,
		CheckOrigin:    c.config.checkOrigin,
	})
	if err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			if len(state.data) == 0 {
				state.data = append(state.data, data...)
			}
			return len(data), nil
		}
		return len(data), err
	}
	if authorize := c.config.authorize; authorize != nil {
		request, err := req.BuildHTTP()
		if err != nil {
			return len(data), err
		}
		populateHTTPRequest(c.raw, request)
		req.HTTP = request
		userdata, err := authorize(request)
		if err != nil {
			return len(data), &authorizeError{err}
		}
		c.userData = userdata
	}
	var protocol string
	if len(req.Subprotocols) > 0 && len(c.config.subprotocols) > 0 {
		protocol = handshake.SelectSubprotocol(req.Subprotocols, c.config.subprotocols)
	}
	var params compress.Params
	var extensions string
	if c.config.compressionEnabled && len(req.Extensions) > 0 {
		params, extensions, err = extension.NegotiateServerWithPolicy(req.Extensions, true, !c.config.compressionContextTakeover)
		if err != nil {
			return len(data), err
		}
		params.Level = c.config.compressionLevel
	}
	if params.Enabled {
		c.state.And(^stateFastSend)
		c.compression = &compressionState{
			encoder: compress.NewEncoderWithWindow(params.Level, params.ServerNoContextTakeover, params.ServerMaxWindowBits),
			decoder: compress.NewDecoderWithWindow(params.ClientNoContextTakeover, params.ClientMaxWindowBits),
		}
	}
	responseSize := handshake.ServerResponseSize(protocol, extensions)
	if c.reserver != nil {
		if dst, reserved, err := c.reserver.ReserveTurnWrite(responseSize); reserved {
			if err != nil {
				return len(data), err
			}
			handshake.AppendServerResponse(dst[:0], req, protocol, extensions)
		} else {
			response := uio.AcquireBuffer(responseSize)
			wire := handshake.AppendServerResponse(response.AvailableBuffer()[:0], req, protocol, extensions)
			response.CommitWrite(len(wire))
			if err := c.writeTransportOwned(response); err != nil {
				return len(data), err
			}
			if err := c.raw.Flush(); err != nil {
				return len(data), err
			}
		}
	} else {
		response := uio.AcquireBuffer(responseSize)
		wire := handshake.AppendServerResponse(response.AvailableBuffer()[:0], req, protocol, extensions)
		response.CommitWrite(len(wire))
		if err := c.writeTransportOwned(response); err != nil {
			return len(data), err
		}
		if err := c.raw.Flush(); err != nil {
			return len(data), err
		}
	}
	c.setSubprotocol(protocol)
	if !c.markOpenedWithRequest(&req) {
		return len(data), context.DeadlineExceeded
	}
	if c.heartbeat != nil {
		c.beginHeartbeat()
	}
	tail := len(input) - consumed
	c.notifyOpen()
	return len(data) - tail, nil
}

// consumeClientHandshake validates and parses the response once, negotiates
// extensions from that result, and reports the unconsumed post-header byte
// length in state.data.
func (c *Conn) consumeClientHandshake() (int, error) {
	state := c.handshake.Load()
	if state == nil {
		return 0, ErrClosed
	}
	consumed, protocol, extensions, err := handshake.ValidateClientResponse(state.data, state.clientKey, c.config.subprotocols, c.config.maxHeaderBytes)
	if err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return 0, err
		}
		if refused := clientHandshakeError(err); refused != err {
			return 0, refused
		}
		return 0, fmt.Errorf("uws: validate server handshake: %w", err)
	}
	params, err := extension.NegotiateClient(extensions, c.config.compressionEnabled)
	if err != nil {
		return 0, err
	}
	params.Level = c.config.compressionLevel
	if params.Enabled {
		c.state.And(^stateFastSend)
		c.compression = &compressionState{
			encoder: compress.NewEncoderWithWindow(params.Level, params.ClientNoContextTakeover, params.ClientMaxWindowBits),
			decoder: compress.NewDecoderWithWindow(params.ServerNoContextTakeover, params.ServerMaxWindowBits),
		}
	}
	c.setSubprotocol(protocol)
	if !c.markOpened() {
		return 0, context.DeadlineExceeded
	}
	if c.heartbeat != nil {
		c.beginHeartbeat()
	}
	tail := len(state.data) - consumed
	c.notifyOpen()
	return tail, nil
}

// rejectHandshake ends a connection whose handshake failed with err. A
// server answers with the refusal err calls for (see rejectResponse) and
// closes gracefully once the answer has drained from OutboundBuffered. The
// returned error is the one the read round reports.
func (c *Conn) rejectHandshake(err error) error {
	if c.state.Load()&(stateOpened|stateClosed) != 0 {
		return err
	}
	if c.isClient() {
		_ = c.requestClose(err)
		return err
	}
	response := rejectResponse(err)
	buffer := uio.AcquireBuffer(len(response))
	_, _ = buffer.Write(response)
	if writeErr := c.writeTransportOwned(buffer); writeErr != nil {
		return err
	}
	if closeErr := c.closeTransport(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
		return errors.Join(err, closeErr)
	}
	return &ownedProtocolClose{cause: err}
}

// requestClose asks this end's connection to close. A plain Conn closes its
// transport; one running as a layer asks the stack, so the Close frame its
// layer sends and the drain the stack waits for run as one close from this
// layer. A graceful cause closes gracefully, anything else aborts.
func (c *Conn) requestClose(cause error) error {
	graceful := cause == nil || errors.Is(cause, io.EOF)
	if sink, ok := c.handler.(layerSink); ok {
		if graceful {
			return sink.w.ctx.Close()
		}
		return sink.w.ctx.Abort(cause)
	}
	if closer, ok := c.raw.(uio.Conn); ok {
		if graceful {
			return closer.Close()
		}
		return closer.Abort(cause)
	}
	return net.ErrClosed
}

// closeTransport requests graceful transport shutdown. The raw connection
// closes once a deferred Close frame went out and every accepted byte retired,
// bounded by the close timer.
func (c *Conn) closeTransport() error {
	c.markClosing()
	if !c.writes.close.requestTransportClose() {
		return nil
	}
	if err := c.flush(); err != nil && !errors.Is(err, net.ErrClosed) {
		return err
	}
	if closed, err := c.tryCloseTransport(); closed {
		return err
	}
	c.ensureCloseTimer()
	_, err := c.tryCloseTransport()
	return err
}

func (c *Conn) closeTimeout() time.Duration {
	if c.config == nil || c.config.closeTimeout <= 0 {
		return DefaultCloseTimeout
	}
	return c.config.closeTimeout
}

// armCloseTimerLocked arms the connection's close timeout in its single shard.
// The state mutex stays held across the registry update so an arm and a cancel
// from another goroutine cannot interleave into a lost or duplicated entry.
func (c *Conn) armCloseTimerLocked(state *closeTimerState, replace bool) {
	if !state.hasShard {
		state.shard = deadlineShardIndexFor(c)
		state.hasShard = true
	}
	deadlineShardAt(state.shard).armNode(&state.deadline, c, deadlineKindClose, time.Now().Add(c.closeTimeout()).UnixNano(), 0, replace)
}

func (c *Conn) startCloseTimer() {
	if c.isClosed() {
		return
	}
	state := c.ensureCloseTimerState()
	state.mu.Lock()
	defer state.mu.Unlock()
	if c.isClosed() {
		return
	}
	c.armCloseTimerLocked(state, true)
}

func (c *Conn) ensureCloseTimer() {
	if c.isClosed() {
		return
	}
	state := c.ensureCloseTimerState()
	state.mu.Lock()
	defer state.mu.Unlock()
	if c.isClosed() {
		return
	}
	c.armCloseTimerLocked(state, false)
}

// tryCloseTransport claims shutdown once a deferred Close frame went out and
// all accepted wire bytes have completed. The claim is terminal even before
// UIO reports OnClose, so another close request cannot close the transport
// again.
func (c *Conn) tryCloseTransport() (bool, error) {
	if c.writes.close.closePending() {
		return c.closePendingTransport()
	}
	return false, nil
}

func (c *Conn) closePendingTransport() (bool, error) {
	if !c.writes.close.claimPendingTransportClose(c.OutboundBuffered()) {
		if c.config != nil && c.config.heartbeatInterval <= 0 && !c.config.observeTraffic {
			c.ensureCloseWatch()
			if !c.writes.close.claimPendingTransportClose(c.OutboundBuffered()) {
				return false, nil
			}
		} else {
			return false, nil
		}
	}
	c.stopCloseTimer()
	return true, c.requestClose(io.EOF)
}

// abortTransport claims the same terminal responsibility as a graceful drain.
// A timer, a broken stream, and a protocol error may race; only one reaches
// UIO.
func (c *Conn) abortTransport(err error) {
	c.state.And(^stateFastSend)
	if !c.writes.close.claimAbort() {
		return
	}
	c.stopCloseTimer()
	_ = c.requestClose(err)
}

// markClosing records that this end is closing the connection: messages
// that arrive meanwhile are dropped, and any held read pause is released so
// the peer's Close reply can finish the handshake.
func (c *Conn) markClosing() {
	c.state.Or(stateClosing)
	c.releaseReadPauses()
}

func (c *Conn) stopCloseTimer() {
	metadata := c.metadata.Load()
	if metadata == nil {
		return
	}
	metadata.mu.Lock()
	defer metadata.mu.Unlock()
	state := metadata.closeTimer
	if state == nil {
		return
	}
	// The state's own lock, as an arm holds it: the registration is written
	// under it, not under the metadata's.
	state.mu.Lock()
	defer state.mu.Unlock()
	if !state.hasShard {
		return
	}
	deadlineShardAt(state.shard).cancelNode(&state.deadline, 0)
}

// ensureCloseTimerState keeps the close timer in the connection's metadata,
// created with it and reached under its lock.
func (c *Conn) ensureCloseTimerState() *closeTimerState {
	metadata := c.ensureMetadata()
	metadata.mu.Lock()
	defer metadata.mu.Unlock()
	if metadata.closeTimer == nil {
		metadata.closeTimer = &closeTimerState{}
	}
	return metadata.closeTimer
}

// acceptFrame bypasses assembler allocation for complete messages and control
// frames. Fragmented state is pooled and released at every message boundary or
// error.
func (c *Conn) acceptFrame(f frame.Frame) error {
	if c.isClosed() {
		return ErrClosed
	}
	if c.assembler == nil {
		if f.Fin && !f.RSV1 && (f.Opcode == frame.Binary || f.Opcode == frame.Text) {
			// A complete uncompressed message, the common case: the checks
			// frame.AcceptSingle makes for it, without its callbacks.
			cfg := &c.config.assembler
			if cfg.MaxMessage != 0 && uint64(len(f.Payload)) > cfg.MaxMessage {
				return frame.ErrMessageTooBig
			}
			if f.Opcode == frame.Text && cfg.ValidateUTF8 && !frame.ValidUTF8(f.Payload) {
				return frame.ErrInvalidUTF8
			}
			return c.notifyMessage(Message{typ: messageType(f.Opcode), payload: f.Payload})
		}
		if frame.IsControl(f.Opcode) || ((f.Opcode == frame.Text || f.Opcode == frame.Binary) && f.Fin) {
			return frame.AcceptSingle(f, &c.config.assembler, c.acceptControl, c.acceptMessage)
		}
	}
	if c.assembler == nil {
		c.assembler = acquireMessageAssembler(&c.config.assembler)
	}
	assembler := c.assembler
	err := assembler.Accept(f, c.acceptControl, c.acceptMessage)
	if err != nil || assembler.AtMessageBoundary() {
		c.releaseAssembler()
	}
	return err
}

func (c *Conn) releaseAssembler() {
	if c.assembler == nil {
		return
	}
	releaseMessageAssembler(c.assembler)
	c.assembler = nil
}

// acceptMessage delivers a borrowed payload. Compressed messages are expanded
// under MaxMessageSize before UTF-8 validation and callback delivery.
func (c *Conn) acceptMessage(message frame.Message) error {
	if message.Compressed {
		if c.compression == nil || c.compression.decoder == nil {
			return frame.ErrProtocol
		}
		return c.compression.decoder.DecodeBorrowed(message.Payload, c.maxMessageSizeInt(), func(payload []byte) error {
			if message.Opcode == frame.Text && c.utf8ValidationEnabled() && !frame.ValidUTF8(payload) {
				return frame.ErrInvalidUTF8
			}
			return c.notifyMessage(Message{typ: messageType(message.Opcode), payload: payload})
		})
	}
	return c.notifyMessage(Message{typ: messageType(message.Opcode), payload: message.Payload})
}

// acceptControl handles Ping/Pong/Close inline with frame order. Pong nonces
// must match the outstanding heartbeat; arbitrary Pong frames do not reset it.
func (c *Conn) acceptControl(f frame.Frame) error {
	switch f.Opcode {
	case frame.Ping:
		if c.readFrames >= minRoundPingBurst && c.notePingBurst() {
			return errControlBurst
		}
		err := c.sendPong(f.Payload)
		if errors.Is(err, ErrBackpressure) {
			// The outbound limit is full: the Pong cannot be sent now and must
			// not close the connection over it. A single drop loses only this
			// keepalive exchange; sustained drops pause inbound reads until
			// half of MaxOutboundBuffered drains so a peer that never reads
			// experiences TCP backpressure instead of burning server CPU.
			if c.notePongBackpressure() {
				return errReadPaused
			}
			return nil
		}
		if errors.Is(err, ErrClosed) {
			// A close in progress answers no Pings; the round goes on
			// consuming so the peer's Close still completes the handshake.
			return nil
		}
		if err == nil && c.state.Load()&stateControlActive != 0 {
			c.clearPongDrops()
		}
		return err
	case frame.Pong:
		if c.heartbeat != nil && len(f.Payload) == 8 {
			c.heartbeat.acknowledgePing(binary.BigEndian.Uint64(f.Payload))
		}
		return nil
	case frame.Close:
		code := frame.CloseCode(f.Payload)
		reason := ""
		if len(f.Payload) > 2 {
			reason = string(f.Payload[2:])
		}
		c.setCloseReason(code, reason)
		if err := c.sendCloseFrame(f.Payload); err != nil && !errors.Is(err, ErrClosed) {
			return err
		}
		return c.closeTransport()
	default:
		return frame.ErrProtocol
	}
}

// ownedProtocolClose marks the one error path where the Close frame has taken
// responsibility for transport shutdown. Other errors must reach UIO even if
// the connection happens to be closing concurrently.
type ownedProtocolClose struct{ cause error }

func (err *ownedProtocolClose) Error() string { return err.cause.Error() }
func (err *ownedProtocolClose) Unwrap() error { return err.cause }

func protocolCloseOwnsTransport(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := err.(*ownedProtocolClose); ok {
		return true
	}
	var owned *ownedProtocolClose
	return errors.As(err, &owned)
}

// protocolClose maps parser/resource errors to RFC close codes, attempts to
// flush the Close frame, and preserves both protocol and transport failures.
func (c *Conn) protocolClose(err error) error {
	c.setCloseError(err)
	code := uint16(1002)
	if errors.Is(err, frame.ErrInvalidUTF8) {
		code = 1007
	} else if errors.Is(err, errControlBurst) {
		code = 1008
	} else if errors.Is(err, frame.ErrMessageTooBig) || errors.Is(err, compress.ErrTooLarge) {
		code = 1009
	}
	payload := []byte{byte(code >> 8), byte(code)}
	writeErr := c.sendCloseFrame(payload)
	c.markClosing()
	if writeErr != nil {
		c.abortTransport(errors.Join(err, writeErr))
		return errors.Join(err, writeErr)
	}
	// Pause inbound reads before starting graceful transport close: once a
	// protocol/UTF-8/size violation occurred, no peer Close handshake is waited
	// for, and pausing stops a noisy peer from pumping further read turns
	// while any queued outbound bytes drain.
	_ = readcontrol.NewPause(c.raw).Pause()
	if closeErr := c.closeTransport(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
		c.abortTransport(errors.Join(err, closeErr))
		return errors.Join(err, closeErr)
	}
	return &ownedProtocolClose{cause: err}
}

func messageType(op frame.OpCode) MessageType {
	if op == frame.Text {
		return TextMessage
	}
	return BinaryMessage
}
