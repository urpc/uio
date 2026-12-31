<p align="center">
  <img src="assets/banner.svg" alt="uhttp: HTTP/1.1 for Go, on uio" width="100%">
</p>

<p align="center">
  <a href="https://pkg.go.dev/github.com/urpc/uio/uhttp"><img src="https://pkg.go.dev/badge/github.com/urpc/uio/uhttp.svg" alt="Go Reference"></a>
  <a href="http11probe/README.md"><img src="https://img.shields.io/badge/Http11Probe-170%2F170%20passed-22D3EE" alt="Http11Probe"></a>
  <a href="https://github.com/urpc/uio/blob/main/LICENSE"><img src="https://img.shields.io/badge/license-Apache%202.0-blue.svg" alt="License"></a>
</p>

**uhttp** is a production HTTP/1.1 server for Go, built as a `uio.Handler` on the
[uio](https://github.com/urpc/uio) event engine. Socket I/O, head parsing and
message framing run on uio's non-blocking connection turns, while each request
handler runs asynchronously on an elastic sharded `Executor` pool — so handlers
may block freely without stalling the event loops, and the headers reach you
straight from the connection's pooled head buffer without a copy.

## Highlights

- **Standards first.** RFC 9110 / 9112 message framing with request-smuggling
  defenses, `Host` validation, `Expect: 100-continue` and 417, `Upgrade` / 101
  switching, `CONNECT` tunneling, `HEAD` and 1xx/204/304 body suppression, and
  chunked bodies with trailers — validated against the
  [Http11Probe conformance suite](http11probe/README.md).
- **Zero-alloc fast path.** Header keys and values alias the head buffer; the
  head and response buffers are pooled and reused across keep-alive requests;
  the `Date` header is cached per second; the response head and the first body
  write leave as one `writev`.
- **Zero-copy I/O.** `SendFile` (`sendfile(2)` on a plain socket) and `WriteShared`
  on the way out, with internal `writev` framing; a `CONNECT` tunnel relays with
  `splice(2)` where both legs allow it.
- **Two handler forms.** A native zero-allocation `Handler` for the fast path;
  `AdaptHandler` converts a `net/http.Handler` to reuse the existing ecosystem.
- **Async by default.** Every handler runs off the connection turn on an
  elastic, affinity-aware `Executor` (defaulting to a shared `uio.NewExecutor(0)`),
  so handlers may block safely. A large or chunked request body streams to it as
  it arrives with backpressure, its writes wait while the client lags, and
  `100 Continue` is sent lazily on the first body read.
- **Protocol handoff.** `Hijack`, `SwitchProtocols` and `RawHead` hand a
  connection to another protocol — [uws](../uws) upgrades directly from a
  `uhttp` handler via `Server.UpgradeUHTTP` (or from raw head bytes via
  `Server.UpgradeConn`) and drives it from uhttp's own loops. `CONNECT` relays a
  tunnel.
- **Bounded by design.** Header, body, idle and write timeouts; caps on header
  size and count, body size and concurrent connections; and a lingering close
  that delivers an error reply instead of RST-ing it away.

## Install

```go
import "github.com/urpc/uio/uhttp"
```

The package ships inside the [uio module](https://github.com/urpc/uio);
`go get github.com/urpc/uio` fetches it.

## Quick start

```go
package main

import (
	"log"

	"github.com/urpc/uio/uhttp"
)

func main() {
	srv := uhttp.NewServer(uhttp.Options{
		Handler: uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.WriteString("hello from uhttp\n")
		}),
	})
	log.Fatal(srv.Serve("tcp://:8080"))
}
```

`Serve` takes any number of addresses and returns once every connection has
finished. The zero `Options` is a usable server with safe defaults; with no
`Handler` every request is answered 404.

## How it works

1. **Accumulate the head.** Inbound bytes are scanned for `CRLFCRLF` and only
   the head bytes are copied into a pooled buffer; body bytes that share the
   read chunk stay in the socket buffer. A large read full of pipelined requests
   is not re-copied per request.
2. **Parse and frame.** The request line and headers are parsed zero-copy into
   `Request`, aliasing the head buffer. `Content-Length` / `Transfer-Encoding`
   are resolved and ambiguous framing is rejected before the handler runs.
3. **Dispatch.** A complete head (and any fixed-length body within 256 KiB)
   dispatches the handler as a task on the `Executor` (defaulting to
   `uio.NewExecutor(0)`). Larger fixed-length bodies and chunked bodies stream
   from the head through a bounded window. The handler reads `Request.Body` and
   writes the response through `ResponseWriter`.
4. **Frame the reply.** The status line and headers are serialized once; small
   unflushed replies (≤ 4 KiB) without trailers automatically infer
   `Content-Length` (including `Content-Length: 0` for empty responses and
   HTTP/1.0 keep-alive), while streamed or larger replies switch to chunked or
   close-delimited framing. `HEAD` and 1xx/204/304 suppress the body.
5. **Keep-alive or close.** Once the handler completes, up to 256 KiB of any
   unread streamed request body is drained automatically (matching `net/http`)
   so keep-alive connections stay reusable; larger unread bodies close the
   connection instead. The buffers are reused and the connection waits for the
   next request under the idle timeout. An error reply half-closes and lingers
   so the peer reads it whole. A closed connection's state, buffers included,
   serves the next connection.

## Configuration

`Options` holds every setting; the zero value means the defaults. Options are
read when the server starts.

| Field | Default | What it does |
| --- | --- | --- |
| `Handler` | nil | The request handler. nil answers 404. Convert a `net/http.Handler` with `AdaptHandler`. |
| `Executor` | shared `uio.NewExecutor(0)` | Runs each handler as a task off the turn: large/chunked bodies stream with backpressure, and writes wait while the client lags. Override with a custom `uio.Executor` if desired. |
| `BaseContext` | nil (`context.Background()`) | Optional hook `func() context.Context` providing the base context for incoming requests; values, deadlines, and cancellation propagate into `Request.Context()` without allocating per connection when nil. |
| `ConnContext` | nil | Optional hook `func(ctx context.Context, c uio.Conn) context.Context` that derives a per-connection base context from `BaseContext` (matching `net/http.Server.ConnContext`). |
| `MaxHeaderBytes` | 64 KiB | Head section cap (request line + headers; larger is answered 431), and the cap on a chunked body's trailer section (larger fails `Body.Read` with `ErrHeaderTooLarge`). |
| `MaxHeaderCount` | 100 | Header field count cap; more is answered 431. |
| `MaxBodyBytes` | 8 MiB | Request body cap; a larger declared body is answered 413, and an oversize chunked body fails `Body.Read` with `ErrBodyTooLarge`. Streamed bodies hold only the 256 KiB window in memory. |
| `MaxConns` | 0 | Concurrent connection cap; 0 is unlimited. A connection past the cap is refused at accept. |
| `HeaderTimeout` | 10 s | Time to receive a complete head (Slowloris defense): the first from the connection's start, a later one from its first byte. |
| `BodyTimeout` | 60 s | Time to receive a small body, or maximum stall duration on a streamed body; see [Async handlers & streaming](#async-handlers--streaming). |
| `IdleTimeout` | 60 s | Keep-alive idle time — from the end of a response to the next request's first byte — before the connection closes. |
| `WriteTimeout` | 30 s | Response write deadline: a stall with no bytes sent for this long closes the connection. Progress pushes it back, so a slow but steady client receives a reply of any length; not the idle period. |
| `Pollers` | uio default | Event loop count; `0` uses uio's adaptive default. |
| `ReusePort` | off | Sets `SO_REUSEPORT` on listeners so each event loop accepts on its own socket; recommended under multi-core connection churn. |
| `AllowHalfOpen` | off | Allows responding after the peer half-closes its write side. |
| `ReadBufferSize` | uio default (4 KiB) | Bytes per socket read (e.g. `32 << 10` for TLS workloads). |
| `MaxOutboundBuffered` | unlimited (`0`) | Per-connection outbound queue cap in bytes. |
| `ConnectDial` | nil | Enables `CONNECT` tunneling by dialing the requested authority; nil answers 501. |
| `ConnectTimeout` | off (`0`) | Bounds the `CONNECT` target dial when positive. |
| `ConnectIdleTimeout` | 5 m | Closes a `CONNECT` tunnel idle this long in either direction; negative disables the watchdog. |

The request-target is limited to 8 KiB (longer is answered 414). Timeouts accept
a negative value to disable them. The underlying transport is still reachable
through `Server.Events()` for advanced hooks or custom layers; ordinary serving
needs only `Options`, `Serve`, and `Listen`.

## Routing (`ServeMux`)

`NewServeMux` provides a lock-free, zero-allocation router following Go 1.22+
pattern syntax:

```go
mux := uhttp.NewServeMux()
mux.HandleFunc("GET /{$}", func(w uhttp.ResponseWriter, r *uhttp.Request) {
	_, _ = w.WriteString("home\n")
})
mux.HandleFunc("GET /users/{id}", func(w uhttp.ResponseWriter, r *uhttp.Request) {
	_, _ = w.WriteString("user " + r.PathValue("id") + "\n")
})
mux.HandleFunc("GET /static/{path...}", func(w uhttp.ResponseWriter, r *uhttp.Request) {
	_, _ = w.Write(r.PathValueBytes("path"))
})
mux.NotFound = uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
	w.WriteHeader(uhttp.StatusNotFound)
})

srv := uhttp.NewServer(uhttp.Options{Handler: mux})
```

- **Patterns**: optional method prefix (`GET` matches `HEAD` unless `HEAD` is
  registered separately), static paths (O(1) flat lookup), single-segment
  wildcards (`{id}`), catch-all wildcards (`{path...}`), subtree prefixes
  (`/files/`), and exact-end anchors (`/{$}`). Pattern segments and incoming
  paths are percent-unescaped segment by segment (`%2F` stays within its
  segment per RFC 3986 §2.2). Invalid or conflicting patterns panic on
  registration.
- **Zero-copy parameters**: `r.PathValue(name)` and `r.PathValueBytes(name)`
  return percent-unescaped values aliasing the request's pooled head buffer for
  the duration of the handler call (copy if retained).
- **Redirects & fallbacks**: non-canonical paths (`//`, `/.`, `/..`, `%2e`,
  `%2e%2e`) and missing trailing slashes on subtrees redirect automatically
  (`301` for `GET`/`HEAD`, `307` for other methods, preserving query strings).
  `OPTIONS *` defaults to `200 OK` (and may be overridden by registering
  `"OPTIONS *"`), while unmatched routes invoke `NotFound` (default
  `404`) or `MethodNotAllowed` after setting `Allow` (default `405`).
- **Helpers & request accessors**: `StripPrefix`, `Error`, `Redirect`, and
  `SetCookie` mirror `net/http`'s convenience helpers. On
  `Request`, `Query` / `QueryValue`, `Cookies` / `Cookie`, `BasicAuth`, `TLS`,
  and `Context` / `WithContext` / `SetContext` provide stdlib-compatible
  accessors without forcing per-request map allocations on the hot path.
- **Response trailers & automatic Content-Length**: Small unflushed responses
  (≤ 4 KiB) automatically infer `Content-Length` instead of chunking (matching
  `net/http`). For HTTP/1.1 chunked responses, pre-declare trailers with
  `w.Header().Set("Trailer", ...)` or add dynamic trailers via
  `w.Header().Set(uhttp.TrailerPrefix+"X-Key", val)`.

## Behind `net/http`

`AdaptHandler` converts any `net/http.Handler` — a `http.ServeMux`, an existing
framework — into a native `Handler`:

```go
mux := http.NewServeMux()
mux.HandleFunc("/hello", func(w http.ResponseWriter, r *http.Request) {
	fmt.Fprintf(w, "hi %s", r.URL.Query().Get("name"))
})

srv := uhttp.NewServer(uhttp.Options{Handler: uhttp.AdaptHandler(mux)})
log.Fatal(srv.Serve("tcp://:8080"))
```

The adapter rebuilds a `net/http.Request` (including `r.TLS` and chunked
`r.Trailer`) and adapts the `ResponseWriter`, supporting `http.Flusher`,
`http.ResponseController` (`Flush`, `EnableFullDuplex`, `SetReadDeadline`,
`SetWriteDeadline` with automatic reset across keep-alive), and `io.ReaderFrom` → `SendFile` fast paths
(`http.FileServer` / `http.ServeContent`). Because it allocates per request
(header map, URL, string copies), prefer a native `Handler` for hot routes. For
an absolute-form target the request authority comes from the URI, not the `Host`
field (RFC 9112 §3.3).

## Async handlers & streaming

Every handler runs asynchronously off the connection's turn on a `uio.Executor`
so it may perform blocking I/O freely without stalling the event loop. When
`Options.Executor` is nil, `uhttp` uses a shared `uio.NewExecutor(0)` (uio's
sharded worker pool, where a stable per-connection `ShardKey` keeps one
connection's handlers on one CPU). Pass a custom `Executor` to isolate or tune
scheduling:

```go
srv := uhttp.NewServer(uhttp.Options{
	Executor: uio.NewExecutor(0), // optional: override the default shared pool
	Handler: uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		body, _ := io.ReadAll(r.Body) // streamed from the turn, backpressured
		_, _ = w.Write(body)
	}),
})
```

Responses always stay in request order per connection (HTTP/1.1 requires it).

**Request bodies.** A body larger than 256 KiB, and any chunked body, is
dispatched with the head and streams to the handler as it arrives, through a
256 KiB window: when the window fills, the connection's reads pause and TCP flow
control slows the sender, and they resume once the handler has read half of it.
An upload therefore holds the window and one socket read buffer, whatever its
size. Over a layered connection — TLS included — the stack stops pulling at
`DefaultDeliverBound` (64 KiB) while the handler is paused, so the bound holds
there too: the window plus a few delivery bounds, not `MaxBodyBytes`. A smaller
sized body arrives whole before dispatch, so a slow client never holds an
executor worker for it. With `Expect: 100-continue` the handler is dispatched
with the head too, and the `100 Continue` interim goes out on its first body
read, so it can reject (401/413/417) before the client transmits the body. A
chunked body's framing is decoded on the turn; its trailers are readable once
the body ends, and malformed framing or an oversize body fails the handler's
`Body` read.

`BodyTimeout` bounds a streamed body's stalls rather than its total time: the
clock restarts whenever bytes arrive and stops while the window is full, when the
handler, not the client, is behind. When it fires, `Body.Read` returns
`ErrBodyTimeout` once the bytes already received are read; the handler may still
answer (a 408, say), and the connection closes after it returns, since the body
was not read whole.

**Responses.** `Write`, `WriteString`, `WriteShared` and `SendFile` wait while
more than 1 MiB of a response — or the `MaxOutboundBuffered` set on `Events()`,
when that is smaller — is queued on the connection, so a client that reads
slowly paces the handler instead of the response piling up in memory. The wait
ends with an error when the connection closes — which is also how `WriteTimeout`
cuts a client that stopped reading.

For a large upload, `Request.ReceiveFile` / `Request.SpliceTo` stream the body
into a file or another writer as it arrives — memory stays bounded by the 256 KiB
stream window regardless of file size (raise `Options.MaxBodyBytes` above the
8 MiB default when accepting larger uploads). They claim the body once — a second
call, or a read after one, finds it spent — and keep-alive continues afterwards
as for any request. The bytes pass through memory; there is no `splice(2)` on
this path:

```go
mux.HandleFunc("POST /upload", func(w uhttp.ResponseWriter, r *uhttp.Request) {
	f, err := os.CreateTemp("", "upload-*")
	if err != nil {
		w.WriteHeader(uhttp.StatusInternalError)
		return
	}
	defer f.Close()

	n, err := r.ReceiveFile(f) // streams through the 256 KiB window; supports Content-Length and chunked
	if err != nil {
		_ = os.Remove(f.Name())
		switch {
		case errors.Is(err, uhttp.ErrBodyTooLarge):
			w.WriteHeader(uhttp.StatusContentTooLarge)
		case errors.Is(err, uhttp.ErrBodyTimeout):
			w.WriteHeader(uhttp.StatusRequestTimeout)
		default:
			w.WriteHeader(uhttp.StatusBadRequest)
		}
		return
	}
	w.Header().Set("Content-Type", "text/plain")
	_, _ = fmt.Fprintf(w, "saved %d bytes\n", n)
})
```

### Deferred completion (`Defer` / `Deferred.AfterFunc` / `After` / `IsDeferred` / `OnDefer`)

When a handler dispatches asynchronous work (such as a non-blocking RPC call or
a timer) and does not want to hold an executor worker goroutine while waiting,
call `uhttp.Defer(w)` to detach request completion from `ServeHTTP`:

```go
mux.HandleFunc("GET /proxy", func(w uhttp.ResponseWriter, r *uhttp.Request) {
	d, err := uhttp.Defer(w)
	if err != nil {
		// Pipelined batch or non-deferrable writer: fall back synchronously.
		writeSync(w, r)
		return
	}
	startAsyncCall(r.Context(), func(res []byte) {
		defer d.Complete()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(res)
	})
})
```

For timer-driven delays, timeouts, or rate-shaping holds, call
`d.AfterFunc(delay, fn)` instead of `time.AfterFunc`: it schedules `fn` onto the
server's sharded executor via an inline timing-wheel entry without spawning a
goroutine or allocating a timer node, guarantees `fn` never runs before
`ServeHTTP` unwinds its middleware stack, and cancels automatically if
`d.Complete()` runs early or `ServeHTTP` panics:

```go
mux.HandleFunc("GET /delay", func(w uhttp.ResponseWriter, r *uhttp.Request) {
	d, err := uhttp.Defer(w)
	if err != nil {
		time.Sleep(10 * time.Millisecond)
		_, _ = w.WriteString("ok")
		return
	}
	d.AfterFunc(10*time.Millisecond, func() {
		defer d.Complete()
		_, _ = w.WriteString("ok")
	})
})
```

**Ownership & middleware contract:**

- **Always call `d.Complete()`.** Once `Defer(w)` returns a nil error, the
  caller **must** invoke `d.Complete()` on every exit path — including error
  paths, client disconnect (`r.Context().Done()`), `Hijack`, and
  `SwitchProtocols`. `uhttp` never auto-completes a deferred request; omitting
  `Complete()` leaves the connection's in-flight request state held until forced
  close. Duplicate or stale calls are safe no-ops.
- **No premature pool recycling.** Until `d.Complete()` runs, `w`, `r`, their
  pooled buffers, and any middleware resources registered via `After` / `OnDefer`
  stay owned by the caller and are not returned to pools. Only one goroutine may
  write to `w` at a time.
- **Writing `Defer`-aware middleware.** Built-in `uhttp.StripPrefix` and all
  built-in `uhttp/middleware` layers (`Logger`, `Compress`, `RequestID`,
  `Timeout`, `Recover`) automatically preserve state until `d.Complete()`.
  For custom middleware, use `uhttp.After(w, fn)` — it runs `fn(true)`
  immediately on non-deferred requests and defers `fn` until `d.Complete()`
  (or panic teardown with `completed=false`) when `Defer(w)` was called:

```go
// Normal-completion work (e.g. access logging): call After right after next.ServeHTTP.
func AccessLog(next uhttp.Handler) uhttp.Handler {
	return uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		uhttp.After(w, func(completed bool) {
			if completed {
				slog.Info("access", "path", string(r.URI.Path), "status", w.Status(), "cost", time.Since(start))
			}
		})
	})
}

// Cleanup that must run even on panic (e.g. tracing span): use defer uhttp.After.
func Tracing(next uhttp.Handler) uhttp.Handler {
	return uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		prev := r.Context()
		ctx, span := tracer.Start(prev, r.Method)
		r.SetContext(ctx)
		defer uhttp.After(w, func(completed bool) {
			if completed {
				span.SetAttributes(attribute.Int("http.status", w.Status()))
				r.SetContext(prev)
			}
			span.End()
		})
		next.ServeHTTP(w, r)
	})
}
```

For zero-allocation hot-path or pooled `ResponseWriter` wrappers (which must
implement `Unwrap() uhttp.ResponseWriter`), guard `uhttp.OnDefer` with
`uhttp.IsDeferred` so non-deferred requests allocate nothing, and retire pooled
wrappers to GC instead of returning them to `sync.Pool` when `done` is `false`:

```go
func ZeroAllocMiddleware(next uhttp.Handler) uhttp.Handler {
	return uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		ww := acquireWrapper(w) // implements Unwrap() uhttp.ResponseWriter
		completed := false
		defer func() {
			if uhttp.IsDeferred(ww) && uhttp.OnDefer(ww, func(done bool) {
				if !done {
					// Panic after Defer: retire pooled wrapper to GC.
					return
				}
				ww.finish(true)
				releaseWrapper(ww)
			}) {
				return
			}
			ww.finish(completed)
			releaseWrapper(ww)
		}()
		next.ServeHTTP(ww, r)
		completed = true
	})
}
```

Hooks registered via `After` / `OnDefer` run in registration order (innermost
middleware to outermost) immediately before response finalization. `Defer(w)`
returns `ErrUnsupported` inside a pipelined batch, after `Hijack` or
`SwitchProtocols`, during `OnDefer` finalization, if `Defer` was already called,
or when `w` does not unwrap to a server `ResponseWriter`.

## Zero-copy responses

`ResponseWriter` writes without copying where the platform allows:

```go
f, _ := os.Open("big.bin")
defer f.Close()
fi, _ := f.Stat()
w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
_, _ = w.SendFile(f, 0, fi.Size()) // sendfile(2) on a plain socket
```

`SendFile` sends a file region, `WriteShared` writes a shared read-only
`uio.SharedBuffer`, and small writes coalesce into a single zero-copy outbound
write. On a plain native socket `SendFile` queues the region as a duplicate of
the file descriptor, not memory. On a TLS/layered connection or on the portable
stdio backend (Windows included), `SendFile` streams the file lazily in bounded
pieces while waiting for queue room so large files never balloon memory.
These zero-copy paths need `Content-Length` or close-delimited framing:
they refuse a chunked response with `ErrUnsupported`, because a zero-copy send
cannot be chunk-framed — set `Content-Length` for a file. A write past the
declared `Content-Length` is refused, so excess bytes never desync an
intermediary.

## Streaming multipart uploads

`Request.MultipartStream` (and the transport-agnostic `NewMultipartStream`)
consumes `multipart/form-data` / `multipart/mixed` uploads in a single pass
over `iter.Seq2` without buffering files to memory or temporary disk (raise
`Options.MaxBodyBytes` above its 8 MiB default for large uploads):

```go
ms, err := r.MultipartStream(uhttp.MultipartLimits{
	MaxFiles:     10,
	MaxFileBytes: 100 << 20,
})
if err != nil {
	w.WriteHeader(uhttp.StatusBadRequest)
	return
}
for file, err := range ms.Files() {
	if err != nil {
		switch {
		case errors.Is(err, uhttp.ErrBodyTooLarge), errors.Is(err, uhttp.ErrFileTooLarge):
			w.WriteHeader(uhttp.StatusContentTooLarge)
		case errors.Is(err, uhttp.ErrBodyTimeout):
			w.WriteHeader(uhttp.StatusRequestTimeout)
		default:
			w.WriteHeader(uhttp.StatusBadRequest)
		}
		return
	}
	// file streams straight from Request.Body; ms.Fields() holds every text
	// field seen before it.
	if err := uploadToStorage(r.Context(), ms.Fields().Get("dir"), file); err != nil {
		w.WriteHeader(uhttp.StatusInternalError)
		return
	}
}
// After Files completes without error, ms.Fields() also includes trailing fields.
```

Each yielded `*FilePart` is valid only for its loop iteration; continuing to
the next iteration drains any unread remainder under `MaxFileBytes`, while an
early `break`, `return`, panic, or limit error stops immediately without
draining unread bytes from the wire.

## WebSocket and protocol handoff

[uws](../uws) upgrades directly from a `uhttp` handler via `Server.UpgradeUHTTP`
and drives the WebSocket connection from uhttp's own event loops — no second
poller, no goroutine per connection, and no re-parsing of raw wire bytes:

```go
ws := uws.NewServer(uws.Options{Handler: echo{}}) // no Serve needed for handoffs

srv := uhttp.NewServer(uhttp.Options{
	Handler: uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		if r.Upgrade && strings.EqualFold(r.UpgradeProtocol, "websocket") {
			// Validates directly against the post-middleware *uhttp.Request
			// before Hijack(), carries w.Header() into 101, and delivers
			// userdata to Handler.OnOpen.
			_, _ = ws.UpgradeUHTTP(w, r, uws.WithUpgradeUserdata(sessionMeta))
			return
		}
		_, _ = w.WriteString("plain HTTP\n")
	}),
})
```

For lower-level or custom protocol handoffs, `Hijack` takes the raw `uio.Conn`
and the server stops driving it; `SwitchProtocols` answers `101 Switching
Protocols` for an `Upgrade` request and then hands it over; `RawHead` returns
the raw request head as a zero-copy view (for example for `uws.UpgradeConn` on
non-`uhttp` TCP servers).

After a hijack, the connection's userdata becomes a `uio.Handler` driver: uhttp
routes the connection's `OnRead`, `OnTimer` and `OnClose` to it and forwards byte
counts to it as a `uio.TrafficObserver` (for heartbeat and graceful-close
progress). Any protocol that drives a `uio.Conn` this way can take over a
hijacked connection. See [examples/uhttp-ws](../examples/uhttp-ws) for HTTP and
WebSocket echo on one port.

## CONNECT tunneling

Set `ConnectDial` to enable `CONNECT` (RFC 9110 §9.3.6): uhttp dials the
requested authority, answers `200 Connection Established`, and relays the two
legs through a `ubridge.Bridge`. Both directions use `splice(2)`
when both legs allow it — plain sockets on Linux — and are copied otherwise, with
backpressure either way, so a side that stops reading cannot balloon server
memory. An idle watchdog closes a silent tunnel.

```go
srv := uhttp.NewServer(uhttp.Options{
	ConnectDial: func(ctx context.Context, target string) (net.Conn, error) {
		return net.Dial("tcp", target) // or dial through an upstream proxy
	},
})
```

Without `ConnectDial`, `CONNECT` is answered 501; a failed dial 502; a malformed
authority (no port, or userinfo) or a `CONNECT` carrying a body 400. The
connection is hijacked for the tunnel's lifetime — no keep-alive afterwards.

## Middleware

The companion package `github.com/urpc/uio/uhttp/middleware` provides composable
HTTP/1.1 middleware built over `uhttp.Handler` without adding external
dependencies or modifying the transport:

- `Chain` — composes `Middleware` outermost-first.
- `Recover` / `RecoverWith` — panic recovery (optional stack capture and hook).
- `Logger` / `LoggerWith` — pooled access logging with `Skip` support.
- `Compress` / `CompressWith` — pooled gzip compression with minimum-size
  buffering, `Accept-Encoding` q-value negotiation, MIME exclusions, and
  zero-copy passthrough for small/excluded `SendFile` and excluded/bypassed `WriteShared`.
- `CORS` / `CORSWith` — precompiled Fetch/CORS origin and preflight handling.
- `RequestID` / `RequestIDWith` / `GetRequestID` — incoming validation,
  lock-free ID generation, and context propagation via `Request.SetContext`.
- `Timeout` — cooperative `context.WithTimeout` deadline with automatic `504`
  fallback when the handler returns uncommitted after expiry.

All built-in middlewares are `uhttp.Defer`-aware via `uhttp.IsDeferred` /
`uhttp.OnDefer`: `Logger` and `Compress` defer finalization and pool recycling
until `Deferred.Complete()` (retiring wrappers to GC if `ServeHTTP` panics after
`Defer`), `RequestID` and `Timeout` keep their context active until completion
(in deferred mode `Timeout` does not automatically write `504` — the async
caller observes `r.Context().Done()` and writes any timeout reply), and
`Recover` aborts cleanly via `uhttp.ErrAbortHandler` if a handler panics after
calling `Defer`. Note: a custom `RecoverWith.OnPanic` callback must check
`uhttp.IsDeferred(w)` and avoid reading or writing `w`/`r` when true, because a
goroutine spawned prior to the panic may already own them.

```go
h := middleware.Chain(
	mux,
	middleware.RequestID(),
	middleware.Logger(nil),
	middleware.Recover(),
	middleware.Timeout(5*time.Second),
	middleware.CORS(),
	middleware.Compress(),
)
srv := uhttp.NewServer(uhttp.Options{Handler: h})
```

## JSON (`uhttp/ujson`)

The companion package `github.com/urpc/uio/uhttp/ujson` provides symmetric HTTP
JSON request decoding (`ujson.Read`), transactional response serialization with
exact `Content-Length` framing (`ujson.Write`), and a pooled pointer-free
dynamic JSON document tree (`ujson.Doc` / `ujson.Acquire` / `ujson.Release`)
built solely on the Go standard library with zero external dependencies. See
[`uhttp/ujson/README.md`](ujson/README.md) for details.

## Request smuggling defenses

Framing is resolved strictly, and ambiguous input is rejected before the handler
runs (RFC 9112 §6):

- `Content-Length` together with `Transfer-Encoding`, disagreeing
  `Content-Length` values (repeated fields or comma-separated), and duplicate
  `Transfer-Encoding` fields → 400.
- `Transfer-Encoding` must end in `chunked`; chunked not final → 400, an
  unsupported coding → 501.
- obs-fold continuation lines and whitespace before a field's colon → 400;
  control characters in the target or a value → 400.
- HTTP/1.1 requires exactly one non-empty `Host` → else 400.
- For streamed chunked bodies, framing/trailer violations are reported by
  `Request.Body.Read` (rather than sending an automatic 400/431 before the
  handler runs):
  - Trailer fields are validated like headers (token name, no obs-fold,
    control-free value) and framing fields such as `Content-Length` and
    `Transfer-Encoding` are forbidden in trailers → `ErrBadRequest` / `ErrSmuggling`.
  - A chunk-size line, extensions included, longer than 4 KiB → `ErrChunked`;
    a trailer section longer than `MaxHeaderBytes` → `ErrHeaderTooLarge`.
- An unknown `Expect` → 417; `Expect` on HTTP/1.0 is ignored (no 1xx to a 1.0
  client).

On the response side, a chunked reply never carries `Content-Length`, 1xx/204
carry no framing headers, `HEAD`/1xx/204/304 write no body, and handler-set
header values are stripped of CRLF and control bytes so reflected input cannot
inject a field.

## Rules of the road

- **Headers and body are borrowed.** `Request.Header`, `Request.URI`,
  `Request.RawHead` and the body alias the head buffer and inbound; on normal
  HTTP requests they are valid only for the handler call. Use `Request.Clone(ctx)`
  (or `strings.Clone` on individual values) when retaining request data beyond a
  normal handler or handing it to another goroutine.
- **Hijacked / upgraded requests are retired to GC, not recycled — mind head
  buffer pinning.** After `Hijack` / `SwitchProtocols` (including
  `uws.Server.UpgradeUHTTP`), uhttp does not recycle the request's head buffer
  back to the pool, so strings read from `r.Header.Get(...)`, `r.PathValue(...)`,
  or `r.QueryValue(...)` are never overwritten by later HTTP requests. However,
  because every parsed
  header string aliases that single head buffer (typically ~1 KiB), **storing
  even one uncloned header string on a long-lived WebSocket or tunnel session
  pins the entire ~1 KiB head buffer in memory for the connection's lifetime**
  (e.g., ~100 MiB across 100k connections). Always `strings.Clone` individual
  fields you retain long-term — or call `r.Clone(ctx)` if you need a compact
  detached copy of the whole request.
- **The Request and ResponseWriter are reused on normal HTTP requests.** They
  serve the connection's next request and, once it closes, another connection.
  Keep neither past a normal handler call.
- **Handlers may block freely.** Every handler runs off the connection turn on
  the server's `Executor`, so database queries, upstream RPCs, and slow body
  streaming never block the event loop. An unrecovered panic inside a handler
  is caught per request, logged with a stack trace, and closes that connection
  without crashing the process; panicking with `ErrAbortHandler` (identical to
  `net/http.ErrAbortHandler`) aborts the connection silently.
- **Accepted is not delivered.** A nil error from `Write` / `WriteString` means
  the bytes were queued in order, not that the peer has them.
- **Connection userdata belongs to uhttp.** Do not call `Conn.SetUserdata` from
  an HTTP handler; it belongs to `uhttp` until `Hijack` or `SwitchProtocols`
  hands the connection over to another driver.
- **Closing.** `Server.Close` stops at once; `Server.Shutdown(ctx)` invokes any
  hooks registered via `Server.RegisterOnShutdown`, stops accepting, closes idle
  connections, lets in-flight requests finish, and force-closes the rest when
  ctx is done. A server cannot be restarted.

`Server.Stats()` returns a zero-allocation snapshot — active connections,
request and response totals, bytes read and written, protocol errors, rejections
and timeouts.

The [API reference](https://pkg.go.dev/github.com/urpc/uio/uhttp) documents every
type and method.

## License

[Apache License 2.0](https://github.com/urpc/uio/blob/main/LICENSE).
