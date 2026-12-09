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
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urpc/uio"
)

// Server accepts WebSocket connections over a UIO transport. Configure its
// fields before calling Serve; Serve freezes the connection configuration.
type Server struct {
	// Options configures the protocol, the transport and backpressure, and
	// carries the Handler every connection reports to.
	Options
	// CheckOrigin accepts an upgrade request. Nil accepts every origin.
	CheckOrigin func(*http.Request) bool
	// Authorize decides an upgrade request that passed validation and
	// CheckOrigin, before the server answers it. A nil error accepts it, and
	// userdata becomes the connection's Userdata from OnOpen on (`uws.Conn`
	// in the sugar; a stack's `ServerLayer` reports it through
	// uio.FindLayer instead). On the ServeHTTP path Authorize runs on the
	// http server's goroutine, before the connection is adopted. An error
	// refuses it: a *RejectError with the status, header and reason it names,
	// any other error with 403. A refused connection never reaches the
	// Handler. Authorize runs on the connection's turn, so a slow check holds
	// up that connection only; it must not block for long all the same. Nil
	// accepts every request.
	Authorize func(r *http.Request) (userdata any, err error)

	config  *connConfig
	opts    Options     // resolved snapshot, fixed at Serve
	events  *uio.Events // private transport configuration
	started atomic.Bool
	ready   atomic.Bool
	closeMu sync.Mutex
	closed  bool

	// startHook runs inside the transport's OnStart, after ready is set; it
	// lets tests observe or block startup on the calling goroutine.
	startHook func()
	// readyOnce closes readyCh when the transport comes up, for Ready.
	readyOnce sync.Once
	readyCh   chan struct{}
}

// NewServer returns a Server using opts. http.Server-style: the exported
// fields are the configuration, this constructor only fills them in.
func NewServer(opts Options) *Server {
	return &Server{Options: opts}
}

func (s *Server) readyChannel() chan struct{} {
	s.closeMu.Lock()
	ch := s.readyCh
	if ch == nil {
		ch = make(chan struct{})
		s.readyCh = ch
	}
	s.closeMu.Unlock()
	return ch
}

// Ready returns a channel closed once Serve has brought the transport up: the
// moment ServeHTTP begins accepting upgrades. A Server that never gets there —
// Serve failed to bind, or Close came first — never closes it, so a caller
// waiting on it must bound the wait. Mounting behind net/http, wait on this
// before taking traffic: an upgrade that arrives earlier gets HTTP 500.
func (s *Server) Ready() <-chan struct{} { return s.readyChannel() }

// Serve starts the event loops and listens on each supplied address. Calling
// Serve without an address prepares the Server for use as an http.Handler.
// A Server used only through UpgradeConn needs no Serve at all: the handoff
// resolves the configuration on demand and drives connections on the owning
// server's loops, not these.
func (s *Server) Serve(addrs ...string) error {
	s.closeMu.Lock()
	if s.closed {
		s.closeMu.Unlock()
		return ErrClosed
	}
	if _, err := s.resolveConfigLocked(); err != nil {
		s.closeMu.Unlock()
		return err
	}
	if !s.started.CompareAndSwap(false, true) {
		s.closeMu.Unlock()
		return ErrServerStarted
	}
	opts := s.opts
	events := opts.transportEvents()
	s.events = events
	// One listener per address, each carrying the TLS chain when a TLSConfig
	// asks for wss: the layers belong to the listener, not to the Events.
	// OnStart binds them — the runtime is up by then, accepting has not
	// started, and it runs on the goroutine that called Serve.
	var layers []uio.Layer
	if opts.TLSConfig != nil {
		layers = []uio.Layer{serverTLSLayer(opts.TLSConfig, opts)}
	}
	var listenErr error
	handler := uio.FuncHandler{
		Start: func(*uio.Events) {
			for _, addr := range addrs {
				if addr == "" {
					continue
				}
				var ln uio.Listener
				if len(layers) > 0 {
					ln, listenErr = events.Listen(addr, uio.WithLayers(layers...))
				} else {
					ln, listenErr = events.Listen(addr)
				}
				_ = ln
				if listenErr != nil {
					break
				}
			}
			if listenErr != nil {
				_ = events.Close(listenErr)
				return
			}
			s.closeMu.Lock()
			if !s.closed {
				s.ready.Store(true)
			}
			hook := s.startHook
			s.closeMu.Unlock()
			if hook != nil {
				hook()
			}
			if s.ready.Load() {
				s.readyOnce.Do(func() { close(s.readyChannel()) })
			}
		},
		Open:  s.onOpen,
		Read:  serverOnData,
		Close: s.onClose,
	}
	if s.config.heartbeatInterval > 0 || s.config.observeTraffic {
		handler.BytesWritten = serverOnOutbound
	}
	if s.config.heartbeatInterval > 0 {
		// Only the heartbeat needs a timer callback: OnRead ticks it on
		// every data turn, and the timer reaches a connection whose reads
		// are paused, which runs no OnRead.
		handler.Timer = serverOnTimer
	}
	if s.config.observeTraffic {
		handler.BytesRead = serverOnInbound
	}
	events.Handler = handler
	events.Observer, events.Hooks = handler, handler
	s.closeMu.Unlock()

	err := events.Serve()
	s.ready.Store(false)
	_ = s.Close(err)
	if listenErr != nil {
		return listenErr
	}
	return err
}

// Close permanently stops the server and requests transport shutdown. It
// returns once the shutdown is requested; a Serve running on the server
// returns after all event loops and connection tasks have exited.
func (s *Server) Close(err error) error {
	s.closeMu.Lock()
	if s.closed {
		s.closeMu.Unlock()
		return nil
	}
	s.closed = true
	s.ready.Store(false)
	events := s.events
	s.closeMu.Unlock()

	if events == nil {
		return nil
	}
	return events.Close(err)
}

// resolveConfigLocked resolves the connection configuration once, under
// closeMu. Serve and the UpgradeConn handoff share it: the handoff needs only
// the configuration, not the event loops Serve starts, so it can prepare a
// Server that was never served.
func (s *Server) resolveConfigLocked() (*connConfig, error) {
	if s.config != nil {
		return s.config, nil
	}
	opts, err := s.Options.resolve()
	if err != nil {
		return nil, err
	}
	s.opts = opts
	s.config = newServerConnConfig(opts, s.CheckOrigin, s.Authorize)
	return s.config, nil
}

func (c *Conn) expireHeartbeat() {
	if c.state.Load()&(stateClosed|stateClosing) != 0 {
		return
	}
	c.sendHeartbeatClose(1001, "heartbeat timeout")
}

// onOpen distinguishes an adopted, pre-validated net/http upgrade from a native
// socket that still needs incremental HTTP parsing.
func (s *Server) onOpen(raw uio.Conn) {
	if conn, ok := raw.Userdata().(*Conn); ok && conn != nil {
		if state := conn.handshake.Load(); state != nil && state.upgrade != nil {
			conn.setRaw(raw)
			_ = s.openHTTPConnection(conn, state, true)
			return
		}
	}
	conn := s.newConnection(raw)
	hs := newServerHandshake()
	conn.attachUserdata(raw)
	conn.initServerHandshake(hs, conn.config.handshakeTimeout)
}

func (s *Server) newConnection(raw uio.Conn) *Conn {
	config := s.config
	if config == nil {
		opts, _ := s.Options.resolve()
		config = newServerConnConfig(opts, s.CheckOrigin, s.Authorize)
	}
	conn := &Conn{
		config:  config,
		handler: config.handler,
	}
	conn.selfBox = conn
	if config.heartbeatInterval > 0 {
		conn.heartbeat = &heartbeatState{}
	}
	if !conn.setRaw(raw) && config.fastSendBase {
		conn.state.Store(stateFastSend)
	}
	return conn
}

func (s *Server) onData(raw uio.Conn) error { return serverOnData(raw) }

func (s *Server) onOutbound(raw uio.Conn, n int) { serverOnOutbound(raw, n) }

func serverOnData(raw uio.Conn) error {
	conn, ok := raw.Userdata().(*Conn)
	if !ok || conn == nil {
		return ErrClosed
	}
	err := conn.readAvailable()
	if err != nil && protocolCloseOwnsTransport(err) {
		// protocolClose owns the graceful transport shutdown after its Close
		// frame drains; returning the protocol error would close std transports
		// before their asynchronous writer sends it.
		return nil
	}
	return err
}

func serverOnTimer(raw uio.Conn) error {
	if conn, ok := raw.Userdata().(*Conn); ok && conn != nil {
		conn.timerTick(time.Now(), raw.InboundBuffered() > 0)
	}
	return nil
}

// serverOnInbound reports transport bytes to a Handler that observes traffic.
func serverOnInbound(raw uio.Conn, n int) {
	if conn, ok := raw.Userdata().(*Conn); ok && conn != nil {
		if observer, ok := conn.handler.(TrafficObserver); ok {
			observer.OnBytesRead(conn, n)
		}
	}
}

func serverOnOutbound(raw uio.Conn, n int) {
	if conn, ok := raw.Userdata().(*Conn); ok && conn != nil {
		conn.onTransportProgress(n)
		conn.observeOutbound(n)
	}
}

// onClose releases incremental protocol state before publishing the terminal
// callback. closed makes duplicate transport notifications harmless.
func (s *Server) onClose(raw uio.Conn, err error) {
	conn, ok := raw.Userdata().(*Conn)
	if !ok || conn == nil {
		return
	}
	s.closeConn(conn, err)
}

// closeConn releases a connection's protocol state and publishes its terminal
// callback. onClose calls it for the Server's own accepts; an UpgradeConn
// driver calls it for a connection another server's loops drive.
func (s *Server) closeConn(conn *Conn, err error) {
	if !conn.isOpened() {
		conn.stopHandshakeTimer()
		if !conn.claimClosed() {
			return
		}
		conn.releaseReadState()
		if conn.config != nil {
			conn.config.stats.noteHandshakeFailed(conn, false)
		}
		conn.stopCloseTimer()
		return
	}
	if !conn.claimClosed() {
		return
	}
	conn.releaseReadState()
	if conn.config != nil {
		conn.config.stats.noteClosed(conn)
	}
	conn.stopCloseTimer()
	info := conn.closeInfo()
	if info.Err == nil {
		if err == nil {
			err = io.EOF
		}
		info.Err = err
	}
	conn.notifyClose(info)
}

// Stats returns a point-in-time, zero-allocation runtime snapshot of s.
func (s *Server) Stats() Stats {
	if s == nil {
		return Stats{}
	}
	s.closeMu.Lock()
	ev := s.events
	cfg := s.config
	s.closeMu.Unlock()
	var tr uio.Stats
	if ev != nil {
		tr = ev.Stats()
	}
	if cfg == nil {
		return Stats{Transport: tr}
	}
	return cfg.stats.snapshot(tr)
}
