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

package uio

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync/atomic"
	"time"

	"github.com/urpc/uio/internal/bytebuf"
	"github.com/urpc/uio/internal/readcontrol"
)

// Lower is the connection below a protocol [Layer]: [Conn] without
// whole-connection close verbs, because a layer closes the stack through
// [LayerContext.Close] or [LayerContext.Abort]. CloseWrite remains available
// to end one direction.
type Lower interface {
	ReadController
	io.Reader
	io.Writer
	io.ByteWriter
	io.StringWriter

	// LocalAddr is the connection's local socket address.
	LocalAddr() net.Addr

	// RemoteAddr is the connection's remote address.
	RemoteAddr() net.Addr

	// Userdata returns user-defined connection data. It may be read from any
	// callback, OnBytesWritten included, and from other goroutines.
	Userdata() any

	// SetUserdata replaces user-defined connection data, from any goroutine.
	SetUserdata(value any)

	// SetDeadline sets deadline for both read and write.
	// A zero time.Time clears both deadlines.
	SetDeadline(t time.Time) error

	// SetReadDeadline sets the deadline for future Read calls.
	// When the user doesn't update the deadline and the deadline exceeds,
	// the connection will be closed.
	// A zero time.Time clears the read deadline.
	SetReadDeadline(t time.Time) error

	// SetWriteDeadline sets the deadline for future data writing; a deadline
	// that passes closes the connection, as SetReadDeadline's does, whether
	// or not a write is in flight: a callback cannot be interrupted, so the
	// bound is the connection's on every backend.
	// A zero time.Time clears the write deadline.
	SetWriteDeadline(t time.Time) error

	// Peek returns the next len(b) bytes without advancing the inbound buffer.
	//
	// Peek, PeekChunk, Discard, InboundBuffered, Read, WriteTo and the slices
	// they return read the connection's inbound buffer: call them only from
	// inside the current invocation of this connection's OnOpen, OnRead,
	// OnTimer, OnBytesRead or OnClose callback — never from OnBytesWritten, never from
	// another goroutine, and never after the callback returned. The slices are
	// borrowed from the buffer, and any call that consumes inbound data —
	// Read, WriteTo, Discard — or the callback's return may invalidate them
	// as the consumed blocks go back to the pool: copy anything that must
	// outlive that.
	Peek(b []byte) []byte

	// PeekChunk returns the first contiguous inbound chunk without advancing it.
	// The returned slice is borrowed: Read, WriteTo, Discard or the callback's
	// return may invalidate it. See Peek for the calling scope.
	PeekChunk() []byte

	// Discard advances the inbound buffer with next n bytes, returning the number of bytes discarded.
	// See Peek for the calling scope.
	Discard(n int) (int, error)

	// InboundBuffered returns inbound buffer data length.
	// See Peek for the calling scope.
	InboundBuffered() int

	// ReserveInbound makes the next n inbound bytes, such as a
	// length-prefixed packet whose header has arrived, readable as one chunk:
	// the bytes buffered so far, up to n, move into one block with room for
	// n, and PeekChunk returns them. Bytes read later are borrowed again until
	// the next call moves them in too, so a codec calls it in each callback
	// while the unit is incomplete and once more when it is complete, and then
	// decodes PeekChunk in place instead of copying the unit out with Peek;
	// each call copies only what arrived since the last. It does nothing when
	// the first chunk already holds n bytes. The block is allocated by the
	// first call, so a caller should reserve only a length it has checked,
	// and may wait until part of the unit has arrived; with a
	// MaxInboundBuffered limit, an n above it returns ErrInboundOverflow. It
	// invalidates slices returned by Peek and PeekChunk, and is a no-op for
	// datagram connections. See Peek for the calling scope.
	ReserveInbound(n int) error

	// OutboundBuffered returns payload bytes accepted by this connection but not
	// yet written to the socket.
	OutboundBuffered() int

	// Writev "writev"-like batch write. On a stream connection the buffers
	// form one byte stream, written together. On a packet connection each
	// buffer is one datagram of its own, sent in one sendmmsg where the
	// system has it; the count reports the bytes of the datagrams the socket
	// took, and a datagram it refused is lost — a datagram transport leaves
	// the retransmission to its protocol above, or has none. Empty buffers
	// carry no datagram.
	// Notice: non-blocking interface, should not be used as you use std.
	Writev(vec [][]byte) (int, error)

	// WriteOwned submits buffer without copying and consumes its ownership on
	// every return path except ErrOutboundOverflow, which accepts nothing and
	// returns the buffer to the caller to resubmit or release. A direct write
	// that partially reached the socket and then could not queue its suffix
	// reports io.ErrShortWrite instead: that buffer is consumed and the stream
	// is being closed, so the partial frame is never resubmitted. For UDP, one
	// buffer is sent as one datagram.
	WriteOwned(buffer *Buffer) (int, error)

	// Flush schedules buffered data for writing without waiting for socket I/O.
	// Writes accepted before Flush remain ordered before later writes. When
	// another sender is sending the connection's output, Flush leaves the
	// bytes to it and returns.
	Flush() error

	// Wake schedules one OnRead callback after previously submitted tasks: a
	// callback that left input unconsumed — its destination was full, say —
	// gets the next one from it once it can go on. While read is paused
	// the turn runs no OnRead, only timers and layer work; Wake never clears
	// a pause.
	Wake() error

	// SetWakeDeadline schedules one OnTimer callback for the connection at
	// when, within one scheduler tick of it: the timed form of Wake. The
	// timer turn runs OnTimer and then OnRead, which may find bytes already
	// buffered. Due is computed against the clock, so a wake or a read that
	// arrives first runs the timer just the same, once. A connection whose
	// reads are held (see MaxInboundBuffered) runs the turn anyway —
	// consuming what it holds is what a held connection's wake is for — and
	// its socket reads resume once the callback consumes below the limit. A
	// zero time cancels the pending timer, and arming again replaces
	// whatever was armed. Safe from any goroutine.
	SetWakeDeadline(when time.Time) error

	// SetWakeInterval schedules OnTimer callbacks for the connection every
	// interval, the repeating form of SetWakeDeadline, until cancelled by a
	// zero or negative interval or replaced by either setter. The native
	// scheduler coarsens time into slots of a few milliseconds; an interval
	// below a slot still fires — at the retry granularity, about a
	// millisecond — and one above a slot fires within a slot of its period.
	// A connection needing several timers arms this one at the earliest
	// deadline and decides in the callback, by its own clocks, which of them
	// came due.
	SetWakeInterval(interval time.Duration) error

	// CloseWrite shuts the connection's writing half: the peer reads the end
	// of the stream once everything accepted before the call has been sent,
	// and writes after it return net.ErrClosed. The connection keeps reading
	// until the peer shuts its own writing half; with Events.AllowHalfOpen it
	// then closes, without it the end of the stream closes it as before. It
	// may be called from any goroutine, and calling it again does nothing. On
	// a layered connection the top layer's own CloseWrite runs once what was
	// written before it has gone below and the layer holds nothing — before
	// this returns when that already holds — and for TLS writing a
	// close_notify, so it may wait on I/O; otherwise the end is passed on a
	// turn. A stack whose layers do not implement CloseWriter returns
	// ErrUnsupported. Datagram connections, and stdio-backend connections
	// whose net.Conn cannot shut one half, return an unsupported error too.
	CloseWrite() error

	// State reports where the connection's streams stand: the peer's end
	// once everything it sent was read, this end's writing half, and a close.
	// It reads state the turns keep, so call it on the connection's turn.
	State() ConnState
}

// Conn is a connection managed by Events. On native Unix, socket I/O and
// callbacks run in the connection's turn, one serialized task outside the
// event loops, which only collect readiness. The stdio/Windows backend uses
// dedicated blocking I/O goroutines and serializes lifecycle callbacks per
// connection. Writes from other goroutines are safe and retain no
// caller-owned data after returning. Close and Abort return after the close
// request is accepted; OnClose is final. Native UDP writes send the datagram
// before returning, from any goroutine.
//
// OS-level socket options and raw descriptor access live on [SocketConn],
// obtained via [SocketOf].
type Conn interface {
	Lower

	// WriteTo drains inbound data; see Peek for the calling scope.
	// Notice: non-blocking interface, should not be used as you use std.
	io.WriterTo

	// Close requests a graceful close and returns: everything accepted before
	// the call leaves first, so the peer reads it whole. Writes are refused
	// from the call (net.ErrClosed) while reads go on, and the connection's
	// turn releases it once its queue is empty or LingerTimeout has passed
	// without progress; on native Unix leftover output reaches OnClose as
	// UnflushedError. On a layered connection each layer's OnClosing hook runs
	// first. Calling Abort at any time cuts the drain short at once. Datagram
	// connections have no stream queue to drain and release immediately.
	io.Closer

	// Abort requests an immediate close with cause and returns, cutting any
	// graceful Close drain short at once. If cause is nil, net.ErrClosed is
	// used. On native Unix the connection's turn releases it once any active
	// callback has returned and reports unsent accepted payload as
	// UnflushedError.
	Abort(cause error) error
}

// SocketConn exposes OS-level socket options and raw descriptor control for
// connections backed by a physical socket. Use [SocketOf] to reach it through
// protocol layers or connection wrappers; virtual streams such as multiplexed
// streams report false.
type SocketConn interface {
	// SetLinger sets the behavior of Close on a connection which still
	// has data waiting to be sent or to be acknowledged.
	//
	// If sec < 0 (the default), the operating system finishes sending the
	// data in the background.
	//
	// If sec == 0, the operating system discards any unsent or
	// unacknowledged data.
	//
	// If sec > 0, the data is sent in the background as with sec < 0. On
	// some operating systems after sec seconds have elapsed any remaining
	// unsent data may be discarded.
	SetLinger(secs int) error

	// SetNoDelay controls whether the operating system should delay
	// packet transmission in hopes of sending fewer packets (Nagle's
	// algorithm).
	// The default is true (no delay), meaning that data is sent as soon as possible after a Write.
	SetNoDelay(nodelay bool) error

	// SetKeepAlive sets whether the operating system should send
	// keep-alive messages on the connection.
	SetKeepAlive(keepalive bool) error

	// SetKeepAlivePeriod tells operating system to send keep-alive messages on the connection
	// and sets period between TCP keep-alive probes.
	SetKeepAlivePeriod(secs int) error

	// Control runs fn with the connection's descriptor, for the socket
	// options the dedicated setters do not carry — IP_TTL for a NAT probe,
	// IP_TOS, SO_MARK. It returns after fn, and net.ErrClosed once the
	// connection's close was requested. A datagram connection shares its
	// descriptor with its listener and peers, so what it sets lands on the
	// shared socket, which outlives one peer's close. The descriptor is valid
	// only during fn; native external calls may use a temporary duplicate.
	// fn must not wait for what its own connection has to make happen: a
	// callback, a Dial's registration, OnClose after a close — the descriptor
	// reference Control holds, and on stdio the loop it may run in, can be
	// part of what fn is waiting for.
	Control(fn func(fd uintptr)) error

	// SetReadBuffer sets the size of the operating system's
	// receive buffer associated with the connection.
	SetReadBuffer(size int) error

	// SetWriteBuffer sets the size of the operating system's
	// transmit buffer associated with the connection.
	SetWriteBuffer(size int) error
}

// Unwrapper is implemented by connection decorators and protocol-layer nodes
// so [SocketOf], [FindLayer], [LayerOf], and flow-control helpers can reach the
// underlying connection.
type Unwrapper interface {
	Unwrap() Conn
}

// Unwrap returns the inner connection wrapped by c if c implements
// Unwrap() Conn or Unwrap() Lower, or nil otherwise.
func Unwrap(c Lower) Lower {
	switch u := c.(type) {
	case interface{ Unwrap() Conn }:
		next := u.Unwrap()
		if next != nil && next != c {
			return next
		}
	case interface{ Unwrap() Lower }:
		next := u.Unwrap()
		if next != nil && next != c {
			return next
		}
	}
	return nil
}

// unwrapBase peels non-layer decorators to reach a built-in layer node or base
// transport connection.
func unwrapBase(c Lower) Lower {
	for c != nil {
		if _, isLayer := c.(*layerNode); isLayer {
			return c
		}
		if _, isSocketLower := c.(socketLower); isSocketLower {
			return c
		}
		next := Unwrap(c)
		if next == nil {
			return c
		}
		c = next
	}
	return nil
}

// SocketOf returns the underlying [SocketConn] of c, unwrapping protocol layers
// and [Unwrapper] decorators. It returns (nil, false) for virtual connections
// that have no dedicated OS socket, such as multiplexed streams.
func SocketOf(c Lower) (SocketConn, bool) {
	for c != nil {
		if sc, ok := c.(SocketConn); ok {
			return sc, true
		}
		c = Unwrap(c)
	}
	return nil, false
}

// ErrUnsupported reports a method this connection cannot carry: CloseWrite on
// a datagram connection, on a stdio connection whose net.Conn cannot shut one
// half, or on a layered one whose layers do not implement CloseWriter; a
// deadline or an option the backend has no way to honor.
var ErrUnsupported = readcontrol.ErrUnsupported

var (
	// ErrOutboundOverflow reports a write refused because it would push
	// accepted but unsent bytes past Events.MaxOutboundBuffered.
	ErrOutboundOverflow = errors.New("uio: outbound buffer limit exceeded")
	// ErrInboundOverflow reports an inbound buffer that exceeded its configured
	// limit without a read-pause fallback.
	ErrInboundOverflow = errors.New("uio: inbound buffer limit exceeded")
	// ErrUnflushedData reports that a connection closed with accepted outbound
	// bytes still unsent; unwrap via UnflushedError for the remaining byte count.
	ErrUnflushedData = errors.New("uio: connection closed with unflushed data")
	// ErrDialOnEventLoop reports Dial or layered Adopt called from a stdio
	// event loop goroutine, or layered DialPeer called from its own listener's
	// turn or read-loop goroutine.
	ErrDialOnEventLoop = errors.New("uio: Dial cannot run on an event loop")
	// ErrFirstTurnRefused reports an Executor that declined to run a dialed
	// or adopted connection's first turn, so the connection closed without
	// ever calling back.
	ErrFirstTurnRefused = errors.New("uio: the executor refused the connection's first turn")
	// ErrPeerExists reports DialPeer finding the peer already connected.
	ErrPeerExists = errors.New("uio: peer already connected")
)

// UnflushedError reports payload accepted by the framework but not sent before
// the connection was closed.
type UnflushedError struct {
	Remaining int64
}

func (err UnflushedError) Error() string {
	return fmt.Sprintf("%v: %d bytes", ErrUnflushedData, err.Remaining)
}

func (err UnflushedError) Unwrap() error { return ErrUnflushedData }

// ConnState reports where a connection's streams stand, as [Lower.State]
// reports it. The bits are independent: a read-ended connection
// still writes, and a write-ended one still reads.
type ConnState uint32

const (
	// StateReadEnded reports that the peer ended its writing half and every
	// byte it sent was consumed — what Read(nil) reporting io.EOF says.
	StateReadEnded ConnState = 1 << iota
	// StateWriteEnded reports that this end's writing half was ended by
	// CloseWrite.
	StateWriteEnded
	// StateClosing reports a close begun — by either side — after which
	// writes are refused. A graceful close still reads until it releases.
	StateClosing
	// StateClosed reports the connection released: OnClose ran or is due.
	StateClosed
)

// LingerTimeout bounds how long a graceful close (Conn.Close) waits for
// its output without progress before it closes with what remains.
const LingerTimeout = 5 * time.Second

// lingerTimeout is LingerTimeout, which tests shorten.
var lingerTimeout = LingerTimeout

// commonConn contains transport-independent identity and inbound storage.
// inboundTail is a borrowed current-read slice; inbound owns only bytes that a
// callback left unread before that slice had to be reused. The fields that
// rarely change come first: a native connection puts them on the cache line a
// poller reads for every event (see fdConn), away from the inbound state its
// turns write. The remote address is read only on request.
type commonConn struct {
	loop     *eventLoop          // event loop
	entry    *entry              // this connection's endpoint: its Events, callbacks and policy
	userdata atomic.Pointer[any] // user-defined data; see Conn.SetUserdata
	// addr carries the address objects LocalAddr and RemoteAddr hand back.
	// Accepted connections share the listener's single pair, and a connection
	// whose peer is not an IP address (Unix sockets) gets its own pair through
	// copy-on-write, so a shared pair is never mutated in place.
	addr *addrPair
	inboundScope
	inboundTail []byte                  // inbound tail buffer
	inbound     bytebuf.CompositeBuffer // inbound buffer
	remoteAddr  netip.AddrPort          // IP peer address, kept by value
}

// addrPair holds the address objects a connection returns for LocalAddr and
// RemoteAddr. A listener's pair is shared by every connection it accepts; a
// non-IP peer address forces a per-connection copy.
type addrPair struct {
	local  net.Addr
	remote net.Addr
}

// events is the Events this connection runs in: the endpoint's.
func (fc *commonConn) events() *Events { return fc.entry.ev }

// callbacks is the callback set this connection runs: its endpoint's.
func (fc *commonConn) callbacks() *callbacks { return &fc.entry.cb }

func (ev *Events) effectiveMaxOutbound() int {
	return ev.MaxOutboundBuffered
}

// payloadLimit is the accepted payload the socket refuses past:
// MaxOutboundBuffered when the endpoint's consumer reads directly from the
// socket, zero when an upper driver enforces its own admission budget.
func (fc *commonConn) payloadLimit() int {
	if fc.entry == nil || !fc.entry.directConsumer {
		return 0
	}
	return fc.events().effectiveMaxOutbound()
}

func (fc *commonConn) autoCloseOnEOF() bool {
	return fc.entry != nil && fc.entry.directConsumer && !fc.events().AllowHalfOpen
}

func (fc *commonConn) LocalAddr() net.Addr {
	if fc.addr == nil {
		return nil
	}
	return fc.addr.local
}

// setLocalAddr stores a connection's own local address; it is only for the
// cold paths that have no shared object to point at.
func (fc *commonConn) setLocalAddr(addr net.Addr) { fc.addr = &addrPair{local: addr} }

// setRemoteAddr stores the peer address. IP peers keep the compact value form;
// any other address (Unix sockets) is kept as the object itself, copied out of
// a possibly shared pair first.
func (fc *commonConn) setRemoteAddr(addr net.Addr) {
	if addr == nil {
		return
	}
	if addrPort := remoteAddrFrom(addr); addrPort.IsValid() {
		fc.remoteAddr = addrPort
		return
	}
	if fc.addr == nil {
		fc.addr = &addrPair{remote: addr}
		return
	}
	pair := *fc.addr // the pair may be shared with a listener or a parent connection
	pair.remote = addr
	fc.addr = &pair
}

// remoteAddrFrom converts an IP net.Addr to the value form the connection
// stores; non-IP addresses report the zero value.
func remoteAddrFrom(addr net.Addr) netip.AddrPort {
	switch a := addr.(type) {
	case *net.TCPAddr:
		if a != nil {
			return a.AddrPort()
		}
	case *net.UDPAddr:
		if a != nil {
			return a.AddrPort()
		}
	}
	return netip.AddrPort{}
}

// Userdata is published atomically: a layer under a protocol writes before
// the protocol's callbacks map the connection — TLS handshake records retire
// beside the WebSocket open that names its connection — so a value read by
// OnBytesWritten may be replaced in those callbacks, and the swap is one pointer,
// never a torn interface. The read is a pointer chase more than a field was;
// SetUserdata boxes its value, once per set.
func (fc *commonConn) Userdata() any {
	if held := fc.userdata.Load(); held != nil {
		return *held
	}
	return nil
}

func (fc *commonConn) SetUserdata(value any) {
	if value == nil {
		fc.userdata.Store(nil)
		return
	}
	box := value
	fc.userdata.Store(&box)
}

func (fc *commonConn) SetDeadline(t time.Time) error      { return ErrUnsupported }
func (fc *commonConn) SetReadDeadline(t time.Time) error  { return ErrUnsupported }
func (fc *commonConn) SetWriteDeadline(t time.Time) error { return ErrUnsupported }

func (fc *commonConn) WriteTo(w io.Writer) (n int64, err error) {
	fc.assertInboundAccess()
	if !fc.inbound.Empty() {
		n, err = fc.inbound.WriteTo(w)
	}

	if nil == err && 0 != len(fc.inboundTail) {
		var sz int
		sz, err = w.Write(fc.inboundTail)
		n += int64(sz)
		fc.inboundTail = fc.inboundTail[sz:]
	}

	return
}

func (fc *commonConn) Read(b []byte) (n int, err error) {
	fc.assertInboundAccess()
	if !fc.inbound.Empty() {
		if n, _ = fc.inbound.Read(b); n == len(b) {
			return
		}
	}

	if 0 != len(fc.inboundTail) {
		sz := copy(b[n:], fc.inboundTail)
		n += sz
		fc.inboundTail = fc.inboundTail[sz:]
	}
	return
}

// Peek reads across persistent inbound blocks and the borrowed current-read
// tail without advancing either. It returns a direct slice when the first
// source is already contiguous, otherwise it fills b.
func (fc *commonConn) Peek(b []byte) []byte {
	fc.assertInboundAccess()
	// inbound buffer size
	inboundLen := fc.inbound.Len()
	inboundTailLen := len(fc.inboundTail)

	if 0 == len(b) || 0 == (inboundLen+inboundTailLen) {
		return nil
	}

	if 0 == inboundLen {
		n := min(len(b), len(fc.inboundTail))
		return fc.inboundTail[:n]
	}

	data := fc.inbound.Peek(b)
	if n := len(data); n < len(b) {
		n += copy(b[n:], fc.inboundTail)
		return b[:n]
	}

	return data
}

func (fc *commonConn) PeekChunk() []byte {
	fc.assertInboundAccess()
	if !fc.inbound.Empty() {
		return fc.inbound.PeekChunk()
	}
	return fc.inboundTail
}

// Discard advances persistent blocks before the borrowed tail so stream order
// remains intact. A negative n consumes both sources completely.
func (fc *commonConn) Discard(n int) (int, error) {
	fc.assertInboundAccess()

	// inbound buffer size
	inboundLen := fc.inbound.Len()
	inboundTailLen := len(fc.inboundTail)

	// discard all inbound buffer
	if n < 0 || n > (inboundLen+inboundTailLen) {
		n = inboundLen + inboundTailLen
	}

	if 0 == n {
		return 0, nil
	}

	if 0 == inboundLen {
		fc.inboundTail = fc.inboundTail[n:]
		return n, nil
	}

	if n <= inboundLen {
		fc.inbound.Discard(n)
		return n, nil
	}

	fc.inbound.Discard(inboundLen)
	fc.inboundTail = fc.inboundTail[n-inboundLen:]
	return n, nil
}

// reserveInbound gathers the first n buffered bytes, from the persistent
// blocks and then the borrowed tail, into one block with room for n; see
// Conn.ReserveInbound.
func (fc *commonConn) reserveInbound(n, limit int) error {
	fc.assertInboundAccess()
	if limit > 0 && n > limit {
		return ErrInboundOverflow
	}
	if fc.inbound.Empty() {
		if len(fc.inboundTail) >= n {
			return nil
		}
	} else if len(fc.inbound.PeekChunk()) >= n {
		return nil
	}
	fc.inboundTail = fc.inbound.Gather(n, fc.inboundTail)
	if len(fc.inboundTail) == 0 {
		fc.inboundTail = nil
	}
	return nil
}

func (fc *commonConn) InboundBuffered() int {
	fc.assertInboundAccess()
	return fc.inbound.Len() + len(fc.inboundTail)
}

// socketCloseWait is how long a closing listener waits for syscalls and
// Controls on its socket to end before Close returns without the address
// freed; whatever holds it past that releases the socket itself, and the
// close keeps retrying until then.
const socketCloseWait = 50 * time.Millisecond
