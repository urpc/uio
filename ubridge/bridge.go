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

// Package ubridge relays bidirectional stream connections with end-to-end
// backpressure, half-close propagation, and abort forwarding.
package ubridge

import (
	"context"
	"errors"
	"hash/maphash"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/internal/readcontrol"
	"github.com/urpc/uio/internal/relay"
	"github.com/urpc/uio/internal/writecontrol"
)

const pairShards = 64

var pairHashSeed = maphash.MakeSeed()

// testHookPairBeforeWatch runs inside Pair after the pair is published in
// b.shards and before writecontrol.Watch is installed; nil outside tests.
var testHookPairBeforeWatch atomic.Pointer[func()]

// testHookOnReadBeforeHold runs inside OnRead after own.waiting is set and
// before drains/hold checks; nil outside tests.
var testHookOnReadBeforeHold atomic.Pointer[func(uio.Conn)]

// pairShard holds a slice of the bridge's live leg table on its own cache line,
// avoiding a single global mutex across every leg's OnRead and OnClose.
type pairShard struct {
	mu    sync.RWMutex
	pairs map[uio.Conn]*bridgePair
	_     [32]byte // pad to 64-byte cache line
}

func pairShardIndex(c uio.Conn) int {
	return int(maphash.Comparable(pairHashSeed, c) & (pairShards - 1))
}

// defaultBridgeInbound is a leg's default receive bound and its destination
// queue's high watermark.
const defaultBridgeInbound = 256 << 10

// bridgePeerMark tags an upstream leg the bridge's dial helper made: until
// the client's OnOpen pairs it, its bytes wait for the pair.
type bridgePeerMark struct{}

// bridgeLeg is one connection of a relay, as a source: what it waits for
// when its destination is behind.
type bridgeLeg struct {
	conn uio.Conn
	// pause is the bridge's own pause of this leg, nil for a connection that
	// has none (a custom Conn); see Bridge.hold.
	pause *readcontrol.Pause
	// waiting marks input this leg left unforwarded because its destination
	// was behind; the destination's drain claims it and lets the leg go on.
	waiting atomic.Bool
	// drains counts the destination's drains to its low watermark, so a leg
	// that starts waiting can tell whether one came after it last forwarded.
	drains atomic.Uint64
}

// bridgePair is one relay: two legs, each the other's destination.
type bridgePair struct {
	a, b   bridgeLeg
	closed atomic.Bool
}

// legs returns c's leg and the other one.
func (p *bridgePair) legs(c uio.Conn) (own, other *bridgeLeg) {
	if c == p.a.conn {
		return &p.a, &p.b
	}
	return &p.b, &p.a
}

// Bridge relays every connection of one Events to a peer it dials, both ways:
// bytes flow with end-to-end backpressure, a half-close is passed on, and an
// abort stays an abort.
//
// Every connection the bridge's Events accept is a client leg; the bridge
// dials its upstream and pairs them. A connection the application dials
// through the same Events is a client leg too — that is the outbound shape, a
// tunnel client dialing a relay and bridging the connection to a local
// service.
//
// Usage:
//
//	br := &ubridge.Bridge{Upstream: "127.0.0.1:9527"}
//	events := br.Events()
//	events.Serve(":9528")
//
// The bridge owns the Userdata of the upstream legs its dial helper makes; a
// client leg's user data is left alone. A Dial override may pick another
// address per client, add layers to the upstream (uio.WithLayers in its dial
// call), or return a connection it did not dial — a umux stream, say.
//
// Backpressure: a leg whose destination queue reaches InboundLimit leaves its
// input unconsumed, and its receive bound stops its socket reads; the
// destination draining to half the limit lets it forward again. A leg that
// fills its own bound while it waits is also paused, with a pause of the
// bridge's own, so even an Events without MaxInboundBuffered stays bounded.
// The application's PauseRead switch is independent of it.
type Bridge struct {
	// Upstream is the address every client leg is relayed to, dialed
	// through the bridge's own Events.
	Upstream string
	// Dial replaces the Upstream dial: it receives the client leg and a dial
	// function already bound to the bridge's Events, and returns the upstream
	// leg, which the bridge pairs with the client once Dial returns. It may
	// use the dial function once; a connection it dialed but did not return
	// is closed. An error resets the client leg.
	Dial func(ctx context.Context, client uio.Conn, dial DialFunc) (uio.Conn, error)
	// OnPair is told each finished pairing.
	OnPair func(client, upstream uio.Conn)
	// Observer, when set, hears the byte counts the bridge's legs report.
	Observer uio.TrafficObserver
	// Hooks, when set, runs around the bridge's Events' Serve.
	Hooks uio.ServeHooks
	// InboundLimit bounds the bytes a leg leaves unconsumed and is the high
	// watermark of its destination's queue (default 256 KiB). It also
	// becomes the Events' MaxInboundBuffered.
	InboundLimit int
	// DialTimeout bounds the upstream dial in OnOpen when positive. Zero leaves
	// the dial without a deadline of its own.
	DialTimeout time.Duration
	// GracefulDialError closes the client leg gracefully when Dial fails,
	// draining whatever the Dial hook queued (a protocol error reply) before
	// the end, instead of resetting it. The default false resets the client,
	// as a plain tunnel does. A proxy that answers a refusal before closing
	// sets it true so the reply reaches the peer.
	GracefulDialError bool

	mu           sync.Mutex
	events       *uio.Events
	dialBase     context.Context
	cancelDials  context.CancelFunc
	shards       [pairShards]pairShard
	totalPaired  atomic.Uint64
	dialFailures atomic.Uint64
}

// Stats is a point-in-time, zero-allocation runtime snapshot of a [Bridge].
type Stats struct {
	// Transport is the underlying uio.Events snapshot when the bridge owns or
	// started with an Events.
	Transport uio.Stats
	// ActivePairs is the number of live relayed connection pairs.
	ActivePairs int
	// ActiveLegs is the number of individual legs currently registered in the
	// bridge (2 per full-duplex pair, 1 while half-closed/orphaned).
	ActiveLegs int
	// PausedLegs is the number of active legs currently read-paused by bridge
	// backpressure because their destination leg reached InboundLimit.
	PausedLegs int
	// TotalPaired counts completed pairings since the Bridge was created.
	TotalPaired uint64
	// DialFailures counts upstream dials in OnOpen that failed.
	DialFailures uint64
}

// Stats returns a point-in-time, zero-allocation snapshot of b.
func (b *Bridge) Stats() Stats {
	if b == nil {
		return Stats{}
	}
	b.mu.Lock()
	ev := b.events
	b.mu.Unlock()
	legs := 0
	activePairs := 0
	pausedLegs := 0
	for i := range b.shards {
		sh := &b.shards[i]
		sh.mu.RLock()
		legs += len(sh.pairs)
		for conn, p := range sh.pairs {
			if p.a.conn == conn {
				if !p.closed.Load() {
					activePairs++
				}
				if p.a.pause.Paused() {
					pausedLegs++
				}
			} else if p.b.pause.Paused() {
				pausedLegs++
			}
		}
		sh.mu.RUnlock()
	}
	var tr uio.Stats
	if ev != nil {
		tr = ev.Stats()
	}
	return Stats{
		Transport:    tr,
		ActivePairs:  activePairs,
		ActiveLegs:   legs,
		PausedLegs:   pausedLegs,
		TotalPaired:  b.totalPaired.Load(),
		DialFailures: b.dialFailures.Load(),
	}
}

// DialFunc dials through the bridge's Events; the bridge adds its own mark
// to opts.
type DialFunc func(ctx context.Context, addr string, opts ...uio.DialOption) (uio.Conn, error)

var (
	// ErrPeerGone closes a leg whose partner was already closed when the
	// bridge tried to pair them.
	ErrPeerGone = errors.New("ubridge: paired connection already closed")
	// ErrAlreadyPaired refuses a pairing with a connection already relayed.
	ErrAlreadyPaired = errors.New("ubridge: connection already belongs to another bridge pair")
)

func resolveControlConn(c uio.Conn) uio.Conn {
	for c != nil {
		if readcontrol.ControlOf(c) != nil || writecontrol.ControlOf(c) != nil {
			return c
		}
		next, ok := uio.Unwrap(c).(uio.Conn)
		if !ok || next == nil {
			return c
		}
		c = next
	}
	return nil
}

func (b *Bridge) lockTwoShards(i, j int) (unlock func()) {
	if i == j {
		b.shards[i].mu.Lock()
		return b.shards[i].mu.Unlock
	}
	if i > j {
		i, j = j, i
	}
	b.shards[i].mu.Lock()
	b.shards[j].mu.Lock()
	return func() {
		b.shards[j].mu.Unlock()
		b.shards[i].mu.Unlock()
	}
}

// Pair links two connections the bridge already receives the callbacks of:
// both must be handled by this bridge's Events or by a umux session whose
// Handler is this bridge. A Dial override's returned connection is paired
// this way by the bridge itself. Repeating a pairing is harmless; a
// connection already paired with another is refused with ErrAlreadyPaired.
// On failure the caller remains responsible for closing its connections.
func (b *Bridge) Pair(a, c uio.Conn) error {
	a, c = resolveControlConn(a), resolveControlConn(c)
	if a == nil || c == nil || a == c {
		return uio.ErrUnsupported
	}
	p := &bridgePair{
		a: bridgeLeg{conn: a, pause: readcontrol.NewPause(a)},
		b: bridgeLeg{conn: c, pause: readcontrol.NewPause(c)},
	}
	ia, ic := pairShardIndex(a), pairShardIndex(c)
	unlock := b.lockTwoShards(ia, ic)
	sa, sc := &b.shards[ia], &b.shards[ic]
	if old := sa.pairs[a]; old != nil || sc.pairs[c] != nil {
		same := old != nil && old == sc.pairs[c] && !old.closed.Load()
		unlock()
		if same {
			return nil
		}
		return ErrAlreadyPaired
	}
	if bridgeConnGone(a) || bridgeConnGone(c) {
		unlock()
		return ErrPeerGone
	}
	if sa.pairs == nil {
		sa.pairs = make(map[uio.Conn]*bridgePair)
	}
	if sc.pairs == nil {
		sc.pairs = make(map[uio.Conn]*bridgePair)
	}
	sa.pairs[a], sc.pairs[c] = p, p
	unlock()
	// A close that completed before the pair was published could not find
	// it, and its OnClose does not repeat: look again now that it is. If
	// OnClose already claimed p.closed after publication, let OnClose finish.
	if (bridgeConnGone(a) || bridgeConnGone(c)) && p.closed.CompareAndSwap(false, true) {
		unlock := b.lockTwoShards(ia, ic)
		delete(sa.pairs, a)
		delete(sc.pairs, c)
		unlock()
		p.a.drains.Add(1)
		p.b.drains.Add(1)
		p.a.waiting.Store(false)
		p.b.waiting.Store(false)
		if p.a.pause.Paused() {
			_ = p.a.pause.Resume()
		}
		if p.b.pause.Paused() {
			_ = p.b.pause.Resume()
		}
		return ErrPeerGone
	}
	b.totalPaired.Add(1)
	if hook := testHookPairBeforeWatch.Load(); hook != nil {
		(*hook)()
	}
	// Watch callbacks capture the partner leg directly: zero map lookup and
	// zero mutex on the write-progress hot path.
	writecontrol.Watch(a, func(int) { b.resumeLeg(a, &p.b) })
	writecontrol.Watch(c, func(int) { b.resumeLeg(c, &p.a) })
	// A leg's OnRead may have seen the pair right after publication above,
	// paused on its partner's full queue, and missed a drain that completed
	// before Watch was installed. Re-check both destinations now that Watch
	// is live.
	if !p.closed.Load() {
		b.resumeLeg(a, &p.b)
		b.resumeLeg(c, &p.a)
	}
	if b.OnPair != nil {
		b.OnPair(a, c)
	}
	relay.EnableSplicePair(a, c)
	// Bytes either leg received before the pairing wait for a turn.
	_ = a.Wake()
	_ = c.Wake()
	return nil
}

func (b *Bridge) pairOf(c uio.Conn) *bridgePair {
	c = resolveControlConn(c)
	sh := &b.shards[pairShardIndex(c)]
	sh.mu.RLock()
	p := sh.pairs[c]
	sh.mu.RUnlock()
	return p
}

func (b *Bridge) inboundLimit() int {
	if b.InboundLimit > 0 {
		return b.InboundLimit
	}
	return defaultBridgeInbound
}

// Events returns the Events the bridge needs: the bridge is its Handler,
// Observer (when b.Observer is set) and Hooks, half-open connections are on,
// and its inbound bound is InboundLimit. Configure Pollers, ReusePort and the
// rest on the returned value before Serve.
func (b *Bridge) Events() *uio.Events {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.events == nil {
		ev := &uio.Events{
			Handler:            b,
			Hooks:              b,
			AllowHalfOpen:      true,
			ReadBufferSize:     64 << 10,
			MaxInboundBuffered: b.inboundLimit(),
		}
		if b.Observer != nil {
			ev.Observer = b
		}
		b.events = ev
	}
	return b.events
}

// bridgeAbort resets a leg the relay cannot carry on.
func bridgeAbort(c uio.Conn, err error) {
	if c != nil {
		if sc, ok := uio.SocketOf(c); ok {
			_ = sc.SetLinger(0)
		}
		_ = c.Abort(err)
	}
}

// OnOpen dials the upstream of a new client leg and pairs the two once the
// dial returned. An upstream the dial helper made waits for that pairing.
// It runs on the connection's turn, so a synchronous Dial delays that turn
// until the upstream is up.
func (b *Bridge) OnOpen(c uio.Conn) {
	if _, upstream := c.Userdata().(bridgePeerMark); upstream {
		return
	}
	if b.pairOf(c) != nil {
		// Paired before its OnOpen ran — a stream a Dial override returned,
		// or a Pair call: bytes it held flow now.
		_ = c.Wake()
		return
	}
	var helper uio.Conn
	dial := func(ctx context.Context, addr string, opts ...uio.DialOption) (uio.Conn, error) {
		opts = append(opts[:len(opts):len(opts)], uio.WithUserdata(bridgePeerMark{}))
		up, err := b.Events().DialContext(ctx, addr, opts...)
		if helper != nil && helper != up && b.pairOf(helper) == nil {
			bridgeAbort(helper, ErrPeerGone)
		}
		helper = up
		return up, err
	}
	ctx := b.dialContext()
	var cancel context.CancelFunc
	if b.DialTimeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, b.DialTimeout)
		defer cancel()
	}
	var up uio.Conn
	var err error
	switch {
	case b.Dial != nil:
		up, err = b.Dial(ctx, c, dial)
		if err != nil {
			b.dialFailures.Add(1)
		}
	case b.Upstream != "":
		up, err = dial(ctx, b.Upstream)
		if err != nil {
			b.dialFailures.Add(1)
		}
	default:
		err = errors.New("ubridge: bridge has no upstream")
		b.dialFailures.Add(1)
	}
	if err == nil {
		err = b.Pair(c, up)
	}
	if err != nil {
		if b.pairOf(c) == nil {
			if b.GracefulDialError {
				_ = c.Close() // drain the Dial hook's reply, then end
			} else {
				bridgeAbort(c, err)
			}
		} // else the override paired it elsewhere: that pair owns it now.
		if up != c && (!errors.Is(err, ErrAlreadyPaired) || b.pairOf(up) == nil) {
			bridgeAbort(up, err)
		}
		if helper != c && helper != up && b.pairOf(helper) == nil {
			bridgeAbort(helper, err)
		}
		return
	}
	if helper != nil && helper != up {
		bridgeAbort(helper, ErrPeerGone) // dialed, then not returned
	}
}

// OnRead forwards a leg's input to its destination while that destination's
// queue is below InboundLimit, and passes the end of the stream on.
// Otherwise the input stays unconsumed until the destination drains to half
// the limit; see resumeSource.
func (b *Bridge) OnRead(c uio.Conn) error {
	p := b.pairOf(c)
	if p == nil {
		return nil // not paired yet: the pairing wakes it
	}
	if p.closed.Load() {
		// The partner is gone: nothing can consume these bytes, and holding
		// them would keep the leg half-open forever.
		if _, err := c.Discard(-1); err != nil {
			return err
		}
		if c.State()&uio.StateReadEnded != 0 {
			_ = c.Close()
		}
		return nil
	}
	own, other := p.legs(c)
	peer := other.conn
	high := b.inboundLimit()
	drains := own.drains.Load()
	if peer.OutboundBuffered() < high {
		n, handled, err := relay.TrySplice(peer, c, high-peer.OutboundBuffered())
		if !handled {
			n, err = c.WriteTo(peer)
		}
		if n == 0 && errors.Is(err, uio.ErrOutboundOverflow) && peer.OutboundBuffered() == 0 {
			// A chunk larger than the empty destination's whole budget:
			// forward a prefix it takes, the rest on its drains.
			_, err = c.WriteTo(bridgePrefixWriter{peer})
		}
		if err != nil && !errors.Is(err, uio.ErrOutboundOverflow) {
			if peerGone(peer, err) {
				return nil // the pair is being torn down; its close releases this leg
			}
			return err
		}
	}
	if c.InboundBuffered() == 0 {
		// StateReadEnded means the peer ended and everything it sent was
		// read: the end follows the bytes.
		if c.State()&uio.StateReadEnded != 0 {
			if err := peer.CloseWrite(); err != nil && !errors.Is(err, uio.ErrUnsupported) && !peerGone(peer, err) {
				return err
			}
		}
		return nil
	}
	// The destination is behind. A drain claims the waiting mark and runs
	// this callback again; one that came before the mark was set did not see
	// it, so this leg goes on by itself.
	if hook := testHookOnReadBeforeHold.Load(); hook != nil {
		(*hook)(c)
	}
	own.waiting.Store(true)
	if p.closed.Load() || own.drains.Load() != drains {
		if own.waiting.CompareAndSwap(true, false) || p.closed.Load() {
			own.waiting.Store(false)
			_ = c.Wake()
		}
		return nil
	}
	if c.InboundBuffered() >= high {
		b.hold(own)
	}
	return nil
}

// hold pauses a waiting leg whose unforwarded input reached the limit, so an
// Events without a receive bound stops reading it too. A drain or close that
// cleared the waiting mark before the pause was published could not release it,
// so the pause looks once more.
func (b *Bridge) hold(leg *bridgeLeg) {
	if leg.pause.Pause() != nil {
		return
	}
	if !leg.waiting.Load() {
		_ = leg.pause.Resume()
	}
}

// resumeLeg wakes source once destination's queue drains to half the limit or
// below. Called directly from writecontrol.Watch without looking up b.shards.
func (b *Bridge) resumeLeg(destination uio.Conn, source *bridgeLeg) {
	if destination.OutboundBuffered() > b.inboundLimit()/2 {
		return
	}
	source.drains.Add(1)
	if !source.waiting.Load() || !source.waiting.CompareAndSwap(true, false) {
		return
	}
	if source.pause.Paused() {
		_ = source.pause.Resume()
	} else {
		_ = source.conn.Wake()
	}
}

// resumeSource is the OnBytesWritten fallback for custom Conns without
// writecontrol support.
func (b *Bridge) resumeSource(destination uio.Conn) {
	if destination.OutboundBuffered() > b.inboundLimit()/2 {
		return
	}
	p := b.pairOf(destination)
	if p == nil {
		return
	}
	_, source := p.legs(destination)
	b.resumeLeg(destination, source)
}

// bridgePrefixWriter halves a write an empty destination refuses whole until
// a prefix fits. Keeping the overflow error makes WriteTo retain exactly the
// unsent suffix, which the destination's drains forward.
type bridgePrefixWriter struct{ destination uio.Conn }

func (w bridgePrefixWriter) Write(p []byte) (int, error) {
	want := len(p)
	for {
		n, err := w.destination.Write(p)
		if n != 0 || !errors.Is(err, uio.ErrOutboundOverflow) || len(p) <= 1 || w.destination.OutboundBuffered() != 0 {
			if err == nil && len(p) < want {
				err = uio.ErrOutboundOverflow
			}
			return n, err
		}
		p = p[:len(p)/2]
	}
}

// OnTimer is a no-op: the bridge keeps no timers of its own.
func (b *Bridge) OnTimer(uio.Conn) error { return nil }

// OnClose passes an abort on as an abort and a clean end as the end of the
// partner's writing half; the partner then discards what still arrives for
// the gone leg and closes once it ended too.
func (b *Bridge) OnClose(c uio.Conn, err error) {
	c = resolveControlConn(c)
	sh := &b.shards[pairShardIndex(c)]
	sh.mu.Lock()
	p := sh.pairs[c]
	delete(sh.pairs, c)
	sh.mu.Unlock()
	if p == nil || p.closed.Swap(true) {
		return
	}
	_, other := p.legs(c)
	peer := other.conn
	if isCleanBridgeClose(err) {
		if cwErr := peer.CloseWrite(); errors.Is(cwErr, uio.ErrUnsupported) {
			_ = peer.Close()
		}
		// Its next callback takes the orphan path; bump drains before clearing
		// waiting so an OnRead racing OnClose cannot hold() after partner exit.
		other.drains.Add(1)
		other.waiting.Store(false)
		if other.pause.Paused() {
			_ = other.pause.Resume()
		} else {
			_ = peer.Wake()
		}
		return
	}
	// Abort(err) resets: a graceful Close would leave the peer's direction
	// open, and bytes still arriving for a client that is gone would never be
	// consumed.
	bridgeAbort(peer, err)
}

func isCleanBridgeClose(err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, uio.ErrUnflushedData) {
		return false
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		parts := multi.Unwrap()
		if len(parts) == 0 {
			return false
		}
		for _, part := range parts {
			if !isCleanBridgeClose(part) {
				return false
			}
		}
		return true
	}
	return errors.Is(err, io.EOF)
}

// peerGone reports a peer the bridge can no longer deliver to: it closed or
// is closing. A forward that fails because of that says the pair is being
// torn down, not that the reading leg erred — failing the leg there would
// reset a half-close chain that is ending cleanly on both ends.
func peerGone(peer uio.Conn, err error) bool {
	return errors.Is(err, net.ErrClosed) || bridgeConnGone(peer)
}

// bridgeConnGone reports a closing or closed connection from any goroutine.
// The lifecycle check of a built-in connection reads no callback-scoped
// state, as State's end-of-stream bit does; a custom Conn has only State.
func bridgeConnGone(c uio.Conn) bool {
	if control := readcontrol.ControlOf(c); control != nil {
		return errors.Is(control.Check(), net.ErrClosed)
	}
	return c.State()&(uio.StateClosing|uio.StateClosed) != 0
}

// OnBytesRead forwards transport reads when an Observer is set.
func (b *Bridge) OnBytesRead(c uio.Conn, n int) {
	if b.Observer != nil {
		b.Observer.OnBytesRead(c, n)
	}
}

// OnBytesWritten lets a custom Conn without writecontrol wake its partner leg,
// then forwards to Observer. Built-in Conns already notify via writecontrol.Watch.
func (b *Bridge) OnBytesWritten(c uio.Conn, n int) {
	if writecontrol.ControlOf(c) == nil {
		b.resumeSource(c)
	}
	if b.Observer != nil {
		b.Observer.OnBytesWritten(c, n)
	}
}

func (b *Bridge) dialContext() context.Context {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.dialBase == nil {
		b.dialBase, b.cancelDials = context.WithCancel(context.Background())
	}
	return b.dialBase
}

// OnStart records the Events when the application wired one by hand, then
// runs the configured hooks.
func (b *Bridge) OnStart(ev *uio.Events) {
	b.mu.Lock()
	if b.events == nil {
		b.events = ev
	}
	if b.dialBase == nil || b.dialBase.Err() != nil {
		b.dialBase, b.cancelDials = context.WithCancel(context.Background())
	}
	hooks := b.Hooks
	b.mu.Unlock()
	if hooks != nil {
		hooks.OnStart(ev)
	}
}

// OnStop cancels any still-running dial contexts and runs the configured hooks.
func (b *Bridge) OnStop(ev *uio.Events) {
	b.mu.Lock()
	cancel := b.cancelDials
	b.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if b.Hooks != nil {
		b.Hooks.OnStop(ev)
	}
}

var (
	_ uio.Handler         = (*Bridge)(nil)
	_ uio.TrafficObserver = (*Bridge)(nil)
	_ uio.ServeHooks      = (*Bridge)(nil)
)
