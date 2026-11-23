<p align="center">
  <img src="assets/banner.svg" alt="uhttp: HTTP/1.1 for Go, on uio" width="100%">
</p>

<p align="center">
  <a href="https://pkg.go.dev/github.com/urpc/uio/uhttp"><img src="https://pkg.go.dev/badge/github.com/urpc/uio/uhttp.svg" alt="Go Reference"></a>
  <a href="https://github.com/urpc/uio/blob/main/LICENSE"><img src="https://img.shields.io/badge/license-Apache%202.0-blue.svg" alt="License"></a>
</p>

**uhttp** is a production HTTP/1.1 server for Go, built as a `uio.Handler` on the
[uio](https://github.com/urpc/uio) event engine. The request parser, the message
framing and your handler all run in the connection's own turn on a shared worker
pool, so a connection costs no goroutine of its own on the fast path, and the
headers reach you straight from the read buffer without a copy.

## Highlights

- **Standards first.** RFC 9110 / 9112 message framing with request-smuggling
  defenses, `Host` validation, `Expect: 100-continue` and 417, `Upgrade` / 101
  switching, `CONNECT` tunneling, `HEAD` and 1xx/204/304 body suppression, and
  chunked bodies with trailers.
- **Zero-alloc fast path.** Header keys and values alias the head buffer; the
  head and response buffers are pooled and reused across keep-alive requests;
  the `Date` header is cached per second; the response head and the first body
  write leave as one `writev`.
- **Zero-copy I/O.** `SendFile` (`sendfile(2)` on a plain socket), `WriteShared`
  and `Writev` on the way out; `ReceiveFile` / `SpliceTo` receive a request body
  with `splice(2)` on the way in.
- **Two handler forms.** A native zero-allocation `Handler` for the fast path;
  `AdaptHandler` converts a `net/http.Handler` to reuse the existing ecosystem.
- **Async dispatch.** An optional `Executor` runs a handler off the turn so it
  may block, streaming the request body to it through a bounded, backpressured
  window and sending `100 Continue` lazily on the first body read.
- **Protocol handoff.** `Hijack`, `SwitchProtocols` and `RawHead` hand a
  connection to another protocol — [uws](../uws) takes a WebSocket upgrade with
  `UpgradeConn` and drives it from uhttp's own loops. `CONNECT` relays a tunnel.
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
3. **Dispatch.** A complete request runs the handler — inline on the connection's
   turn by default, or as a task on the `Executor` when one is set. The handler
   reads `Request.Body` and writes the response through `ResponseWriter`.
4. **Frame the reply.** The status line and headers are serialized once; the
   body is framed by `Content-Length`, chunked, or close-delimited as
   appropriate, and the head leaves with the first body write. `HEAD` and
   1xx/204/304 suppress the body.
5. **Keep-alive or close.** Any unread body is drained, the buffers are reused,
   and the connection waits for the next request under the idle timeout — or
   closes. An error reply half-closes and lingers so the peer reads it whole.
   A closed connection's state, buffers included, serves the next connection.

## Configuration

`Options` holds every setting; the zero value means the defaults. Options are
read when the server starts.

| Field | Default | What it does |
| --- | --- | --- |
| `Handler` | nil | The request handler. nil answers 404. Convert a `net/http.Handler` with `AdaptHandler`. |
| `Executor` | nil | Runs each handler as a task off the turn (async), streaming the body with backpressure; nil runs handlers inline. Use `uio.NewExecutor`. |
| `MaxHeaderBytes` | 64 KiB | Head section cap (request line + headers), and the cap on a chunked body's trailer section; larger is answered 431. |
| `MaxHeaderCount` | 100 | Header field count cap; more is answered 431. |
| `MaxBodyBytes` | 8 MiB | Request body cap; a larger declared or chunked body is answered 413. |
| `MaxConns` | 0 | Concurrent connection cap; 0 is unlimited. A connection past the cap is refused at accept. |
| `HeaderTimeout` | 10 s | Time to receive a complete head (Slowloris defense). |
| `BodyTimeout` | 60 s | Time to receive the request body. |
| `IdleTimeout` | 60 s | Keep-alive idle time before the connection closes. |
| `WriteTimeout` | 30 s | Response write deadline; bounds flushing a reply, not the idle period. |
| `AllowHalfOpen` | off | Allows responding after the peer half-closes its write side. |
| `ReadBufferSize` | uio default (4 KiB) | Bytes per socket read. |
| `ConnectDial` | nil | Enables `CONNECT` tunneling by dialing the requested authority; nil answers 501. |
| `ConnectTimeout` | 30 s | Bounds the `CONNECT` target dial. |
| `ConnectIdleTimeout` | 5 m | Closes a `CONNECT` tunnel idle this long in either direction; negative disables the watchdog. |

The request-target is limited to 8 KiB (longer is answered 414). Timeouts accept
a negative value to disable them. The underlying transport is reached through
`Server.Events()` for advanced tuning (`Pollers`, `Executor`, layers); ordinary
serving needs only `Serve` / `Listen`.

Under connection churn on a multi-core host, set `srv.Events().ReusePort = true`
before `Serve`. Each event loop then accepts on a listening socket of its own;
one shared listener accepts every connection on a single goroutine, which caps
the rate new connections are taken at however many cores serve them.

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

The adapter rebuilds a `net/http.Request` and adapts the `ResponseWriter`, so it
allocates per request (header map, URL, string copies). It is the compatibility
path; prefer a native `Handler` for hot routes. For an absolute-form target
the request authority comes from the URI, not the `Host` field (RFC 9112 §3.3).

## Async handlers

By default a handler runs inline on the connection's turn — the zero-alloc fast
path, which buffers a bounded body whole before dispatch. Set `Executor` to run
each handler as a task off the turn instead, so it may block and a large body
streams to it:

```go
srv := uhttp.NewServer(uhttp.Options{
	Executor: uio.NewExecutor(0), // uio's elastic, affinity-aware scheduler
	Handler: uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		body, _ := io.ReadAll(r.Body) // streamed from the turn, backpressured
		_, _ = w.Write(body)
	}),
})
```

`Executor` is any `uio.Executor`; `uio.NewExecutor` provides uio's own sharded
worker pool (a stable per-connection ShardKey keeps one connection's handlers on
one CPU). A nil Executor — the default — runs handlers inline. The turn streams
the request body into a bounded window; when the window fills, the socket read is
held and TCP flow control slows the sender, so memory stays bounded regardless of
body size — which the inline path (full-buffer, capped at `MaxBodyBytes`) cannot
do for a large upload. Responses stay in request order per connection, inline or
async (HTTP/1.1 requires it). With `Expect: 100-continue`, the `100 Continue`
interim is sent lazily on the handler's first body read, so a handler can reject
(401/413/417) before the client transmits the body. Chunked requests stay inline.

For a large upload, `Request.ReceiveFile` / `Request.SpliceTo` receive the body
zero-copy (`splice(2)` on Linux) into a file or another writer. They must be
called from an async handler before reading `Body`, take over the connection's
reads (pull mode), and close the connection after the response — keep-alive does
not apply to a spliced request.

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
`uio.SharedBuffer`, and small writes coalesce into the connection's outbound
batch. A short body formatted per request — a number, a small message — goes
into `AvailableBuffer`, which allocates nothing:

```go
_, _ = w.Write(strconv.AppendInt(w.AvailableBuffer(), sum, 10))
```
 These zero-copy paths need `Content-Length` or close-delimited framing:
they refuse a chunked response with `ErrUnsupported`, because a zero-copy send
cannot be chunk-framed — set `Content-Length` for a file. A write past the
declared `Content-Length` is refused, so excess bytes never desync an
intermediary.

## WebSocket and protocol handoff

`Hijack` takes the raw `uio.Conn` and the server stops driving it;
`SwitchProtocols` answers `101 Switching Protocols` for an `Upgrade` request and
then hands it over. `RawHead` returns the raw request head as a zero-copy view,
so the next protocol re-parses it natively without a copy into `net/http`.

[uws](../uws) takes a WebSocket upgrade this way and drives the connection from
uhttp's own event loops — no second poller, no goroutine per connection:

```go
ws := uws.NewServer(uws.Options{Handler: echo{}}) // no Serve needed for handoffs

srv := uhttp.NewServer(uhttp.Options{
	Handler: uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		if r.Upgrade && strings.EqualFold(r.UpgradeProtocol, "websocket") {
			conn, err := w.Hijack()
			if err != nil {
				return
			}
			_, _ = ws.UpgradeConn(conn, r.RawHead())
			return
		}
		_, _ = w.WriteString("plain HTTP\n")
	}),
})
```

After a hijack, the connection's userdata becomes a `uio.Handler` driver: uhttp
routes the connection's `OnRead`, `OnTimer` and `OnClose` to it and forwards byte
counts to it as a `uio.TrafficObserver` (for heartbeat and graceful-close
progress). Any protocol that drives a `uio.Conn` this way can take over a
hijacked connection. See [examples/uhttp-ws](../examples/uhttp-ws) for HTTP and
WebSocket echo on one port.

## CONNECT tunneling

Set `ConnectDial` to enable `CONNECT` (RFC 9110 §9.3.6): uhttp dials the
requested authority, answers `200 Connection Established`, and relays the two
legs bidirectionally — client→target with `splice(2)`, target→client through a
backpressured writer so a client that stops reading cannot balloon server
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

## Request smuggling defenses

Framing is resolved strictly, and ambiguous input is rejected before the handler
runs (RFC 9112 §6):

- `Content-Length` together with `Transfer-Encoding`, disagreeing or duplicate
  `Content-Length`, and duplicate `Transfer-Encoding` fields → 400.
- `Transfer-Encoding` must end in `chunked`; chunked not final → 400, an
  unsupported coding → 501.
- obs-fold continuation lines and whitespace before a field's colon → 400;
  control characters in the target or a value → 400.
- HTTP/1.1 requires exactly one non-empty `Host` → else 400.
- Trailer fields are validated like headers (token name, no obs-fold,
  control-free value) and framing fields such as `Content-Length` and
  `Transfer-Encoding` are forbidden in trailers → 400.
- A chunk-size line, extensions included, longer than 4 KiB → 400; a trailer
  section longer than `MaxHeaderBytes` → 431.
- An unknown `Expect` → 417; `Expect` on HTTP/1.0 is ignored (no 1xx to a 1.0
  client).

On the response side, a chunked reply never carries `Content-Length`, 1xx/204
carry no framing headers, `HEAD`/1xx/204/304 write no body, and handler-set
header values are stripped of CRLF and control bytes so reflected input cannot
inject a field.

## Rules of the road

- **Headers and body are borrowed.** `Request.Header`, `Request.URI`,
  `Request.RawHead` and the body alias the head buffer and inbound; they are
  valid for the handler call. Copy anything you retain beyond it or hand to
  another goroutine.
- **The Request and ResponseWriter are reused.** They serve the connection's
  next request and, once it closes, another connection. Keep neither past the
  handler call except through `Defer`, a hijack or the `Executor` path.
- **A sync handler must return promptly.** It runs on the connection's turn; a
  blocking one holds up that connection. Set an `Executor` for slow I/O.
- **Accepted is not delivered.** A nil error from `Write` / `WriteString` means
  the bytes were queued in order, not that the peer has them.
- **State without locks.** The turns of one connection never overlap, so state
  kept with `Conn.SetUserdata` needs no locking from the handler.
- **Closing.** `Server.Close` stops at once; `Server.Shutdown(ctx)` stops
  accepting, closes idle connections, lets in-flight requests finish, and
  force-closes the rest when ctx is done. A server cannot be restarted.

`Server.Stats()` returns a zero-allocation snapshot — active connections,
request and response totals, bytes read and written, protocol errors, rejections
and timeouts.

The [API reference](https://pkg.go.dev/github.com/urpc/uio/uhttp) documents every
type and method.

## License

[Apache License 2.0](https://github.com/urpc/uio/blob/main/LICENSE).