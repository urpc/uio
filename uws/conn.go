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
	"crypto/tls"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/urpc/uio"
	"github.com/urpc/uio/internal/plocal"
	"github.com/urpc/uio/internal/userdata"
	"github.com/urpc/uio/internal/writecontrol"
	"github.com/urpc/uio/uws/internal/compress"
	"github.com/urpc/uio/uws/internal/frame"
	"github.com/urpc/uio/uws/internal/handshake"
)

// Conn is an established or handshaking WebSocket connection. UIO serializes
// protocol and handler callbacks per connection; atomics here coordinate
// external writers, timers, heartbeat scanning, and transport callbacks. The
// fields every message touches come first, so they share as few cache lines
// as the struct's size class allows.
type Conn struct {
	// Hot per-message and per-round fields packed into the first two cache lines
	// (0..127) so steady-state reads and writes touch two lines instead of three.
	raw      uio.Lower
	reserver writecontrol.TurnReserver
	handler  Handler
	batch    *uio.Buffer // small frames batched during a read round (borrowed from reserver or owned); guarded by writes.mu
	config   *connConfig

	writes connWriteState
	// state packs connection lifecycle, round batching, read pause, and fast-send
	// eligibility bits into one word so hot paths pay a single atomic load.
	state atomic.Uint32
	// turnBasePlusOne is 0 when batch is nil or owned by Conn; when positive,
	// batch is borrowed from reserver and bytes before turnBasePlusOne-1 were
	// already committed to the transport. Guarded by writes.mu.
	turnBasePlusOne int32
	readFrames      int32 // frames delivered in the current read round
	parser          *frame.Parser    // retained only while a frame spans input reads
	assembler       *frame.Assembler // retained only while a fragmented message is open
	heartbeat       *heartbeatState

	// Cold lifecycle and optional fields (128..183).
	compression *compressionState
	metadata    atomic.Pointer[connMetadata]
	handshake   atomic.Pointer[handshakeState]
	userData    any
	// selfBox holds c itself as a pre-boxed interface value set once at
	// creation and never mutated afterward, so attaching c to uio.Conn via
	// userdata.SetBox avoids a per-connection heap allocation.
	selfBox any
}

func (c *Conn) attachUserdata(raw uio.Conn) {
	if !userdata.SetBox(raw, &c.selfBox) {
		raw.SetUserdata(c)
	}
}

// setRaw installs the transport the connection runs on and subscribes to
// writecontrol progress notifications on layered transports. It reports whether
// the transport is layered or drives a layerSink.
func (c *Conn) setRaw(raw uio.Lower) bool {
	c.raw = raw
	c.reserver, _ = raw.(writecontrol.TurnReserver)
	_, asLayer := c.handler.(layerSink)
	if !asLayer && uio.LayerOf(raw) == nil {
		return false
	}
	c.state.And(^stateFastSend)
	ctrl := writecontrol.ControlOf(raw)
	if ctrl.Inexact() {
		c.writes.close.flags.Or(inexactWireFlag)
	}
	if ctrl != nil {
		if asLayer {
			c.writes.close.flags.Or(closeWatchArmed)
		}
		ctrl.Watch(func(sent int) {
			if asLayer || sent == 0 {
				c.onTransportProgress(sent)
			}
		})
	}
	return true
}

func (c *Conn) ensureCloseWatch() {
	if c == nil || c.raw == nil {
		return
	}
	c.state.And(^stateFastSend)
	if c.writes.close.flags.Or(closeWatchArmed)&closeWatchArmed == 0 {
		writecontrol.Watch(c.raw, func(sent int) {
			c.onTransportProgress(sent)
		})
	}
}

func (c *Conn) initFastSend() {
	cfg := c.config
	if cfg == nil || cfg.client || c.heartbeat != nil || c.compression != nil ||
		cfg.shortSendLimit < 125 || cfg.writeBufferedThreshold <= 127 ||
		c.state.Load()&stateEnforceOutbound != 0 {
		return
	}
	if _, asLayer := c.handler.(layerSink); asLayer {
		return
	}
	if c.raw != nil && uio.LayerOf(c.raw) != nil {
		return
	}
	c.state.Or(stateFastSend)
}

func (c *Conn) isOpened() bool    { return c.state.Load()&stateOpened != 0 }
func (c *Conn) isClosing() bool   { return c.state.Load()&stateClosing != 0 }
func (c *Conn) isClosed() bool    { return c.state.Load()&stateClosed != 0 }
func (c *Conn) claimClosed() bool { return c.state.Or(stateClosed)&stateClosed == 0 }

func (c *Conn) inexactWire() bool {
	return c.writes.close.flags.Load()&inexactWireFlag != 0
}

func (c *Conn) onTransportProgress(sent int) {
	c.transportSent(sent)
	if c.state.Load()&statePongPaused != 0 {
		c.maybeResumePongBackpressure()
	}
	if c.writes.close.closePending() {
		_, _ = c.tryCloseTransport()
	}
}

// connWriteState serializes frame construction and submission. mu is held only
// while one message or control frame is encoded and handed to UIO, never
// across application code, so every sender may wait for it. close tracks
// progress that UIO's outbound callback updates without taking mu.
type connWriteState struct {
	mu    sync.Mutex
	close connCloseProgress
}

// These fields represent independent obligations rather than one phase: a
// Close frame can wait for outbound room while earlier bytes are still
// retiring. The cold closeAux (holding aux.mu and any deferred Close
// payload) is allocated lazily so normal connections keep their compact size class.
type connCloseProgress struct {
	aux   atomic.Pointer[closeAux]
	flags atomic.Uint32
}

// closeAux is one close's cold state: its transition mutex, any Close frame
// waiting for outbound room, and a monotonic counter bumped on every outbound
// progress report so sendDeferredClose retries only when new room arrived.
type closeAux struct {
	mu            sync.Mutex
	payload       []byte // a deferred Close frame; guarded by mu
	progressEpoch atomic.Uint64
}

func (state *connCloseProgress) noteProgress() {
	if aux := state.aux.Load(); aux != nil {
		aux.progressEpoch.Add(1)
	}
}

func (state *connCloseProgress) progressEpoch() uint64 {
	if aux := state.aux.Load(); aux != nil {
		return aux.progressEpoch.Load()
	}
	return 0
}

func (state *connCloseProgress) ensureAux() *closeAux {
	if aux := state.aux.Load(); aux != nil {
		return aux
	}
	aux := &closeAux{}
	if state.aux.CompareAndSwap(nil, aux) {
		return aux
	}
	return state.aux.Load()
}

const (
	transportCloseIdle uint32 = iota
	transportClosePending
	transportCloseClaimed
)

const (
	closeFrameSent uint32 = 1 << iota
	// closeFrameDeferred marks a Close frame that waits for outbound room,
	// from the refusal until the frame is accepted or the transport aborts.
	closeFrameDeferred
)

// inexactWireFlag marks a transport with an OutboundHolder below it. It sits
// above the transport phase bits (transportPhaseShift-Mask), which share this
// word.
const (
	inexactWireFlag uint32 = 1 << 4
	closeWatchArmed uint32 = 1 << 5
)

const (
	transportPhaseShift = 2
	transportPhaseMask  = uint32(3 << transportPhaseShift)
)

const (
	stateOpened        uint32 = 1 << iota // handshake completed
	stateClosing                          // close handshake started
	stateClosed                           // transport closed
	stateReadPaused                       // application read pause active
	stateBatching                         // read round batching active
	stateDeferredClose                      // Close frame waiting for outbound room
	stateFastSend                           // plain server connection eligible for fast send
	stateEnforceOutbound                    // conn enforces MaxOutboundBuffered locally (UpgradeConn)
	statePongPaused                         // inbound paused on sustained auto-Pong outbound backpressure
	stateControlActive                      // non-zero pingBurst or pongDrops tracked in connReadPauses
)

const stateAnyReadPaused = stateReadPaused | statePongPaused

// stateSendMask ignores read pause and control-tracking bits when checking
// fast-send eligibility: a paused reader or Ping responder may still send
// messages on the fast path.
const stateSendMask = ^(stateAnyReadPaused | stateControlActive)

// compressionState holds negotiated direction-specific RFC 7692 contexts.
type compressionState struct {
	encoder *compress.Encoder
	decoder *compress.Decoder
}

// heartbeatState distinguishes a Ping waiting to be accepted, queued for
// transport, and actually sent.
type heartbeatState struct {
	mu            sync.Mutex
	sendStalledAt int64
	pingQueuedAt  int64
	pingSentAt    int64
	pingNonce     uint64
	nextPingAt    int64
	armedAt       int64

	pingOutstanding atomic.Bool
	pingWireWait    int64 // remaining queued bytes ahead of an armed Ping; guarded by mu
	pingWaitEmpty   bool  // Ping waits for OutboundBuffered == 0; guarded by mu
	parsed          atomic.Int64
	deferredAt      int64
	deferredWaiting int
}

// closeTimerState protects lazy creation, replacement, and cancellation of the
// graceful-close deadline from callback and timer goroutines.
type closeTimerState struct {
	mu       sync.Mutex
	deadline deadlineNode
	shard    uint8
	hasShard bool // the shard is picked once and then never changes
}

// connMetadata groups infrequently used negotiated and close information so a
// normal connection does not pay for separate synchronization fields.
type connMetadata struct {
	// The application read pause, allocated when PauseRead is first used.
	readPauses  atomic.Pointer[connReadPauses]
	mu          sync.Mutex
	protocol    string
	closeErr    error
	closeCode   uint16
	closeReason string
	closeTimer  *closeTimerState // the graceful-close deadline's registration
	// User send reports made inside a batch handoff are delivered once the
	// handoff ends, so observers can see its final queue state.
	batchHandoff     atomic.Int64
	outboundDeferred atomic.Int64
	// Deferred reports may be delivered by the submitting goroutine rather
	// than the transport callback. Preserve serialization with other reports.
	outboundMu sync.Mutex
}

// handshakeState contains every resource whose lifetime ends at handshake
// completion. notifyOpen releases the entire object after OnOpen returns, which
// also bounds the lifetime of an adopted net/http request and of a native
// upgrade request a handler may ask for during OnOpen.
type handshakeState struct {
	mu          sync.Mutex
	deadline    deadlineNode
	data        []byte
	upgrade     *httpUpgrade
	request     *handshake.Request // native upgrade request, exposed through Request()
	clientKey   string
	contextStop func() bool
	cleanup     func()
	epoch       uint64
	shard       uint8 // deadline shard the handshake timeout lives in
	shardSet    bool  // the shard is picked once and then never changes
	expired     bool
	pooled      bool // a native server handshake, recycled once OnOpen returns
	counted     bool // counted in config.stats.handshaking
}

// serverHandshake is a native server connection's handshake state together
// with the upgrade request it parses, allocated as one object and recycled
// once OnOpen returns, so accepting a connection costs neither of them.
type serverHandshake struct {
	state   handshakeState
	request handshake.Request
}

var serverHandshakes plocal.Cache[*serverHandshake]

func init() {
	serverHandshakes.Init(func() *serverHandshake {
		return &serverHandshake{state: handshakeState{pooled: true}}
	})
}

// maxPooledHandshakeData bounds the gathered header bytes a recycled
// handshake keeps the buffer of: a split upgrade request is rare, and a large
// one is not worth holding on to.
const maxPooledHandshakeData = 4 << 10

func newServerHandshake() *handshakeState {
	return &serverHandshakes.Get().state
}

// requestSlot returns the request a parsed upgrade is kept in: the pooled
// handshake's own, or a new one.
func (state *handshakeState) requestSlot() *handshake.Request {
	if state.pooled {
		return &(*serverHandshake)(unsafe.Pointer(state)).request
	}
	return new(handshake.Request)
}

// recycle retires a handshake its connection no longer publishes. A goroutine
// that loaded it before then — a handshake deadline, or a Conn.Request racing
// OnOpen's return — takes mu and finds its connection's handshake gone, and
// reads nothing else; mu itself is never reset. Acquiring mu even for
// non-pooled UpgradeConn states forms a barrier so borrowed head bytes stay
// alive until any concurrent BuildHTTP finishes.
func (state *handshakeState) recycle() {
	state.mu.Lock()
	if !state.pooled {
		state.upgrade = nil
		state.request = nil
		state.mu.Unlock()
		return
	}
	h := (*serverHandshake)(unsafe.Pointer(state))
	data := state.data[:0]
	if cap(data) > maxPooledHandshakeData {
		data = nil
	}
	state.data = data
	state.upgrade = nil
	state.request = nil
	state.clientKey = ""
	state.contextStop = nil
	state.cleanup = nil
	state.epoch++
	state.shard, state.shardSet, state.expired, state.counted = 0, false, false, false
	h.request = handshake.Request{}
	state.mu.Unlock()
	serverHandshakes.Put(h)
}

// LocalAddr returns the local transport address.
func (c *Conn) LocalAddr() net.Addr { return c.raw.LocalAddr() }

// RemoteAddr returns the peer transport address.
func (c *Conn) RemoteAddr() net.Addr { return c.raw.RemoteAddr() }

// IsClosed reports whether the connection has closed.
func (c *Conn) IsClosed() bool { return c.isClosed() }

// SetDeadline forwards the transport read and write deadline. A zero value
// clears it.
func (c *Conn) SetDeadline(deadline time.Time) error {
	if c == nil || c.raw == nil {
		return ErrNotReady
	}
	return c.raw.SetDeadline(deadline)
}

// SetReadDeadline forwards the transport read deadline. A zero value clears it.
func (c *Conn) SetReadDeadline(deadline time.Time) error {
	if c == nil || c.raw == nil {
		return ErrNotReady
	}
	return c.raw.SetReadDeadline(deadline)
}

// SetWriteDeadline forwards the transport write deadline. A zero value clears it.
func (c *Conn) SetWriteDeadline(deadline time.Time) error {
	if c == nil || c.raw == nil {
		return ErrNotReady
	}
	return c.raw.SetWriteDeadline(deadline)
}

// SetNoDelay controls whether the underlying TCP connection uses Nagle's
// algorithm.
func (c *Conn) SetNoDelay(noDelay bool) error {
	if c == nil || c.raw == nil {
		return ErrNotReady
	}
	if sc, ok := uio.SocketOf(c.raw); ok {
		return sc.SetNoDelay(noDelay)
	}
	return uio.ErrUnsupported
}

// Request returns the HTTP upgrade request during OnOpen for server
// connections, whether accepted by Server.Serve, adopted through
// Server.ServeHTTP, or upgraded via Server.UpgradeConn / Server.UpgradeUHTTP.
// It returns nil afterward — handlers that need it beyond OnOpen must keep it
// — and for client connections. The request is read-only.
func (c *Conn) Request() *http.Request {
	if c == nil {
		return nil
	}
	return c.handshakeHTTPRequest(c.handshake.Load())
}

func populateHTTPRequest(raw uio.Lower, request *http.Request) {
	if raw == nil || request == nil {
		return
	}
	if request.RemoteAddr == "" {
		if addr := raw.RemoteAddr(); addr != nil {
			request.RemoteAddr = addr.String()
		}
	}
	if request.TLS == nil {
		if layer, ok := uio.FindLayer[interface{ State() tls.ConnectionState }](raw); ok {
			state := layer.State()
			request.TLS = &state
		}
	}
}

func (c *Conn) handshakeHTTPRequest(state *handshakeState) *http.Request {
	if state == nil {
		return nil
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if c.handshake.Load() != state {
		return nil // OnOpen returned meanwhile; the state may be another's now
	}
	if state.upgrade != nil {
		if state.upgrade.request.HTTP == nil {
			if state.upgrade.uhttpReq != nil {
				request := buildHTTPRequestFromUHTTP(state.upgrade.uhttpReq)
				populateHTTPRequest(c.raw, request)
				state.upgrade.request.HTTP = request
			} else if request, err := state.upgrade.request.BuildHTTP(); err == nil {
				// UpgradeConn parses the raw head without net/http when Authorize is
				// unset; build it lazily only if OnOpen asks for Request(), and
				// notifyOpen still releases state immediately when OnOpen returns.
				populateHTTPRequest(c.raw, request)
				state.upgrade.request.HTTP = request
			}
		}
		return state.upgrade.request.HTTP
	}
	if state.request == nil {
		return nil
	}
	if state.request.HTTP == nil {
		// The native path parsed the request without net/http; build it from
		// the retained header block only when a handler asks for it.
		if request, err := state.request.BuildHTTP(); err == nil {
			populateHTTPRequest(c.raw, request)
			state.request.HTTP = request
		}
	}
	return state.request.HTTP
}

func (c *Conn) isClient() bool { return c.config != nil && c.config.client }

func (c *Conn) frameParserConfig() *frame.ParserConfig {
	if c.config == nil {
		return nil
	}
	return &c.config.parser
}

func (c *Conn) utf8ValidationEnabled() bool {
	if c.config == nil {
		return true
	}
	return c.config.assembler.ValidateUTF8
}

// Userdata returns the user data associated with the connection. It is not
// safe for concurrent use from multiple goroutines.
func (c *Conn) Userdata() any { return c.userData }

// SetUserdata replaces the user data associated with the connection. It is not
// safe for concurrent use from multiple goroutines.
func (c *Conn) SetUserdata(value any) {
	c.userData = value
}

// TLSState reports the TLS connection state of a connection that runs over
// TLS — a wss one, or one whose stack has a TLS layer below the WebSocket
// protocol: what the handshake settled on, the server name the client asked
// for, the client's certificates.
func (c *Conn) TLSState() (tls.ConnectionState, bool) {
	if c.raw == nil {
		return tls.ConnectionState{}, false
	}
	layer, ok := uio.FindLayer[interface{ State() tls.ConnectionState }](c.raw)
	if !ok {
		return tls.ConnectionState{}, false
	}
	return layer.State(), true
}

// Subprotocol returns the negotiated WebSocket subprotocol, or an empty string.
func (c *Conn) Subprotocol() string {
	metadata := c.metadata.Load()
	if metadata == nil {
		return ""
	}
	metadata.mu.Lock()
	defer metadata.mu.Unlock()
	return metadata.protocol
}

func (c *Conn) maxFramePayload() uint64 {
	if c.config == nil || c.config.parser.MaxFramePayload == 0 {
		return DefaultMaxFramePayload
	}
	return c.config.parser.MaxFramePayload
}

func (c *Conn) maxMessageSizeInt() int {
	maxMessage := c.maxMessageSize()
	if maxMessage > uint64(^uint(0)>>1) {
		return int(^uint(0) >> 1)
	}
	return int(maxMessage)
}

func (c *Conn) maxMessageSize() uint64 {
	if c.config == nil || c.config.assembler.MaxMessage == 0 {
		return DefaultMaxMessageSize
	}
	return c.config.assembler.MaxMessage
}

func (c *Conn) maxOutbound() int {
	limit := 0
	if c.config != nil {
		limit = c.config.maxOutbound
	}
	if c.state.Load()&stateEnforceOutbound != 0 && c.raw != nil {
		if rawLimit := writecontrol.ControlOf(c.raw).OutboundLimit(); rawLimit > 0 && (limit <= 0 || rawLimit < limit) {
			limit = rawLimit
		}
	}
	return limit
}

func (c *Conn) writeBufferedThreshold() int {
	if c.config == nil || c.config.writeBufferedThreshold == 0 {
		return defaultWriteBufferedThreshold
	}
	return c.config.writeBufferedThreshold
}

func (c *Conn) closeInfo() CloseEvent {
	metadata := c.metadata.Load()
	if metadata == nil {
		return CloseEvent{}
	}
	metadata.mu.Lock()
	defer metadata.mu.Unlock()
	return CloseEvent{Code: metadata.closeCode, Reason: metadata.closeReason, Err: metadata.closeErr}
}

func (c *Conn) ensureMetadata() *connMetadata {
	for {
		if metadata := c.metadata.Load(); metadata != nil {
			return metadata
		}
		metadata := &connMetadata{}
		if c.metadata.CompareAndSwap(nil, metadata) {
			return metadata
		}
	}
}

func (c *Conn) setSubprotocol(protocol string) {
	if protocol == "" {
		return
	}
	metadata := c.ensureMetadata()
	metadata.mu.Lock()
	metadata.protocol = protocol
	metadata.mu.Unlock()
}

func (c *Conn) setCloseReason(code uint16, reason string) {
	metadata := c.ensureMetadata()
	metadata.mu.Lock()
	metadata.closeCode = code
	metadata.closeReason = reason
	metadata.mu.Unlock()
}

func (c *Conn) setCloseError(err error) {
	metadata := c.ensureMetadata()
	metadata.mu.Lock()
	if metadata.closeErr == nil {
		metadata.closeErr = err
	}
	metadata.mu.Unlock()
}
