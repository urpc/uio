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

package uhttp_test

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/uhttp"
	"github.com/urpc/uio/uws"
)

var upgradeTestExec = uio.NewExecutor(0)

func startServer(t *testing.T, h uhttp.Handler, opts uhttp.Options) string {
	t.Helper()
	opts.Handler = h
	srv := uhttp.NewServer(opts)
	done := make(chan error, 1)
	go func() { done <- srv.Serve() }()
	t.Cleanup(func() {
		_ = srv.Close()
		<-done
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		ln, err := srv.Listen("127.0.0.1:0")
		if err == nil {
			return ln.Addr().String()
		}
		if time.Now().After(deadline) {
			t.Fatalf("Listen: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
}

func dial(t *testing.T, addr string) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	t.Cleanup(func() { _ = c.Close() })
	return c, bufio.NewReader(c)
}

func readResp(t *testing.T, br *bufio.Reader, method string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, "http://x/", nil)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		t.Fatalf("ReadResponse: %v", err)
	}
	return resp
}

// wsEchoServer builds a uws engine for UpgradeConn handoffs. No Serve is needed:
// UpgradeConn resolves the configuration on demand and drives connections on
// uhttp's loops.
func wsEchoServer(t *testing.T) *uws.Server {
	t.Helper()
	ws := uws.NewServer(uws.Options{Handler: wsEchoHandler{}})
	t.Cleanup(func() { _ = ws.Close(nil) })
	return ws
}

type wsEchoHandler struct{}

func (wsEchoHandler) OnOpen(*uws.Conn) {}
func (wsEchoHandler) OnMessage(c *uws.Conn, m uws.Message) {
	_ = c.Send(m.Type(), m.Bytes())
}
func (wsEchoHandler) OnClose(*uws.Conn, uws.CloseEvent) {}

// wsHandoffHandler serves plain HTTP and hands WebSocket upgrades to ws.
func wsHandoffHandler(ws *uws.Server) uhttp.Handler {
	return uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		if r.Upgrade && strings.EqualFold(r.UpgradeProtocol, "websocket") {
			conn, err := w.Hijack()
			if err != nil {
				return
			}
			_, _ = ws.UpgradeConn(conn, r.RawHead())
			return
		}
		_, _ = w.WriteString("plain")
	})
}

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

func wsAcceptKey(key string) string {
	sum := sha1.Sum([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(sum[:])
}

// wsUpgrade sends a WebSocket upgrade request and reads the 101 response.
func wsUpgrade(t *testing.T, c net.Conn, br *bufio.Reader, key string) *http.Response {
	t.Helper()
	fmt.Fprintf(c, "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n", key)
	req, _ := http.NewRequest("GET", "http://x/ws", nil)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		t.Fatalf("read upgrade response: %v", err)
	}
	return resp
}

// wsWriteText sends one masked client text frame.
func wsWriteText(t *testing.T, c net.Conn, payload string) {
	t.Helper()
	mask := []byte{0x12, 0x34, 0x56, 0x78}
	frame := []byte{0x81, byte(0x80 | len(payload))}
	frame = append(frame, mask...)
	for i := 0; i < len(payload); i++ {
		frame = append(frame, payload[i]^mask[i%4])
	}
	if _, err := c.Write(frame); err != nil {
		t.Fatalf("write frame: %v", err)
	}
}

// wsReadText reads one unmasked server text frame.
func wsReadText(t *testing.T, br *bufio.Reader) string {
	t.Helper()
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(br, hdr); err != nil {
		t.Fatalf("read frame header: %v", err)
	}
	if hdr[0] != 0x81 {
		t.Fatalf("frame opcode = %#x, want text FIN", hdr[0])
	}
	if hdr[1]&0x80 != 0 {
		t.Fatal("server frame must not be masked")
	}
	n := int(hdr[1] & 0x7f)
	payload := make([]byte, n)
	if _, err := io.ReadFull(br, payload); err != nil {
		t.Fatalf("read frame payload: %v", err)
	}
	return string(payload)
}

// A WebSocket upgrade is handed to uws, which answers 101 and echoes frames,
// while plain HTTP keeps working on the same listener.
func TestWebSocketUpgradeEcho(t *testing.T) {
	ws := wsEchoServer(t)
	addr := startServer(t, wsHandoffHandler(ws), uhttp.Options{})

	c, br := dial(t, addr)
	key := "dGhlIHNhbXBsZSBub25jZQ=="
	resp := wsUpgrade(t, c, br, key)
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
	if got := resp.Header.Get("Sec-WebSocket-Accept"); got != wsAcceptKey(key) {
		t.Fatalf("accept = %q, want %q", got, wsAcceptKey(key))
	}
	if !strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") {
		t.Fatalf("Upgrade = %q", resp.Header.Get("Upgrade"))
	}

	for _, msg := range []string{"hello", "websocket over uhttp", ""} {
		wsWriteText(t, c, msg)
		if got := wsReadText(t, br); got != msg {
			t.Fatalf("echo = %q, want %q", got, msg)
		}
	}

	// A separate plain-HTTP connection on the same port still works.
	c2, br2 := dial(t, addr)
	fmt.Fprintf(c2, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	r2 := readResp(t, br2, "GET")
	body, _ := io.ReadAll(r2.Body)
	if r2.StatusCode != 200 || string(body) != "plain" {
		t.Fatalf("plain http: status=%d body=%q", r2.StatusCode, body)
	}
}

// An upgrade missing Sec-WebSocket-Key is refused with 400 and the connection
// closes (uws answers the rejection on the hijacked connection).
func TestWebSocketUpgradeReject(t *testing.T) {
	ws := wsEchoServer(t)
	addr := startServer(t, wsHandoffHandler(ws), uhttp.Options{})

	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
	resp := readResp(t, br, "GET")
	io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := br.ReadByte(); err == nil {
		t.Fatal("rejected connection not closed")
	}
}

// Many sequential upgrades on one server each echo independently.
func TestWebSocketMultipleConns(t *testing.T) {
	ws := wsEchoServer(t)
	addr := startServer(t, wsHandoffHandler(ws), uhttp.Options{})
	for i := 0; i < 8; i++ {
		c, br := dial(t, addr)
		resp := wsUpgrade(t, c, br, "dGhlIHNhbXBsZSBub25jZQ==")
		if resp.StatusCode != 101 {
			t.Fatalf("conn %d: status = %d", i, resp.StatusCode)
		}
		msg := fmt.Sprintf("msg-%d", i)
		wsWriteText(t, c, msg)
		if got := wsReadText(t, br); got != msg {
			t.Fatalf("conn %d: echo = %q, want %q", i, got, msg)
		}
		_ = c.Close()
	}
}

// With a heartbeat configured, the uws driver's timer fires through uhttp's
// loops and pings the client; the connection stays usable after the pong.
func TestWebSocketHeartbeat(t *testing.T) {
	ws := uws.NewServer(uws.Options{
		Handler:           wsEchoHandler{},
		HeartbeatInterval: 150 * time.Millisecond,
	})
	t.Cleanup(func() { _ = ws.Close(nil) })
	addr := startServer(t, wsHandoffHandler(ws), uhttp.Options{})

	c, br := dial(t, addr)
	resp := wsUpgrade(t, c, br, "dGhlIHNhbXBsZSBub25jZQ==")
	if resp.StatusCode != 101 {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
	// The server pings once the connection is idle for HeartbeatInterval.
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(br, hdr); err != nil {
		t.Fatalf("read ping: %v", err)
	}
	if hdr[0]&0x0f != 0x9 {
		t.Fatalf("opcode = %#x, want ping (0x9)", hdr[0])
	}
	n := int(hdr[1] & 0x7f)
	payload := make([]byte, n)
	if _, err := io.ReadFull(br, payload); err != nil {
		t.Fatalf("read ping payload: %v", err)
	}
	// Answer with a masked pong.
	mask := []byte{1, 2, 3, 4}
	pong := []byte{0x8a, byte(0x80 | n)}
	pong = append(pong, mask...)
	for i := 0; i < n; i++ {
		pong = append(pong, payload[i]^mask[i%4])
	}
	if _, err := c.Write(pong); err != nil {
		t.Fatalf("write pong: %v", err)
	}
	// Still alive: an echo round-trips after the heartbeat.
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	wsWriteText(t, c, "after-ping")
	if got := wsReadText(t, br); got != "after-ping" {
		t.Fatalf("echo after ping = %q", got)
	}
}

// A hijacked WebSocket must not inherit uhttp's per-request write deadline:
// the connection outlives WriteTimeout and keeps echoing.
func TestHijackSurvivesWriteTimeout(t *testing.T) {
	ws := wsEchoServer(t)
	addr := startServer(t, wsHandoffHandler(ws), uhttp.Options{WriteTimeout: 200 * time.Millisecond})
	c, br := dial(t, addr)
	resp := wsUpgrade(t, c, br, "dGhlIHNhbXBsZSBub25jZQ==")
	if resp.StatusCode != 101 {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
	time.Sleep(350 * time.Millisecond) // > WriteTimeout
	wsWriteText(t, c, "still-alive")
	if got := wsReadText(t, br); got != "still-alive" {
		t.Fatalf("echo = %q (hijacked connection killed by write deadline)", got)
	}
}

// A sync upgrade whose first WebSocket frame shares the upgrade request's TCP
// segment must echo without the client sending anything more (the handoff must
// wake a turn to drain bytes buffered after the handshake).
func TestSyncUpgradeEarlyFrame(t *testing.T) {
	ws := wsEchoServer(t)
	addr := startServer(t, wsHandoffHandler(ws), uhttp.Options{})
	c, br := dial(t, addr)
	key := "dGhlIHNhbXBsZSBub25jZQ=="
	req := fmt.Sprintf("GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n", key)
	msg := "early"
	mask := []byte{1, 2, 3, 4}
	frame := []byte{0x81, byte(0x80 | len(msg))}
	frame = append(frame, mask...)
	for i := 0; i < len(msg); i++ {
		frame = append(frame, msg[i]^mask[i%4])
	}
	if _, err := c.Write(append([]byte(req), frame...)); err != nil {
		t.Fatal(err)
	}
	resp := readResp(t, br, "GET")
	if resp.StatusCode != 101 {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
	if got := wsReadText(t, br); got != msg {
		t.Fatalf("early frame echo = %q (lost wakeup after handoff)", got)
	}
}

// An async WebSocket upgrade survives a short header timeout (the inbound wake
// deadline is cleared at async dispatch) and keeps echoing past WriteTimeout.
func TestAsyncWebSocketUpgrade(t *testing.T) {
	ws := wsEchoServer(t)
	addr := startServer(t, wsHandoffHandler(ws), uhttp.Options{
		Executor:      upgradeTestExec,
		HeaderTimeout: 200 * time.Millisecond,
		WriteTimeout:  200 * time.Millisecond,
	})
	c, br := dial(t, addr)
	resp := wsUpgrade(t, c, br, "dGhlIHNhbXBsZSBub25jZQ==")
	if resp.StatusCode != 101 {
		t.Fatalf("status = %d, want 101 (async upgrade cut by 408?)", resp.StatusCode)
	}
	time.Sleep(350 * time.Millisecond) // > both timeouts
	wsWriteText(t, c, "async-alive")
	if got := wsReadText(t, br); got != "async-alive" {
		t.Fatalf("echo = %q (async hijacked connection killed)", got)
	}
}

// UpgradeConn runs Authorize (building a net/http request lazily from the raw
// head): a valid token upgrades, a missing one is rejected with 403.
func TestWebSocketUpgradeAuthorize(t *testing.T) {
	ws := uws.NewServer(uws.Options{Handler: wsEchoHandler{}})
	ws.Authorize = func(r *http.Request) (any, error) {
		if r.Header.Get("X-Token") != "secret" {
			return nil, &uws.RejectError{Status: 403, Reason: "bad token"}
		}
		return "user-data", nil
	}
	t.Cleanup(func() { _ = ws.Close(nil) })
	addr := startServer(t, wsHandoffHandler(ws), uhttp.Options{})

	const key = "dGhlIHNhbXBsZSBub25jZQ=="
	// Rejected: no token.
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n", key)
	resp := readResp(t, br, "GET")
	io.ReadAll(resp.Body)
	if resp.StatusCode != 403 {
		t.Fatalf("reject status = %d, want 403", resp.StatusCode)
	}
	// Accepted: valid token.
	c2, br2 := dial(t, addr)
	fmt.Fprintf(c2, "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\nX-Token: secret\r\n\r\n", key)
	resp2 := readResp(t, br2, "GET")
	if resp2.StatusCode != 101 {
		t.Fatalf("accept status = %d, want 101", resp2.StatusCode)
	}
	wsWriteText(t, c2, "authorized")
	if got := wsReadText(t, br2); got != "authorized" {
		t.Fatalf("echo = %q", got)
	}
}

type wsRequestLifecycleHandler struct {
	openPath   chan string
	openQuery  chan string
	openHeader chan string
	openRemote chan string
	msgReqNil  chan bool
}

func (h *wsRequestLifecycleHandler) OnOpen(c *uws.Conn) {
	req := c.Request()
	if req == nil {
		h.openPath <- "<nil>"
		h.openQuery <- ""
		h.openHeader <- ""
		h.openRemote <- ""
		return
	}
	h.openPath <- req.URL.Path
	h.openQuery <- req.URL.RawQuery
	h.openHeader <- req.Header.Get("X-Custom")
	h.openRemote <- req.RemoteAddr
}

func (h *wsRequestLifecycleHandler) OnMessage(c *uws.Conn, m uws.Message) {
	h.msgReqNil <- c.Request() == nil
	_ = c.Send(m.Type(), m.Bytes())
}

func (h *wsRequestLifecycleHandler) OnClose(*uws.Conn, uws.CloseEvent) {}

// TestUpgradeConnLazyRequestOnlyInOnOpen verifies that UpgradeConn without
// Authorize lazily builds Conn.Request() during OnOpen and releases it as soon
// as OnOpen returns.
func TestUpgradeConnLazyRequestOnlyInOnOpen(t *testing.T) {
	h := &wsRequestLifecycleHandler{
		openPath:   make(chan string, 1),
		openQuery:  make(chan string, 1),
		openHeader: make(chan string, 1),
		openRemote: make(chan string, 1),
		msgReqNil:  make(chan bool, 1),
	}
	ws := uws.NewServer(uws.Options{Handler: h})
	t.Cleanup(func() { _ = ws.Close(nil) })
	addr := startServer(t, wsHandoffHandler(ws), uhttp.Options{})

	c, br := dial(t, addr)
	const key = "dGhlIHNhbXBsZSBub25jZQ=="
	fmt.Fprintf(c, "GET /ws/room?token=abc HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\nX-Custom: val\r\n\r\n", key)
	req, _ := http.NewRequest("GET", "http://x/ws/room?token=abc", nil)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		t.Fatalf("read upgrade response: %v", err)
	}
	if resp.StatusCode != 101 {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
	if got := <-h.openPath; got != "/ws/room" {
		t.Fatalf("OnOpen path = %q, want /ws/room", got)
	}
	if got := <-h.openQuery; got != "token=abc" {
		t.Fatalf("OnOpen query = %q, want token=abc", got)
	}
	if got := <-h.openHeader; got != "val" {
		t.Fatalf("OnOpen X-Custom = %q, want val", got)
	}
	if got := <-h.openRemote; got == "" {
		t.Fatal("OnOpen RemoteAddr is empty")
	}

	wsWriteText(t, c, "ping")
	if got := wsReadText(t, br); got != "ping" {
		t.Fatalf("echo = %q, want ping", got)
	}
	if reqNil := <-h.msgReqNil; !reqNil {
		t.Fatal("expected Conn.Request() to be nil after OnOpen returned")
	}
}

type wsSlowOpenHandler struct {
	openEntered chan struct{}
	allowOpen   chan struct{}
	openDone    atomic.Bool
	msgBefore   atomic.Bool
	closed      chan struct{}
}

func (h *wsSlowOpenHandler) OnOpen(*uws.Conn) {
	close(h.openEntered)
	<-h.allowOpen
	h.openDone.Store(true)
}

func (h *wsSlowOpenHandler) OnMessage(c *uws.Conn, m uws.Message) {
	if !h.openDone.Load() {
		h.msgBefore.Store(true)
	}
	_ = c.Send(m.Type(), m.Bytes())
}

func (h *wsSlowOpenHandler) OnClose(*uws.Conn, uws.CloseEvent) {
	select {
	case <-h.closed:
	default:
		close(h.closed)
	}
}

// TestUpgradeConnSlowOnOpenEarlyMessageAndEarlyClose verifies that when a peer
// immediately sends a frame or disconnects right after 101 while OnOpen is
// still running, OnOpen still precedes OnMessage, early frames are delivered
// after driver handoff, and OnClose is never lost.
func TestUpgradeConnSlowOnOpenEarlyMessageAndEarlyClose(t *testing.T) {
	const key = "dGhlIHNhbXBsZSBub25jZQ=="

	t.Run("early_message", func(t *testing.T) {
		h := &wsSlowOpenHandler{
			openEntered: make(chan struct{}),
			allowOpen:   make(chan struct{}),
			closed:      make(chan struct{}),
		}
		ws := uws.NewServer(uws.Options{Handler: h})
		t.Cleanup(func() { _ = ws.Close(nil) })
		addr := startServer(t, wsHandoffHandler(ws), uhttp.Options{})

		c, br := dial(t, addr)
		resp := wsUpgrade(t, c, br, key)
		if resp.StatusCode != 101 {
			t.Fatalf("status = %d, want 101", resp.StatusCode)
		}
		<-h.openEntered
		// Send frame while OnOpen is still blocked (before upgradeDriver is installed).
		wsWriteText(t, c, "early-msg")
		time.Sleep(30 * time.Millisecond)
		close(h.allowOpen)

		if got := wsReadText(t, br); got != "early-msg" {
			t.Fatalf("echo = %q, want early-msg", got)
		}
		if h.msgBefore.Load() {
			t.Fatal("OnMessage ran before OnOpen completed")
		}
	})

	t.Run("early_close", func(t *testing.T) {
		h := &wsSlowOpenHandler{
			openEntered: make(chan struct{}),
			allowOpen:   make(chan struct{}),
			closed:      make(chan struct{}),
		}
		ws := uws.NewServer(uws.Options{Handler: h})
		t.Cleanup(func() { _ = ws.Close(nil) })
		addr := startServer(t, wsHandoffHandler(ws), uhttp.Options{})

		c, br := dial(t, addr)
		resp := wsUpgrade(t, c, br, key)
		if resp.StatusCode != 101 {
			t.Fatalf("status = %d, want 101", resp.StatusCode)
		}
		<-h.openEntered
		// Close TCP while OnOpen is still running (before upgradeDriver is installed).
		_ = c.Close()
		time.Sleep(40 * time.Millisecond)
		close(h.allowOpen)

		select {
		case <-h.closed:
		case <-time.After(2 * time.Second):
			t.Fatal("OnClose lost after peer closed during slow OnOpen")
		}
	})
}

type wsCaptureOpenHandler struct {
	conns chan *uws.Conn
}

func (h *wsCaptureOpenHandler) OnOpen(c *uws.Conn)                  { h.conns <- c }
func (*wsCaptureOpenHandler) OnMessage(*uws.Conn, uws.Message)      {}
func (*wsCaptureOpenHandler) OnClose(*uws.Conn, uws.CloseEvent)     {}

// TestUpgradeConnEnforcesMaxOutboundBuffered verifies that uws.Options.MaxOutboundBuffered
// is enforced for UpgradeConn sockets even when the owning uhttp.Server Events has
// MaxOutboundBuffered == 0 (unlimited) — across large Writev frames, small short sends,
// and SendPrepared — and that a tighter host MaxOutboundBuffered is respected too.
func TestUpgradeConnEnforcesMaxOutboundBuffered(t *testing.T) {
	const limit = 128 << 10
	h := &wsCaptureOpenHandler{conns: make(chan *uws.Conn, 1)}
	ws := uws.NewServer(uws.Options{
		Handler:             h,
		MaxOutboundBuffered: limit,
	})
	t.Cleanup(func() { _ = ws.Close(nil) })
	addr := startServer(t, wsHandoffHandler(ws), uhttp.Options{})

	// Raw TCP client with tightened SO_RCVBUF that stops reading after 101 so
	// TCP backpressure genuinely stalls the loopback kernel window.
	c, br := dial(t, addr)
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetReadBuffer(4096)
	}
	resp := wsUpgrade(t, c, br, "dGhlIHNhbXBsZSBub25jZQ==")
	if resp.StatusCode != 101 {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
	var srvConn *uws.Conn
	select {
	case srvConn = <-h.conns:
	case <-time.After(2 * time.Second):
		t.Fatal("server OnOpen did not fire")
	}

	// 1. Oversized frame (> limit) is rejected immediately without queueing.
	oversized := make([]byte, limit+1024)
	if err := srvConn.SendBinary(oversized); !errors.Is(err, uws.ErrBackpressure) {
		t.Fatalf("oversized SendBinary error = %v, want ErrBackpressure", err)
	}
	pmOversized, err := uws.NewPreparedMessage(uws.BinaryMessage, oversized)
	if err != nil {
		t.Fatal(err)
	}
	defer pmOversized.Release()
	if err := srvConn.SendPrepared(pmOversized); !errors.Is(err, uws.ErrBackpressure) {
		t.Fatalf("oversized SendPrepared error = %v, want ErrBackpressure", err)
	}

	// 2. Saturate both the kernel TCP send/receive buffers and userspace outbound
	// queue with large unmasked frames (Writev path) until the loopback TCP
	// window is genuinely stalled (OutboundBuffered stays near limit across a
	// brief pause, so the async writer is blocked on the full kernel socket).
	large := make([]byte, 32<<10)
	stalled := false
	stallDeadline := time.Now().Add(2 * time.Second)
	for !stalled && time.Now().Before(stallDeadline) {
		hitLarge := false
		for range 2048 {
			err := srvConn.SendBinary(large)
			if errors.Is(err, uws.ErrBackpressure) {
				hitLarge = true
				break
			}
			if err != nil {
				t.Fatalf("unexpected error while filling outbound queue: %v", err)
			}
		}
		if !hitLarge {
			t.Fatal("large Writev sends on UpgradeConn did not hit uws.ErrBackpressure")
		}
		time.Sleep(5 * time.Millisecond)
		if srvConn.OutboundBuffered() > limit/2 {
			stalled = true
		}
	}
	if !stalled {
		t.Fatalf("loopback socket did not stall; OutboundBuffered = %d", srvConn.OutboundBuffered())
	}

	// 3. Small frames (< 4 KiB, sendShortLocked path) must also hit ErrBackpressure.
	small := make([]byte, 1024)
	hitSmall := false
	for range 2048 {
		err := srvConn.SendBinary(small)
		if errors.Is(err, uws.ErrBackpressure) {
			hitSmall = true
			break
		}
		if err != nil {
			t.Fatalf("unexpected error on small send: %v", err)
		}
	}
	if !hitSmall {
		t.Fatal("small sends (< 4 KiB) on UpgradeConn did not hit uws.ErrBackpressure")
	}

	// 4. SendPrepared (both small and large) must also hit ErrBackpressure.
	pmSmall, err := uws.NewPreparedMessage(uws.BinaryMessage, small)
	if err != nil {
		t.Fatal(err)
	}
	defer pmSmall.Release()
	hitPreparedSmall := false
	for range 2048 {
		err := srvConn.SendPrepared(pmSmall)
		if errors.Is(err, uws.ErrBackpressure) {
			hitPreparedSmall = true
			break
		}
		if err != nil {
			t.Fatalf("unexpected small SendPrepared error: %v", err)
		}
	}
	if !hitPreparedSmall {
		t.Fatal("small SendPrepared did not hit ErrBackpressure")
	}

	pmLarge, err := uws.NewPreparedMessage(uws.BinaryMessage, large)
	if err != nil {
		t.Fatal(err)
	}
	defer pmLarge.Release()
	hitPreparedLarge := false
	for range 2048 {
		err := srvConn.SendPrepared(pmLarge)
		if errors.Is(err, uws.ErrBackpressure) {
			hitPreparedLarge = true
			break
		}
		if err != nil {
			t.Fatalf("unexpected large SendPrepared error: %v", err)
		}
	}
	if !hitPreparedLarge {
		t.Fatal("large SendPrepared did not hit ErrBackpressure")
	}

	// Verify OutboundBuffered stayed bounded within limit.
	if buffered := srvConn.OutboundBuffered(); buffered > limit {
		t.Fatalf("OutboundBuffered = %d, exceeds MaxOutboundBuffered %d", buffered, limit)
	}

	// 5. Tighter host uhttp.Options.MaxOutboundBuffered is also enforced when uws is 0.
	h2 := &wsCaptureOpenHandler{conns: make(chan *uws.Conn, 1)}
	ws2 := uws.NewServer(uws.Options{Handler: h2})
	t.Cleanup(func() { _ = ws2.Close(nil) })
	const hostLimit = 64 << 10
	addr2 := startServer(t, wsHandoffHandler(ws2), uhttp.Options{MaxOutboundBuffered: hostLimit})
	c2, br2 := dial(t, addr2)
	if tc, ok := c2.(*net.TCPConn); ok {
		_ = tc.SetReadBuffer(4096)
	}
	if resp2 := wsUpgrade(t, c2, br2, "dGhlIHNhbXBsZSBub25jZQ=="); resp2.StatusCode != 101 {
		t.Fatalf("status = %d, want 101", resp2.StatusCode)
	}
	var srvConn2 *uws.Conn
	select {
	case srvConn2 = <-h2.conns:
	case <-time.After(2 * time.Second):
		t.Fatal("server2 OnOpen did not fire")
	}
	if err := srvConn2.SendBinary(make([]byte, hostLimit+1024)); !errors.Is(err, uws.ErrBackpressure) {
		t.Fatalf("host-capped SendBinary error = %v, want ErrBackpressure", err)
	}
}
