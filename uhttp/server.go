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
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/internal/shardpool"
	"github.com/urpc/uio/internal/userdata"
)

// defaultPool lazily builds a package-wide typed shardpool shared by servers
// that do not configure a custom Options.Executor. Using *asyncState directly
// avoids IOTask interface boxing and enables AddKey/RemoveKey shard scaling
// under high concurrency (32k+ connections).
var defaultPool = sync.OnceValue(func() *shardpool.Pool[*asyncState] {
	return shardpool.New[*asyncState](runtime.GOMAXPROCS(0), shardpool.DefaultCapacity, (*asyncState).ShardKey, (*asyncState).run)
})

// defaultStreamPool isolates handlers dispatched while a request body or
// chunked trailer section is still arriving over the network, so thousands of
// slow or stalled uploaders parked in streamBody.Read never starve ready
// bodyless or inline-body requests on defaultPool.
var defaultStreamPool = sync.OnceValue(func() *shardpool.Pool[*asyncState] {
	return shardpool.New[*asyncState](runtime.GOMAXPROCS(0), shardpool.DefaultCapacity, (*asyncState).ShardKey, (*asyncState).run)
})

// Server is an HTTP/1.1 server built as a uio.Handler. Connection I/O and
// framing run on uio's non-blocking turns while handlers run asynchronously on
// an Executor (defaulting to uio's elastic sharded worker pool). The zero
// Options is usable (no Handler answers 404).
type Server struct {
	opts                 Options
	h                    Handler                      // resolved once: native handler, net/http adapter, or nil
	exec                 uio.Executor                                 // custom Options.Executor, or nil to use pool
	pool                 *shardpool.Pool[*asyncState]                 // defaultPool when opts.Executor == nil
	streamPool           atomic.Pointer[shardpool.Pool[*asyncState]]  // lazy defaultStreamPool when streaming/deep-pipeline runs
	ev                   *uio.Events
	hasDrivers           atomic.Bool  // true once any connection is hijacked/tunneled to a uio.Handler
	activeWriteDeadlines atomic.Int64 // live httpConn write deadlines currently armed
	activeWriteWaiters   atomic.Int64 // live async handlers waiting in writeGate.wait
	_                    [64]byte     // keep read-mostly server fields off stats stripes
	stats                counters
	registry             connRegistry // the connections serving HTTP, for Shutdown

	mu                sync.Mutex
	listeners         []uio.Listener
	onShutdown        []func()
	shutdownHooksOnce sync.Once
	shuttingDown      atomic.Bool
	dialCtx           context.Context
	cancelDials       context.CancelFunc
}

// NewServer builds a Server. Configure transport layers (TLS/KCP/WS) through
// Server.Listen(addr, uio.WithLayers(...)) for "http over X".
func NewServer(opts Options) *Server {
	dialCtx, cancelDials := context.WithCancel(context.Background())
	s := &Server{
		opts:        opts,
		h:           resolveHandler(opts),
		exec:        opts.Executor,
		dialCtx:     dialCtx,
		cancelDials: cancelDials,
	}
	if s.exec == nil {
		s.pool = defaultPool()
	}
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
		Pollers:             opts.Pollers,
		ReusePort:           opts.ReusePort,
		AllowHalfOpen:       opts.AllowHalfOpen,
		ReadBufferSize:      opts.ReadBufferSize,
		MaxOutboundBuffered: opts.MaxOutboundBuffered,
		MaxInboundBuffered:  saturatingInboundLimit(opts.maxBodyBytes(), opts.maxHeaderBytes()),
	}
	return s
}

// saturatingInboundLimit computes maxBody + maxHeader without overflowing int
// on 32-bit platforms when MaxBodyBytes is configured to >= 2 GiB.
func saturatingInboundLimit(maxBody int64, maxHeader int) int {
	const maxInt = int64(int(^uint(0) >> 1))
	const minChunkScanRoom = maxChunkLine + 2
	if maxBody >= maxInt-int64(maxHeader) {
		return int(maxInt)
	}
	return max(int(maxBody)+maxHeader, minChunkScanRoom)
}

// Events is the underlying Events, an escape hatch for transport layers and
// advanced tuning (Pollers/Executor). Ordinary serving needs Serve/Listen.
func (s *Server) Events() *uio.Events { return s.ev }

// Listen adds a listener. Use uio.WithLayers to stack a transport (http over X).
func (s *Server) Listen(addr string, opts ...uio.ListenOption) (uio.Listener, error) {
	if s.shuttingDown.Load() {
		return nil, net.ErrClosed
	}
	ln, err := s.ev.Listen(addr, opts...)
	if err == nil {
		s.mu.Lock()
		if s.shuttingDown.Load() {
			s.mu.Unlock()
			_ = ln.Close()
			return nil, net.ErrClosed
		}
		s.listeners = append(s.listeners, ln)
		s.mu.Unlock()
	}
	return ln, err
}

// Serve listens on addrs and serves until stopped, returning the cause.
// Addresses passed to Serve are registered through Listen in OnStart so
// Shutdown stops accepting on them just like listeners added via Listen.
func (s *Server) Serve(addrs ...string) error {
	releaseClock := acquireCoarseClock()
	defer releaseClock()
	if len(addrs) == 0 {
		return s.ev.Serve()
	}
	prevHooks := s.ev.Hooks
	var listenErr error
	s.ev.Hooks = uio.FuncHandler{
		Start: func(ev *uio.Events) {
			for _, addr := range addrs {
				if addr == "" {
					continue
				}
				if _, listenErr = s.Listen(addr); listenErr != nil {
					_ = ev.Close(listenErr)
					return
				}
			}
			if prevHooks != nil {
				prevHooks.OnStart(ev)
			}
		},
		Stop: func(ev *uio.Events) {
			if prevHooks != nil {
				prevHooks.OnStop(ev)
			}
		},
	}
	err := s.ev.Serve()
	if listenErr != nil {
		return listenErr
	}
	return err
}

// Close stops the server immediately, ending live connections.
func (s *Server) Close() error {
	s.shuttingDown.Store(true)
	if s.cancelDials != nil {
		s.cancelDials()
	}
	return s.ev.Close(nil)
}

// RegisterOnShutdown registers a function to call on Shutdown (matching
// net/http.Server.RegisterOnShutdown). Each registered function runs in its
// own goroutine when Shutdown begins, without blocking Shutdown's drain wait.
// A nil function is ignored.
func (s *Server) RegisterOnShutdown(f func()) {
	if f == nil {
		return
	}
	s.mu.Lock()
	s.onShutdown = append(s.onShutdown, f)
	s.mu.Unlock()
}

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
	s.shutdownHooksOnce.Do(func() {
		s.mu.Lock()
		hooks := s.onShutdown
		s.onShutdown = nil
		s.mu.Unlock()
		for _, f := range hooks {
			go f()
		}
	})
	for _, c := range s.registry.idle() {
		_ = c.Close()
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for s.stats.activeCount() > 0 {
		select {
		case <-ctx.Done():
			if s.cancelDials != nil {
				s.cancelDials()
			}
			_ = s.ev.Close(nil)
			return ctx.Err()
		case <-ticker.C:
		}
	}
	if s.cancelDials != nil {
		s.cancelDials()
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

func (s *Server) ensureStreamPool() *shardpool.Pool[*asyncState] {
	if sp := s.streamPool.Load(); sp != nil {
		return sp
	}
	sp := defaultStreamPool()
	s.streamPool.Store(sp)
	return sp
}

func resolveHandler(opts Options) Handler { return opts.Handler }

func (s *Server) onOpen(c uio.Conn) {
	// A connection adopted already handed to a driver (a CONNECT tunnel leg):
	// its userdata is the driver, not an HTTP conn. Count it; onClose releases it.
	if _, ok := c.Userdata().(uio.Handler); ok {
		s.hasDrivers.Store(true)
		s.stats.local().activeConns.Add(1)
		return
	}
	if s.shuttingDown.Load() {
		_ = c.Close()
		return
	}
	if s.opts.MaxConns > 0 && s.stats.activeCount() >= int64(s.opts.MaxConns) {
		s.stats.local().rejected.Add(1)
		_ = c.Close()
		return
	}
	hc := newHTTPConn(s, c)
	if !userdata.SetBox(c, hc.selfBox) {
		c.SetUserdata(hc)
	}
	s.registry.add(hc)
	s.stats.local().activeConns.Add(1)
	if s.shuttingDown.Load() {
		// Dekker check paired with Shutdown's registry.idle() scan so a
		// connection accepted concurrently with listener close does not stall
		// Shutdown until HeaderTimeout.
		_ = c.Close()
	}
}

func (s *Server) onRead(c uio.Conn) error {
	if hc, ok := c.Userdata().(*httpConn); ok {
		err := hc.onRead()
		if err == nil {
			err = hc.armIfQueued(c)
		}
		return err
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
		err := hc.onTimer()
		if err == nil {
			err = hc.armIfQueued(c)
		}
		return err
	}
	if h, ok := c.Userdata().(uio.Handler); ok {
		return h.OnTimer(c)
	}
	return nil
}

func (s *Server) onClose(c uio.Conn, err error) {
	switch v := c.Userdata().(type) {
	case *httpConn:
		canRecycle := v.onClose()
		s.registry.remove(v)
		if canRecycle {
			// OnClose is the connection's final callback and no async worker
			// is still running against v, so v serves the next connection.
			c.SetUserdata(nil)
			v.recycle()
		}
	case uio.Handler:
		// Hijacked to a driver: counted at open, so release the count here,
		// then let the driver finish.
		s.stats.local().activeConns.Add(-1)
		v.OnClose(c, err)
	}
	// A nil userdata means the connection was refused at open (MaxConns) and
	// never counted: nothing to release.
}

func (s *Server) onBytesRead(c uio.Conn, n int) {
	s.stats.local().bytesRead.Add(uint64(n))
	if !s.hasDrivers.Load() {
		return
	}
	switch v := c.Userdata().(type) {
	case *httpConn:
	case uio.TrafficObserver:
		v.OnBytesRead(c, n)
	}
}

func (s *Server) onBytesWritten(c uio.Conn, n int) {
	// The write deadline bounds a stall in a response's flush. Bytes still
	// queued after a report are the state it can save: each report of progress
	// pushes it back, and the flush that drains the last byte clears it, so a
	// pooled idle connection carries no deadline and the request path never
	// touches the timer at all.
	s.stats.local().bytesWritten.Add(uint64(n))
	if !s.hasDrivers.Load() && c.OutboundBuffered() == 0 &&
		s.activeWriteDeadlines.Load() == 0 && s.activeWriteWaiters.Load() == 0 {
		return
	}
	switch v := c.Userdata().(type) {
	case *httpConn:
		if g := v.gate.Load(); g != nil {
			g.signal()
		}
		if v.outPaused.Load() {
			v.maybeReleaseOutboundBackpressure()
		}
		if c.OutboundBuffered() > 0 {
			v.noteWriteProgress()
		} else if v.wdAt.Load() != 0 {
			v.clearWriteDeadline()
		}
	case uio.TrafficObserver:
		v.OnBytesWritten(c, n)
	}
}

// connRegistry holds the connections serving HTTP, for Shutdown to close the
// idle ones. It is intrusive — a connection carries its own links — and
// sharded by the connection's key, so registering allocates nothing and
// connections opening on different CPUs rarely share a lock.
type connRegistry struct {
	shards [registryShards]registryShard
}

const registryShards = 64

type registryShard struct {
	mu   sync.Mutex
	head *httpConn
	_    [64 - 16]byte // a cache line of its own
}

func (r *connRegistry) shard(hc *httpConn) *registryShard {
	return &r.shards[hc.key%registryShards]
}

func (r *connRegistry) add(hc *httpConn) {
	sh := r.shard(hc)
	sh.mu.Lock()
	hc.prev, hc.next = nil, sh.head
	if sh.head != nil {
		sh.head.prev = hc
	}
	sh.head = hc
	hc.registered = true
	sh.mu.Unlock()
}

// remove takes hc out, if it is in: a hijacked connection leaves at the
// handoff and closes later.
func (r *connRegistry) remove(hc *httpConn) {
	sh := r.shard(hc)
	sh.mu.Lock()
	if hc.registered {
		if hc.prev != nil {
			hc.prev.next = hc.next
		} else {
			sh.head = hc.next
		}
		if hc.next != nil {
			hc.next.prev = hc.prev
		}
		hc.prev, hc.next, hc.registered = nil, nil, false
	}
	sh.mu.Unlock()
}

// idle lists the connections waiting between requests. The caller closes
// them after the shard locks are released: a close whose turn cannot be
// scheduled runs OnClose on the closing goroutine, which removes it here.
func (r *connRegistry) idle() []uio.Conn {
	var conns []uio.Conn
	for i := range r.shards {
		sh := &r.shards[i]
		sh.mu.Lock()
		for hc := sh.head; hc != nil; hc = hc.next {
			if hc.idle.Load() {
				conns = append(conns, hc.conn)
			}
		}
		sh.mu.Unlock()
	}
	return conns
}
