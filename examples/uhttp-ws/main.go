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

// Command uhttp-ws serves HTTP/1.1 and WebSocket on one port: uhttp owns the
// listener and the request loop, and hands a WebSocket upgrade to uws, which
// then drives that connection from uhttp's own event loops (no second poller,
// no goroutine per connection).
//
//	CLIENT ──GET /──▶ uhttp ──▶ "hello"            (plain HTTP)
//	CLIENT ──GET /ws Upgrade: websocket──▶ uhttp
//	         └─ Hijack ─▶ uws.UpgradeConn ─▶ 101 ─▶ WebSocket echo
//
// Try it:
//
//	curl http://localhost:8080/
//	websocat ws://localhost:8080/ws      # or any RFC 6455 client
package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/urpc/uio/uhttp"
	"github.com/urpc/uio/uws"
)

// wsEcho echoes every WebSocket message back to its sender.
type wsEcho struct{}

func (wsEcho) OnOpen(c *uws.Conn)                 { fmt.Println("ws open:", c.RemoteAddr()) }
func (wsEcho) OnMessage(c *uws.Conn, m uws.Message) { _ = c.Send(m.Type(), m.Bytes()) }
func (wsEcho) OnClose(c *uws.Conn, _ uws.CloseEvent) { fmt.Println("ws close:", c.RemoteAddr()) }

func main() {
	addr := flag.String("addr", ":8080", "listen address (HTTP + WebSocket)")
	flag.Parse()

	// The WebSocket engine. UpgradeConn resolves its configuration on demand and
	// drives each connection on uhttp's loops below, so no Serve of its own is
	// needed.
	ws := uws.NewServer(uws.Options{Handler: wsEcho{}})

	h := uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		if r.Upgrade && strings.EqualFold(r.UpgradeProtocol, "websocket") {
			// Take the raw connection from uhttp, then let uws complete the
			// handshake and drive it. On failure UpgradeConn has already
			// answered and closed the connection.
			conn, err := w.Hijack()
			if err != nil {
				return
			}
			_, _ = ws.UpgradeConn(conn, r.RawHead())
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.WriteString("hello from uhttp; WebSocket echo at /ws\n")
	})

	srv := uhttp.NewServer(uhttp.Options{Handler: h})

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() { <-sig; _ = srv.Close(); _ = ws.Close(nil) }()

	fmt.Printf("uhttp-ws listening on %s (HTTP / + WebSocket /ws)\n", *addr)
	if err := srv.Serve("tcp://" + *addr); err != nil {
		fmt.Println("server exited:", err)
		os.Exit(1)
	}
	_ = srv.Wait()
}
