# blockio

Package `blockio` adapts any stream `uio.Conn` to standard blocking `net.Conn`
and `io.Writer` semantics while keeping the `uio` kernel 100% non-blocking.

`blockio` is an ordinary `uio.Handler` consumer built solely on `uio`'s
existing delivery, read-pause (`internal/readcontrol`), and write-progress
(`internal/writecontrol`) contracts. Blocking calls park only the calling
goroutine; connection turns never block.

Because it depends only on those contracts, `blockio` works uniformly over
every stream transport in `uio`:

- plain TCP and Unix domain sockets (`native` epoll/kqueue and `-tags stdio`)
- protocol layer stacks (`utls`, `ukcp`, custom `uio.Layer`)
- multiplexed virtual streams (`umux.Stream`)
- upgraded/hijacked HTTP connections (`uhttp` `SwitchProtocols` / `Hijack`)

Datagram connections (raw UDP) and custom connections without stream flow
control report `uio.ErrUnsupported`.

---

## When to use `blockio`

- **Use `Conn`** when integrating with standard-library or third-party code
  that expects `net.Conn` (`net/http`, `bufio`, `gRPC`, `drpc`, `database/sql`
  drivers, or blocking protocol handshakes).
- **Use `Writer`** when reads stay zero-goroutine in `OnRead` callbacks while
  worker goroutines write large replies or multiplexed RPC frames
  (`Write` / `WriteOwnedContext`) with automatic backpressure instead of
  handling `uio.ErrOutboundOverflow` manually.
- **Use `Conn.Detach`** when a connection needs a blocking handshake followed
  by a high-throughput non-blocking relay (e.g. `ubridge.Bridge` with Linux
  `splice(2)`).
- **Stay on `uio.Handler`** for high-fanout, low-memory workloads where a
  goroutine per connection is undesired.

---

## Quick start

### Blocking server (`Handler`) & client (`Dial`)

```go
ev := &uio.Events{
	Handler: &blockio.Handler{
		Accept: func(c *blockio.Conn) {
			defer c.Close()
			sc := bufio.NewScanner(c)
			for sc.Scan() {
				_, _ = fmt.Fprintf(c, "echo: %s\n", sc.Text())
			}
		},
	},
}
go ev.Serve(":9527")

// Dial through any Events running blockio.Handler (works with uio.WithLayers too):
c, err := blockio.Dial(ctx, ev, "tcp://127.0.0.1:9527")
```

### Standard `net/http.Client` over `uio`

```go
client := &http.Client{
	Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return blockio.Dial(ctx, cliEv, network+"://"+addr)
		},
	},
}
```

### Taking over an existing stream (`Wrap`)

`Wrap` installs `blockio` on an existing stream `uio.Conn` (such as an opened
`umux.Stream` or a `uhttp` upgraded connection whose host forwards callbacks to
`raw.Userdata().(uio.Handler)`):

```go
raw, err := w.SwitchProtocols("chat")
if err != nil {
	return
}
c, err := blockio.Wrap(raw)
if err != nil {
	_ = raw.Close()
	return
}
go handleBlockingChat(c)
```

### Callback read + blocking write (`Writer`)

```go
ev := &uio.Events{
	Handler: uio.FuncHandler{
		Open: func(c uio.Conn) {
			w, err := blockio.NewWriter(c)
			if err == nil {
				c.SetUserdata(w)
			}
		},
		Read: func(c uio.Conn) error {
			req := parseRequest(c) // non-blocking on turn
			w := c.Userdata().(*blockio.Writer)
			go handleAndReply(w, req) // w.Write blocks on backpressure
			return nil
		},
		Close: func(c uio.Conn, err error) {
			if w, ok := c.Userdata().(*blockio.Writer); ok {
				w.Release(err) // unblocks pending/future writes
			}
		},
	},
}
```

### Blocking handshake → zero-copy relay (`Detach`)

```go
raw, buffered, err := c.Detach()
if err != nil {
	return
}
if len(buffered) > 0 {
	_, _ = upstream.Write(buffered) // bytes already pulled ahead of Detach
}
raw.SetUserdata(bridge)
_ = bridge.Pair(raw, upstream)
```

See [`examples/blocking`](../examples/blocking) for a complete runnable demo
combining `utls`, `blockio`, and `ubridge`.

---

## Semantics & contracts

| Property | Behavior |
|---|---|
| Inbound window | Fixed `256 KiB` in pooled `64 KiB` blocks; pauses delivery when full, resumes at `≤128 KiB`, retains `0` blocks when idle |
| Outbound window | `Write` uses a `512 KiB` soft window (adapting to smaller `Events.MaxOutboundBuffered` and `umux` 0-window); `Conn.WriteOwnedContext` and `Writer.WriteOwnedContext` submit one `*uio.Buffer` atomically without copying, honor per-caller `ctx` independently, always consume buffer ownership, and fail fast with `uio.ErrOutboundOverflow` if `buf.Len()` exceeds the transport's static limit (`Events.MaxOutboundBuffered` / `umux` `WindowSize`). Do not mix concurrent multi-chunk `Write` with `WriteOwnedContext` on one `Conn`/`Writer` when frame continuity matters |
| `Set*Deadline` | Follows `net.Conn`: expiry unblocks pending/future `Read` or `Write` with `os.ErrDeadlineExceeded` **without closing the connection** |
| `CloseWrite` | Shuts down the local write half; set `uio.Events.AllowHalfOpen = true` if peers continue writing after `io.EOF` |
| `ReadFrom` | Regular `*os.File` / `*io.LimitedReader` fast-paths through `uio.SendFile` (`sendfile(2)` on plain native streams) and falls back to chunked `Write` on TLS / `umux` / `stdio` / small limits |
| `ErrOnTurn` | Calling blocking methods (`Read`, `Write`, `WriteOwnedContext`, `ReadFrom`, `Detach`, `Writer.Write`, `Writer.WriteOwnedContext`) on the connection's own turn fails immediately with `blockio.ErrOnTurn` |

---

## Common pitfalls

| Pitfall | Symptom | Fix |
|---|---|---|
| Calling `c.Read`/`c.Write`/`w.Write` inside `OnRead` or `OnOpen` | Returns `blockio.ErrOnTurn` | Dispatch blocking work to a goroutine (`Handler.Accept` does this for you) |
| Forgetting `w.Release(err)` in `OnClose` | Blocked `Writer.Write` waits until write deadline | Always call `w.Release(err)` from `OnClose` |
| Calling `CloseWrite()` without `Events.AllowHalfOpen = true` | Peer closes whole connection on `EOF` | Set `AllowHalfOpen: true` on `uio.Events` when half-open streams are required |
| Wrapping a raw UDP connection | `Wrap` / `NewWriter` returns `uio.ErrUnsupported` | Keep datagrams on callbacks, or stack a stream `PacketLayer` (`ukcp`) first |
| Calling `c.Close()` after `c.Detach()` expecting `raw` to close | Returns `net.ErrClosed`; `raw` stays open | After `Detach()`, the next consumer owns `raw`'s lifecycle |
