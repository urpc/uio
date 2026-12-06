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
	"time"

	"github.com/urpc/uio"
)

// Handler is the native zero-allocation request handler. Each request runs
// asynchronously on the server's Executor (defaulting to uio's elastic sharded
// worker pool), so handlers may block safely without stalling the event loop.
type Handler interface {
	ServeHTTP(w ResponseWriter, r *Request)
}

// HandlerFunc adapts a function to Handler.
type HandlerFunc func(ResponseWriter, *Request)

func (f HandlerFunc) ServeHTTP(w ResponseWriter, r *Request) { f(w, r) }

// Options configures a Server. The zero value is a usable server with safe
// defaults (no Handler answers 404 for every request).
type Options struct {
	Handler Handler // request handler; adapt a net/http.Handler with AdaptHandler

	// Executor schedules handlers off the connection turn. When nil, a shared
	// uio.NewExecutor(0) is used so handlers may always block safely. A body
	// larger than 256 KiB, and any chunked body, streams to the handler as it
	// arrives through a bounded window whose filling pauses the connection's
	// input, and its writes wait while more than 1 MiB of its response — or a
	// smaller MaxOutboundBuffered — is queued; responses stay in request order
	// per connection. Set a custom uio.Executor (e.g. a dedicated pool) to
	// override the default scheduler.
	Executor uio.Executor

	// Limits (zero uses the default). A body within the 256 KiB stream window
	// arrives whole before dispatch; a larger or chunked body streams through
	// the window, whose filling pauses the connection's input (and stops a
	// layered stack from pulling), so memory stays bounded over TLS as well.
	MaxHeaderBytes int   // head section size cap, and a chunked body's trailer section's; default 64 KiB
	MaxHeaderCount int   // header field count cap; default 100
	MaxBodyBytes   int64 // request body cap; default 8 MiB
	MaxConns       int   // concurrent connection cap; 0 = unlimited

	// Timeouts (zero uses the default; negative disables). HeaderTimeout bounds
	// a connection's first head from the connection's start, and a later head
	// from its first byte; IdleTimeout bounds the wait between a response's end
	// and that byte. A body streamed to an async handler is timed by its
	// stalls, not its total time: the BodyTimeout clock restarts whenever bytes
	// arrive and stops while the window is full, and its expiry fails the
	// handler's Body reads with ErrBodyTimeout. WriteTimeout likewise bounds a
	// stall in a response's flush, not its total time: each byte sent pushes the
	// deadline back, so a steady client is never cut for a large reply.
	HeaderTimeout time.Duration // time to receive a complete head; default 10s
	BodyTimeout   time.Duration // time to receive the body; default 60s
	IdleTimeout   time.Duration // keep-alive idle; default 60s
	WriteTimeout  time.Duration // response write stall deadline; default 30s

	// Transport tuning forwarded to the underlying uio.Events (zero uses uio defaults).
	Pollers             int  // event loop count; 0 = uio adaptive default
	ReusePort           bool // set SO_REUSEPORT on listeners (one socket per loop)
	AllowHalfOpen       bool // allow responding after the peer half-closes
	ReadBufferSize      int  // socket read buffer; 0 = uio default
	MaxOutboundBuffered int  // per-connection outbound queue cap; 0 = unlimited

	// BaseContext optionally specifies a function that returns the base context
	// for incoming requests on this server. When nil, Request.Context derives
	// from context.Background() lazily with zero overhead. When non-nil,
	// Request.Context inherits values, deadlines, and cancellation from the
	// returned context in addition to canceling on client disconnect or handler
	// return.
	BaseContext func() context.Context

	// ConnContext optionally specifies a function that modifies the context
	// used for a new connection c (matching net/http.Server.ConnContext). The
	// provided ctx is derived from BaseContext (or context.Background() when
	// BaseContext is nil). A nil return falls back to ctx.
	ConnContext func(ctx context.Context, c uio.Conn) context.Context

	// ConnectDial enables CONNECT tunneling (RFC 9110 §9.3.6): it dials the
	// requested authority, and uhttp answers 200 then relays the two legs
	// bidirectionally. nil disables CONNECT (answered 501).
	ConnectDial func(ctx context.Context, target string) (net.Conn, error)
	// ConnectTimeout bounds the CONNECT target dial when positive; zero disables
	// the dial timeout.
	ConnectTimeout time.Duration
	// ConnectIdleTimeout closes a CONNECT tunnel after this long without bytes
	// in either direction; default 5m. Negative disables the idle watchdog.
	ConnectIdleTimeout time.Duration
}

const (
	defaultMaxHeaderBytes = 64 << 10
	defaultMaxHeaderCount = 100
	defaultMaxBodyBytes   = 8 << 20
	defaultMaxURILen      = 8 << 10
	defaultHeaderTimeout  = 10 * time.Second
	defaultBodyTimeout    = 60 * time.Second
	defaultIdleTimeout    = 60 * time.Second
	defaultWriteTimeout   = 30 * time.Second
)

func (o Options) maxHeaderBytes() int {
	if o.MaxHeaderBytes > 0 {
		return o.MaxHeaderBytes
	}
	return defaultMaxHeaderBytes
}

func (o Options) maxHeaderCount() int {
	if o.MaxHeaderCount > 0 {
		return o.MaxHeaderCount
	}
	return defaultMaxHeaderCount
}

func (o Options) maxBodyBytes() int64 {
	if o.MaxBodyBytes > 0 {
		return o.MaxBodyBytes
	}
	return defaultMaxBodyBytes
}

func (o Options) headerTimeout() time.Duration {
	if o.HeaderTimeout != 0 {
		return o.HeaderTimeout
	}
	return defaultHeaderTimeout
}

func (o Options) bodyTimeout() time.Duration {
	if o.BodyTimeout != 0 {
		return o.BodyTimeout
	}
	return defaultBodyTimeout
}

func (o Options) idleTimeout() time.Duration {
	if o.IdleTimeout != 0 {
		return o.IdleTimeout
	}
	return defaultIdleTimeout
}

func (o Options) writeTimeout() time.Duration {
	if o.WriteTimeout != 0 {
		return o.WriteTimeout
	}
	return defaultWriteTimeout
}

func (o Options) connectIdleTimeout() time.Duration {
	if o.ConnectIdleTimeout != 0 {
		return o.ConnectIdleTimeout
	}
	return 5 * time.Minute
}

func (o Options) limits() limits {
	return limits{
		maxHeaderBytes: o.maxHeaderBytes(),
		maxHeaderCount: o.maxHeaderCount(),
		maxURILen:      defaultMaxURILen,
	}
}
