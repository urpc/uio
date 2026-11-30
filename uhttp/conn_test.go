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
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/urpc/uio"
)

// A stalled head is cut by HeaderTimeout (Slowloris defense).
func TestHeaderTimeout(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{HeaderTimeout: 150 * time.Millisecond})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n") // no terminating CRLF
	resp := readResp(t, br, "GET")
	io.ReadAll(resp.Body)
	if resp.StatusCode != 408 {
		t.Fatalf("status = %d, want 408", resp.StatusCode)
	}
}

// A declared body that never arrives is cut by BodyTimeout (Slow-Body defense).
func TestBodyTimeout(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{BodyTimeout: 150 * time.Millisecond})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 1000\r\n\r\n") // body withheld
	resp := readResp(t, br, "POST")
	io.ReadAll(resp.Body)
	if resp.StatusCode != 408 {
		t.Fatalf("status = %d, want 408", resp.StatusCode)
	}
}

// An idle keep-alive connection is closed by IdleTimeout — not kept for the
// longer HeaderTimeout, which bounds a head only once its first byte arrives.
func TestIdleTimeout(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{IdleTimeout: 150 * time.Millisecond})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	io.ReadAll(resp.Body)
	// No further request: the idle timeout must close the connection.
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := br.ReadByte(); err != io.EOF {
		t.Fatalf("idle connection: %v, want io.EOF (closed by IdleTimeout)", err)
	}
}

// A keep-alive connection waits for its next request under IdleTimeout, past a
// shorter HeaderTimeout; the next head's clock starts with its first byte, so a
// head stalled partway is still cut with a 408.
func TestKeepAliveIdleOutlastsHeaderTimeout(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{HeaderTimeout: 150 * time.Millisecond, IdleTimeout: 10 * time.Second})
	c, br := dial(t, addr)
	for i := range 2 {
		fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		resp := readResp(t, br, "GET")
		io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("request %d: status = %d, want 200", i, resp.StatusCode)
		}
		time.Sleep(500 * time.Millisecond) // idle: > HeaderTimeout, < IdleTimeout
	}
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n") // no terminating CRLF
	resp := readResp(t, br, "GET")
	io.ReadAll(resp.Body)
	if resp.StatusCode != 408 {
		t.Fatalf("stalled head: status = %d, want 408", resp.StatusCode)
	}
}

// A connection that never sends its first request is cut by HeaderTimeout,
// which bounds the first head from the connection's start (Slowloris defense),
// rather than held for IdleTimeout.
func TestSilentConnectionCutByHeaderTimeout(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{HeaderTimeout: 150 * time.Millisecond, IdleTimeout: 10 * time.Second})
	c, br := dial(t, addr)
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := br.ReadByte(); err != io.EOF {
		t.Fatalf("silent connection: %v, want io.EOF (closed by HeaderTimeout)", err)
	}
}

// The idle clock starts when a response ends, not when its request began: a
// response that took longer than IdleTimeout still leaves the connection its
// whole IdleTimeout for the next request, inline and from the Executor.
func TestIdleClockStartsAfterResponse(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		time.Sleep(400 * time.Millisecond) // longer than IdleTimeout
		_, _ = w.WriteString("ok")
	})
	for _, opts := range []Options{{}, {Executor: testExec}} {
		opts.IdleTimeout = 300 * time.Millisecond
		addr := startServer(t, h, opts)
		c, br := dial(t, addr)
		for i := range 2 {
			fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
			resp := readResp(t, br, "GET")
			if body, _ := io.ReadAll(resp.Body); string(body) != "ok" {
				t.Fatalf("executor=%v request %d: body %q", opts.Executor != nil, i, body)
			}
			time.Sleep(100 * time.Millisecond) // well within IdleTimeout of the response
		}
	}
}

// A handler that ignores a content-length body: the server drains it so the
// next pipelined request parses cleanly (keep-alive survives).
func TestHandlerIgnoresBody(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("X-Path", string(r.URI.Path))
		w.WriteString("ok") // does not read r.Body
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	body := strings.Repeat("x", 500)
	fmt.Fprintf(c, "POST /first HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	fmt.Fprintf(c, "GET /second HTTP/1.1\r\nHost: x\r\n\r\n")
	r1 := readResp(t, br, "POST")
	io.ReadAll(r1.Body)
	if r1.Header.Get("X-Path") != "/first" {
		t.Fatalf("first path = %q", r1.Header.Get("X-Path"))
	}
	r2 := readResp(t, br, "GET")
	io.ReadAll(r2.Body)
	if r2.Header.Get("X-Path") != "/second" {
		t.Fatalf("second path = %q (body not drained?)", r2.Header.Get("X-Path"))
	}
}

// A handler that ignores a chunked body: drain keeps the connection usable.
func TestHandlerIgnoresChunkedBody(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("X-Path", string(r.URI.Path))
		w.WriteString("ok")
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST /first HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
	fmt.Fprintf(c, "5\r\nhello\r\n6\r\n world\r\n0\r\n\r\n")
	fmt.Fprintf(c, "GET /second HTTP/1.1\r\nHost: x\r\n\r\n")
	r1 := readResp(t, br, "POST")
	io.ReadAll(r1.Body)
	r2 := readResp(t, br, "GET")
	io.ReadAll(r2.Body)
	if r2.Header.Get("X-Path") != "/second" {
		t.Fatalf("second path = %q (chunked body not drained?)", r2.Header.Get("X-Path"))
	}
}

// An error reply with pending inbound body must still reach the client
// (lingering drain avoids a reset discarding the reply).
func TestErrorReplyWithPendingBody(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{MaxBodyBytes: 16})
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	// Oversize body sent together with the head; server rejects with 413 while
	// body bytes are still inbound.
	payload := strings.Repeat("y", 200)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(payload), payload)
	br := newBufio(c)
	resp := readResp(t, br, "POST")
	io.ReadAll(resp.Body)
	if resp.StatusCode != 413 {
		t.Fatalf("status = %d, want 413", resp.StatusCode)
	}
}

// Pipelined requests where the first has a body read fully by the handler.
func TestPipelineWithBodies(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
		w.Write(body)
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST /a HTTP/1.1\r\nHost: x\r\nContent-Length: 3\r\n\r\nabc")
	fmt.Fprintf(c, "POST /b HTTP/1.1\r\nHost: x\r\nContent-Length: 3\r\n\r\nxyz")
	r1 := readResp(t, br, "POST")
	b1, _ := io.ReadAll(r1.Body)
	r2 := readResp(t, br, "POST")
	b2, _ := io.ReadAll(r2.Body)
	if string(b1) != "abc" || string(b2) != "xyz" {
		t.Fatalf("pipeline bodies = %q %q", b1, b2)
	}
}

// IdleTimeout negative disables the idle deadline.
func TestIdleTimeoutDisabled(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{IdleTimeout: -1})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	io.ReadAll(resp.Body)
	// A second request after a pause still works (no idle close).
	time.Sleep(100 * time.Millisecond)
	fmt.Fprintf(c, "GET /again HTTP/1.1\r\nHost: x\r\n\r\n")
	resp2 := readResp(t, br, "GET")
	io.ReadAll(resp2.Body)
	if resp2.Header.Get("X-Path") != "/again" {
		t.Fatalf("path = %q", resp2.Header.Get("X-Path"))
	}
}

// A chunked body exceeding MaxBodyBytes is rejected with 413.
func TestChunkedOversize(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{MaxBodyBytes: 16})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
	fmt.Fprintf(c, "100\r\n%s\r\n0\r\n\r\n", strings.Repeat("z", 256))
	resp := readResp(t, br, "POST")
	io.ReadAll(resp.Body)
	if resp.StatusCode != 413 {
		t.Fatalf("status = %d, want 413", resp.StatusCode)
	}
}

// Async handler with Connection: close ends the connection after the response.
func TestAsyncConnectionClose(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{Executor: testExec})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
	resp := readResp(t, br, "GET")
	io.ReadAll(resp.Body)
	if !resp.Close {
		t.Fatal("expected Connection: close")
	}
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := br.ReadByte(); err == nil {
		t.Fatal("connection should close")
	}
}

// Async handler hijack takes over the connection.
func TestAsyncHijack(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		conn, err := w.Hijack()
		if err != nil {
			return
		}
		conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nasync"))
		conn.Close()
	})
	addr := startServer(t, h, Options{Executor: testExec})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "async" {
		t.Fatalf("hijack body = %q", body)
	}
}

// Async dispatch with no handler answers 501.
func TestAsyncNoHandler(t *testing.T) {
	addr := startServer(t, nil, Options{Executor: testExec})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	io.ReadAll(resp.Body)
	if resp.StatusCode != 404 {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
}

// After an error reply (lingering), the peer's FIN drives the lingering drain
// to completion and closes the connection.
func TestLingerClosesAfterPeerFin(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{AllowHalfOpen: true})
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	// Smuggling framing → 400 + lingering.
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 5\r\nTransfer-Encoding: chunked\r\n\r\n")
	br := newBufio(c)
	resp := readResp(t, br, "POST")
	io.ReadAll(resp.Body)
	if resp.StatusCode != 400 {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	// Half-close the client write side; the server's linger sees read-ended.
	if err := c.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := br.ReadByte(); err == nil {
		t.Fatal("server should close after lingering drain")
	}
}

// When the peer never closes after an error reply, the linger deadline fires
// and closes the connection (onTimer -> finishClose).
func TestLingerTimeout(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{})
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(6 * time.Second))
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 5\r\nTransfer-Encoding: chunked\r\n\r\n")
	br := newBufio(c)
	resp := readResp(t, br, "POST")
	io.ReadAll(resp.Body)
	if resp.StatusCode != 400 {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	// Keep the client open past the server's linger deadline (2s) so its
	// onTimer fires and finishes the close (finishClose).
	time.Sleep(2300 * time.Millisecond)
	_ = c.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := br.ReadByte(); err == nil {
		t.Fatal("server should close after the linger deadline")
	}
}

// An unknown Expect is refused with 417 (RFC 9110 §10.1.1).
func TestExpectUnknown417(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 4\r\nExpect: bogus\r\n\r\n")
	resp := readResp(t, br, "POST")
	io.ReadAll(resp.Body)
	if resp.StatusCode != 417 {
		t.Fatalf("status = %d, want 417", resp.StatusCode)
	}
}

// Async 100-continue: a handler that rejects before reading the body answers
// without ever sending 100 Continue, so the client never transmits the body.
func TestExpectAsyncEarlyReject(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.WriteHeader(StatusUnauthorized) // reject without reading Body
		_, _ = w.WriteString("denied")
	})
	addr := startServer(t, h, Options{Executor: testExec})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 1000\r\nExpect: 100-continue\r\n\r\n")
	// The first response must be the final 401, not a 100 interim.
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 401 {
		t.Fatalf("status = %d, want 401 (no 100 interim)", resp.StatusCode)
	}
	if string(body) != "denied" {
		t.Fatalf("body = %q", body)
	}
}

// rawEchoDriver echoes inbound bytes on a hijacked connection, exercising the
// generic turn delegation uhttp offers any protocol (not just uws).
type rawEchoDriver struct{}

func (rawEchoDriver) OnOpen(uio.Conn) {}
func (rawEchoDriver) OnRead(c uio.Conn) error {
	if chunk := c.PeekChunk(); len(chunk) > 0 {
		_, _ = c.Write(chunk)
		_, _ = c.Discard(len(chunk))
	}
	return nil
}
func (rawEchoDriver) OnTimer(uio.Conn) error  { return nil }
func (rawEchoDriver) OnClose(uio.Conn, error) {}

// SwitchProtocols answers 101 and hands the raw connection to a driver.
func TestSwitchProtocols(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		conn, err := w.SwitchProtocols("chat")
		if err != nil {
			return
		}
		conn.SetUserdata(rawEchoDriver{})
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\nConnection: upgrade\r\nUpgrade: chat\r\n\r\n")
	resp := readResp(t, br, "GET")
	if resp.StatusCode != 101 {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
	if resp.Header.Get("Upgrade") != "chat" {
		t.Fatalf("Upgrade = %q, want chat", resp.Header.Get("Upgrade"))
	}
	if !strings.EqualFold(resp.Header.Get("Connection"), "upgrade") {
		t.Fatalf("Connection = %q", resp.Header.Get("Connection"))
	}
	fmt.Fprintf(c, "ping")
	got := make([]byte, 4)
	if _, err := io.ReadFull(br, got); err != nil {
		t.Fatalf("read echo: %v", err)
	}
	if string(got) != "ping" {
		t.Fatalf("echo = %q, want ping", got)
	}
}

// CONNECT establishes a bidirectional tunnel to the requested authority.
func TestConnectTunnel(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			tc, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(tc, tc); _ = tc.Close() }()
		}
	}()
	opts := Options{ConnectDial: func(ctx context.Context, target string) (net.Conn, error) {
		return net.Dial("tcp", target)
	}}
	addr := startServer(t, echoHandler(), opts)
	c, br := dial(t, addr)
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", ln.Addr(), ln.Addr())
	resp := readResp(t, br, "CONNECT")
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	fmt.Fprintf(c, "tunnel-data")
	got := make([]byte, len("tunnel-data"))
	if _, err := io.ReadFull(br, got); err != nil {
		t.Fatalf("read tunnel echo: %v", err)
	}
	if string(got) != "tunnel-data" {
		t.Fatalf("tunnel echo = %q", got)
	}
}

// Without ConnectDial, CONNECT is answered 501.
func TestConnectNotSupported(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
	resp := readResp(t, br, "CONNECT")
	io.ReadAll(resp.Body)
	if resp.StatusCode != 501 {
		t.Fatalf("status = %d, want 501", resp.StatusCode)
	}
}

// A failed CONNECT target dial is answered 502.
func TestConnectDialFailure(t *testing.T) {
	opts := Options{ConnectDial: func(ctx context.Context, target string) (net.Conn, error) {
		return nil, fmt.Errorf("dial failed")
	}}
	addr := startServer(t, echoHandler(), opts)
	c, br := dial(t, addr)
	fmt.Fprintf(c, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
	resp := readResp(t, br, "CONNECT")
	if resp.StatusCode != 502 {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
}

// A CONNECT authority without a port (or with userinfo) is answered 400.
func TestConnectInvalidAuthority(t *testing.T) {
	opts := Options{ConnectDial: func(ctx context.Context, target string) (net.Conn, error) {
		return net.Dial("tcp", target)
	}}
	addr := startServer(t, echoHandler(), opts)
	for _, target := range []string{"example.com", "user@host:443"} {
		c, br := dial(t, addr)
		fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
		resp := readResp(t, br, "CONNECT")
		io.ReadAll(resp.Body)
		if resp.StatusCode != 400 {
			t.Fatalf("CONNECT %s: status = %d, want 400", target, resp.StatusCode)
		}
	}
}

// A CONNECT carrying a request body is answered 400 (no defined semantics).
func TestConnectWithBody(t *testing.T) {
	opts := Options{ConnectDial: func(ctx context.Context, target string) (net.Conn, error) {
		return net.Dial("tcp", target)
	}}
	addr := startServer(t, echoHandler(), opts)
	c, br := dial(t, addr)
	fmt.Fprintf(c, "CONNECT host:443 HTTP/1.1\r\nHost: host:443\r\nContent-Length: 4\r\n\r\nabcd")
	resp := readResp(t, br, "CONNECT")
	io.ReadAll(resp.Body)
	if resp.StatusCode != 400 {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
}

// Writing past the declared Content-Length is refused; the excess never reaches
// the wire (a pipelined request still parses cleanly).
func TestWriteExceedsContentLength(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Content-Length", "5")
		_, _ = w.Write([]byte("abcde"))
		_, _ = w.Write([]byte("FGHIJ")) // excess: refused, not sent
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\nGET /next HTTP/1.1\r\nHost: x\r\n\r\n")
	r1 := readResp(t, br, "GET")
	b1, _ := io.ReadAll(r1.Body)
	r2 := readResp(t, br, "GET")
	b2, _ := io.ReadAll(r2.Body)
	if string(b1) != "abcde" || r2.StatusCode != 200 || string(b2) != "abcde" {
		t.Fatalf("excess desynced: b1=%q r2=%d b2=%q", b1, r2.StatusCode, b2)
	}
}

// A small head sharing a large read chunk is not spuriously rejected as oversize
// when MaxHeaderBytes is below the read buffer size (pipelined burst).
func TestSmallHeadLargeChunk(t *testing.T) {
	srv := NewServer(Options{Handler: echoHandler(), MaxHeaderBytes: 8192})
	srv.Events().ReadBufferSize = 64 << 10
	go srv.Serve()
	t.Cleanup(func() { _ = srv.Close(); _ = srv.Wait() })
	var addr string
	deadline := time.Now().Add(5 * time.Second)
	for {
		ln, err := srv.Listen("tcp://127.0.0.1:0")
		if err == nil {
			addr = ln.Addr().String()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	c, br := dial(t, addr)
	var sb strings.Builder
	pad := strings.Repeat("p", 60)
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&sb, "GET /%d HTTP/1.1\r\nHost: x\r\nX-Pad: %s\r\n\r\n", i, pad)
	}
	if _, err := c.Write([]byte(sb.String())); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		resp := readResp(t, br, "GET")
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 || string(body) != "hello" {
			t.Fatalf("req %d: status=%d body=%q (spurious 431?)", i, resp.StatusCode, body)
		}
	}
}

func TestIndexHeadEnd(t *testing.T) {
	cases := []struct {
		overlap, chunk string
		want           int
	}{
		{"", "GET / HTTP/1.1\r\n\r\n", 18},
		{"\r\n\r", "\nrest", 1},
		{"\r\n\r", "x", -1},
		{"\r\n", "\r\nrest", 2},
		{"\r", "\n\r\nrest", 3},
		{"abc", "def\r\n\r\nx", 7},
		{"abc", "def", -1},
		{"", "abc", -1},
	}
	for _, tc := range cases {
		if got := indexHeadEnd([]byte(tc.overlap), []byte(tc.chunk)); got != tc.want {
			t.Errorf("indexHeadEnd(%q,%q)=%d want %d", tc.overlap, tc.chunk, got, tc.want)
		}
	}
}

func TestValidConnectAuthority(t *testing.T) {
	cases := []struct {
		target string
		want   bool
	}{
		{"example.com:443", true},
		{"[::1]:443", true},
		{"127.0.0.1:8080", true},
		{"example.com", false},
		{"user@host:443", false},
		{"host:abc", false},
		{":443", false},
		{"host:", false},
	}
	for _, tc := range cases {
		if got := validConnectAuthority(tc.target); got != tc.want {
			t.Errorf("validConnectAuthority(%q)=%v want %v", tc.target, got, tc.want)
		}
	}
}

// A silent CONNECT tunnel is closed by the idle watchdog (no goroutine leak).
func TestConnectIdleTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			tc, err := ln.Accept()
			if err != nil {
				return
			}
			// Hold the target open but send nothing (silent peer).
			go func() { buf := make([]byte, 1); _, _ = tc.Read(buf); _ = tc.Close() }()
		}
	}()
	opts := Options{
		ConnectDial:        func(ctx context.Context, target string) (net.Conn, error) { return net.Dial("tcp", target) },
		ConnectIdleTimeout: 200 * time.Millisecond,
	}
	addr := startServer(t, echoHandler(), opts)
	c, br := dial(t, addr)
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", ln.Addr(), ln.Addr())
	resp := readResp(t, br, "CONNECT")
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	// Neither side sends: the watchdog must close the tunnel.
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := br.ReadByte(); err == nil {
		t.Fatal("idle tunnel not closed by the watchdog")
	}
}

// An HTTP/1.0 keep-alive response with Content-Length advertises keep-alive.
func TestHTTP10KeepAliveToken(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Content-Length", "5")
		_, _ = w.WriteString("hello")
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.0\r\nHost: x\r\nConnection: keep-alive\r\n\r\n")
	head := readRawHead(t, br)
	if !strings.Contains(head, "Connection: keep-alive") {
		t.Fatalf("HTTP/1.0 keep-alive response missing token:\n%s", head)
	}
}

// A head section that exceeds MaxHeaderBytes before its terminator is 431.
func TestOversizeHeadNoTerminator431(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{MaxHeaderBytes: 1024})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\nX-Pad: %s\r\n", strings.Repeat("a", 2000))
	resp := readResp(t, br, "GET")
	io.ReadAll(resp.Body)
	if resp.StatusCode != 431 {
		t.Fatalf("status = %d, want 431", resp.StatusCode)
	}
}

// The idle timer refreshes to lastActivity+IdleTimeout when it fires on a
// recently-active connection, instead of closing it.
func TestIdleTimerRefresh(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{IdleTimeout: 200 * time.Millisecond})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	r1 := readResp(t, br, "GET")
	io.ReadAll(r1.Body)
	time.Sleep(150 * time.Millisecond)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n") // activity at t≈150ms
	r2 := readResp(t, br, "GET")
	io.ReadAll(r2.Body)
	time.Sleep(100 * time.Millisecond) // t≈250ms: the t≈200ms timer fired and refreshed
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	r3 := readResp(t, br, "GET")
	io.ReadAll(r3.Body)
	if r3.StatusCode != 200 {
		t.Fatalf("status = %d; connection closed despite recent activity (idle refresh failed)", r3.StatusCode)
	}
}

// A request-target past the URI limit is answered 414.
func TestURITooLong414(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET /%s HTTP/1.1\r\nHost: x\r\n\r\n", strings.Repeat("a", 9000))
	resp := readResp(t, br, "GET")
	io.ReadAll(resp.Body)
	if resp.StatusCode != 414 {
		t.Fatalf("status = %d, want 414", resp.StatusCode)
	}
}

// A Transfer-Encoding other than chunked is answered 501.
func TestUnsupportedTE501(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: gzip\r\n\r\n")
	resp := readResp(t, br, "POST")
	io.ReadAll(resp.Body)
	if resp.StatusCode != 501 {
		t.Fatalf("status = %d, want 501", resp.StatusCode)
	}
}

// More header fields than MaxHeaderCount is answered 431.
func TestTooManyHeaders431(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{MaxHeaderCount: 2})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\nA: 1\r\nB: 2\r\n\r\n")
	resp := readResp(t, br, "GET")
	io.ReadAll(resp.Body)
	if resp.StatusCode != 431 {
		t.Fatalf("status = %d, want 431", resp.StatusCode)
	}
}

// A keep-alive connection must survive past WriteTimeout while idle: the write
// deadline bounds flushing a response, not the idle period (IdleTimeout owns
// that). A sticky per-request write deadline would kill the pooled connection.
// WriteTimeout bounds a stall, not the whole flush: a client that keeps
// reading, however slowly, receives the whole response even when it takes
// many times WriteTimeout — inline and from the Executor, plain and layered.
func TestWriteTimeoutAllowsSteadySlowClient(t *testing.T) {
	const size = 8 << 20
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Content-Length", fmt.Sprint(size))
		_, _ = io.Copy(w, &patternReader{left: size})
	})
	for _, opts := range []Options{{}, {Executor: testExec}} {
		for _, layered := range []bool{false, true} {
			opts.WriteTimeout = 300 * time.Millisecond
			var lopts []uio.ListenOption
			if layered {
				lopts = append(lopts, uio.WithLayers(uio.PassThroughLayer))
			}
			_, addr := startServerOf(t, h, opts, lopts...)
			c, br := dial(t, addr)
			_ = c.SetDeadline(time.Now().Add(30 * time.Second))
			fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
			resp := readResp(t, br, "GET")
			buf := make([]byte, 32<<10)
			var total int64
			var err error
			for err == nil {
				var n int
				n, err = resp.Body.Read(buf)
				total += int64(n)
				time.Sleep(4 * time.Millisecond) // about 8 MiB/s: the whole body takes ~1s
			}
			if total != size || !errors.Is(err, io.EOF) {
				t.Fatalf("executor=%v layered=%v: read %d of %d bytes, %v", opts.Executor != nil, layered, total, size, err)
			}
		}
	}
}

// A client that reads part of a response and then stops is cut by WriteTimeout
// counted from its last progress, not kept until it finishes. The body is a
// pre-built block written in a tight loop so the handler queues it promptly
// regardless of machine load — the stall is the client's, not slow production.
func TestWriteTimeoutCutsClientThatStopsMidResponse(t *testing.T) {
	const size = 64 << 20
	block := make([]byte, 1<<20)
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Content-Length", fmt.Sprint(size))
		for sent := 0; sent < size; sent += len(block) {
			if _, err := w.Write(block); err != nil {
				return
			}
		}
	})
	for _, opts := range []Options{{}, {Executor: testExec}} {
		opts.WriteTimeout = 300 * time.Millisecond
		addr := startServer(t, h, opts)
		c, br := dial(t, addr)
		fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		resp := readResp(t, br, "GET")
		read, _ := io.CopyN(io.Discard, resp.Body, 1<<20) // some progress, then silence
		time.Sleep(1 * time.Second)
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		n, err := io.Copy(io.Discard, resp.Body)
		if read+n >= size {
			t.Fatalf("executor=%v: a client that stopped reading received the whole %d-byte response", opts.Executor != nil, size)
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			t.Fatalf("executor=%v: connection outlived WriteTimeout: ended only by the client's read deadline", opts.Executor != nil)
		}
	}
}

func TestKeepAliveSurvivesWriteTimeout(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{WriteTimeout: 200 * time.Millisecond, IdleTimeout: 5 * time.Second})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	io.ReadAll(resp.Body)
	time.Sleep(350 * time.Millisecond) // > WriteTimeout, < IdleTimeout
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp2 := readResp(t, br, "GET")
	body, _ := io.ReadAll(resp2.Body)
	if resp2.StatusCode != 200 || string(body) != "hello" {
		t.Fatalf("second request: status=%d body=%q (connection killed early)", resp2.StatusCode, body)
	}
}

// A sync handler's response to a client that stopped reading is cut by
// WriteTimeout on both backends. The first flush drains the queue, so the
// deadline must arm on the stall that follows, not only on a flush that leaves
// bytes behind — the stdio writer once reported a batch only once all of it was
// out, and a stalled batch never armed the deadline at all.
func TestSyncWriteTimeoutCutsStalledClient(t *testing.T) {
	const size = 64 << 20
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Content-Length", fmt.Sprint(size))
		_, _ = w.Write(make([]byte, 1024))
		time.Sleep(100 * time.Millisecond) // the first flush drains; the next write stalls
		_, _ = w.Write(make([]byte, size-1024))
	})
	addr := startServer(t, h, Options{WriteTimeout: 300 * time.Millisecond, IdleTimeout: 30 * time.Second})
	c, _ := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	time.Sleep(1 * time.Second) // the client does not read; WriteTimeout must cut
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, err := io.Copy(io.Discard, c)
	if n >= size {
		t.Fatalf("a stalled client received the whole %d-byte response", size)
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		t.Fatal("connection outlived WriteTimeout: ended only by the client's read deadline")
	}
}

// SwitchProtocols refuses once a response header has been written.
func TestSwitchProtocolsAfterHeader(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.WriteHeader(200)
		if _, err := w.SwitchProtocols("chat"); err != nil {
			_, _ = w.WriteString("refused")
		} else {
			_, _ = w.WriteString("accepted")
		}
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "refused" {
		t.Fatalf("body = %q, want refused", body)
	}
}
