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
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urpc/uio"
)

// Server is an HTTP/1.1 server built as a uio.Handler. Connections stay plain
// sockets; each runs an httpConn state machine on its own turns with no
// goroutine per request. The zero Options is usable (no Handler answers 501).
type Server struct {
	opts  Options
	h     Handler // resolved once: native handler, net/http adapter, or nil
	ev    *uio.Events
	stats counters
	conns sync.Map // uio.Conn -> *httpConn

	nextKey atomic.Uint32 // assigns each connection a stable executor shard key

	mu           sync.Mutex
	listeners    []uio.Listener
	shuttingDown atomic.Bool
}

// NewServer builds a Server. Configure transport layers (TLS/KCP/WS) through
// Events().Listen(addr, uio.WithLayers(...)) for "http over X".
func NewServer(opts Options) *Server {
	s := &Server{opts: opts, h: resolveHandler(opts)}
	s.ev = &uio.Events{
		Handler: uio.FuncHandler{
			Open:  s.onOpen,
			Read:  s.onRead,
			Timer: s.onTimer,
			Close: s.onClose,
		},
		Observer: uio.FuncHandler{
			BytesRead:    s.onBytesRead,
			BytesWritten: s.onBytesWritten,
		},
		AllowHalfOpen:      opts.AllowHalfOpen,
		ReadBufferSize:     opts.ReadBufferSize,
		MaxInboundBuffered: int(opts.maxBodyBytes()) + opts.maxHeaderBytes(),
	}
	return s
}

// Events is the underlying Events, an escape hatch for transport layers and
// advanced tuning (Pollers/Executor). Ordinary serving needs Serve/Listen.
func (s *Server) Events() *uio.Events { return s.ev }

// Listen adds a listener. Use uio.WithLayers to stack a transport (http over X).
func (s *Server) Listen(addr string, opts ...uio.ListenOption) (uio.Listener, error) {
	ln, err := s.ev.Listen(addr, opts...)
	if err == nil {
		s.mu.Lock()
		s.listeners = append(s.listeners, ln)
		s.mu.Unlock()
	}
	return ln, err
}

// Serve listens on addrs and serves until stopped, returning the cause.
func (s *Server) Serve(addrs ...string) error { return s.ev.Serve(addrs...) }

// Close stops the server immediately, ending live connections.
func (s *Server) Close() error { return s.ev.Close(nil) }

// Shutdown gracefully stops: it stops accepting, closes idle connections,
// lets in-flight requests finish (they close after their response), and waits
// for the drain until ctx is done, then force-closes the rest.
func (s *Server) Shutdown(ctx context.Context) error {
	s.shuttingDown.Store(true)
	s.mu.Lock()
	lns := s.listeners
	s.listeners = nil
	s.mu.Unlock()
	for _, ln := range lns {
		_ = ln.Close()
	}
	s.conns.Range(func(k, v any) bool {
		if hc := v.(*httpConn); hc.idle.Load() {
			_ = hc.conn.Close()
		}
		return true
	})
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for s.stats.activeConns.Load() > 0 {
		select {
		case <-ctx.Done():
			_ = s.ev.Close(nil)
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return s.ev.Close(nil)
}

// Wait blocks until every loop and connection task has stopped.
func (s *Server) Wait() error { return s.ev.Wait() }

// Stats returns a zero-allocation snapshot.
func (s *Server) Stats() Stats { return s.stats.snapshot() }

// handler returns the configured handler, or nil (404). Resolved once in
// NewServer. A net/http.Handler is converted with AdaptHandler.
func (s *Server) handler() Handler { return s.h }

func resolveHandler(opts Options) Handler { return opts.Handler }

func (s *Server) onOpen(c uio.Conn) {
	// A connection adopted already handed to a driver (a CONNECT tunnel leg):
	// its userdata is the driver, not an HTTP conn. Count it; onClose releases it.
	if h, ok := c.Userdata().(uio.Handler); ok {
		s.conns.Store(c, h)
		s.stats.activeConns.Add(1)
		return
	}
	if s.opts.MaxConns > 0 && s.stats.activeConns.Load() >= int64(s.opts.MaxConns) {
		s.stats.rejected.Add(1)
		_ = c.Close()
		return
	}
	hc := newHTTPConn(s, c)
	c.SetUserdata(hc)
	s.conns.Store(c, hc)
	s.stats.activeConns.Add(1)
}

func (s *Server) onRead(c uio.Conn) error {
	if hc, ok := c.Userdata().(*httpConn); ok {
		return hc.onRead()
	}
	// A hijacked connection handed to another protocol (e.g. uws): its driver,
	// stored as userdata, owns the turns now.
	if h, ok := c.Userdata().(uio.Handler); ok {
		return h.OnRead(c)
	}
	return nil
}

func (s *Server) onTimer(c uio.Conn) error {
	if hc, ok := c.Userdata().(*httpConn); ok {
		return hc.onTimer()
	}
	if h, ok := c.Userdata().(uio.Handler); ok {
		return h.OnTimer(c)
	}
	return nil
}

func (s *Server) onClose(c uio.Conn, err error) {
	switch v := c.Userdata().(type) {
	case *httpConn:
		v.onClose()
		s.conns.Delete(c)
	case uio.Handler:
		// Hijacked to a driver: counted at open, so release the tracking here,
		// then let the driver finish.
		s.conns.Delete(c)
		s.stats.activeConns.Add(-1)
		v.OnClose(c, err)
	}
	// A nil userdata means the connection was refused at open (MaxConns) and
	// never counted: nothing to release.
}

func (s *Server) onBytesRead(c uio.Conn, n int) {
	s.stats.bytesRead.Add(uint64(n))
	if o, ok := c.Userdata().(uio.TrafficObserver); ok {
		o.OnBytesRead(c, n)
	}
}

func (s *Server) onBytesWritten(c uio.Conn, n int) {
	s.stats.bytesWritten.Add(uint64(n))
	if o, ok := c.Userdata().(uio.TrafficObserver); ok {
		o.OnBytesWritten(c, n)
	}
	// The write deadline bounds a response's flush, and a flush that leaves
	// bytes behind is the only state it can save: arm it here — after the
	// flush, when the stall is visible — and clear it on the flush that drains
	// the last byte, so a pooled idle connection carries no deadline and the
	// request path never touches the timer at all.
	if hc, ok := c.Userdata().(*httpConn); ok {
		if c.OutboundBuffered() > 0 {
			if !hc.wdArmed.Load() {
				if d := hc.srv.opts.writeTimeout(); d > 0 {
					_ = c.SetWriteDeadline(time.Now().Add(d))
					hc.wdArmed.Store(true)
				}
			}
		} else if hc.wdArmed.Swap(false) {
			_ = c.SetWriteDeadline(time.Time{})
		}
	}
}
