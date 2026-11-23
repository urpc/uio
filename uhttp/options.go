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

// Handler is the native zero-allocation request handler. It runs on the
// connection's turn and must return promptly; a slow handler blocks the turn
// (async dispatch is a later phase).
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

	// Executor schedules handlers off the connection turn. When set, each
	// request's handler runs as a task on it (async), so a handler may block and
	// a large body streams to it through a bounded, backpressured window;
	// responses stay in request order per connection. When nil, handlers run
	// inline on the turn (the sync fast path, which buffers a bounded body whole
	// before dispatch). Use uio.NewExecutor for uio's own elastic, affinity-aware
	// scheduling. Chunked requests stay inline regardless.
	Executor uio.Executor

	// Limits (zero uses the default).
	MaxHeaderBytes int   // head section size cap, and a chunked body's trailer section's; default 64 KiB
	MaxHeaderCount int   // header field count cap; default 100
	MaxBodyBytes   int64 // request body cap; default 8 MiB
	MaxConns       int   // concurrent connection cap; 0 = unlimited

	// Timeouts (zero uses the default; negative disables).
	HeaderTimeout time.Duration // time to receive a complete head; default 10s
	BodyTimeout   time.Duration // time to receive the body; default 60s
	IdleTimeout   time.Duration // keep-alive idle; default 60s
	WriteTimeout  time.Duration // response write deadline; default 30s

	AllowHalfOpen  bool // allow responding after the peer half-closes
	ReadBufferSize int  // socket read buffer; 0 = uio default

	// ConnectDial enables CONNECT tunneling (RFC 9110 §9.3.6): it dials the
	// requested authority, and uhttp answers 200 then relays the two legs
	// bidirectionally. nil disables CONNECT (answered 501).
	ConnectDial func(ctx context.Context, target string) (net.Conn, error)
	// ConnectTimeout bounds the CONNECT target dial; default 30s.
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
