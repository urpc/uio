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
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urpc/uio"
)

func startServer(t *testing.T, h Handler, opts Options) string {
	t.Helper()
	_, addr := startServerOf(t, h, opts)
	return addr
}

// startServerOf is startServer that also returns the Server, for its Stats.
func startServerOf(t *testing.T, h Handler, opts Options, lopts ...uio.ListenOption) (*Server, string) {
	t.Helper()
	opts.Handler = h
	srv := NewServer(opts)
	return srv, serveLocal(t, srv, lopts...)
}

// serveLocal serves srv on a loopback port and returns its address. A test
// that tunes srv.Events() does so before calling it.
func serveLocal(t *testing.T, srv *Server, lopts ...uio.ListenOption) string {
	t.Helper()
	go srv.Serve()
	t.Cleanup(func() { _ = srv.Close(); _ = srv.Wait() })
	deadline := time.Now().Add(5 * time.Second)
	for {
		ln, err := srv.Listen("tcp://127.0.0.1:0", lopts...)
		if err == nil {
			return ln.Addr().String()
		}
		if time.Now().After(deadline) {
			t.Fatalf("listen: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
}

func dial(t *testing.T, addr string) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	return c, bufio.NewReader(c)
}

func readResp(t *testing.T, br *bufio.Reader, method string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, "http://x/", nil)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return resp
}

func echoHandler() Handler {
	return HandlerFunc(func(w ResponseWriter, r *Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			switch {
			case errors.Is(err, ErrBodyTooLarge):
				w.WriteHeader(StatusContentTooLarge)
			case errors.Is(err, ErrHeaderTooLarge):
				w.WriteHeader(StatusHeaderTooLarge)
			case errors.Is(err, ErrBodyTimeout):
				w.WriteHeader(StatusRequestTimeout)
			default:
				w.WriteHeader(StatusBadRequest)
			}
			return
		}
		w.Header().Set("X-Method", r.Method)
		w.Header().Set("X-Path", string(r.URI.Path))
		if len(body) > 0 {
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
			w.Write(body)
		} else {
			w.Write([]byte("hello"))
		}
	})
}

func TestGet(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET /foo HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "hello" {
		t.Fatalf("body = %q", body)
	}
	if resp.Header.Get("X-Path") != "/foo" {
		t.Fatalf("path = %q", resp.Header.Get("X-Path"))
	}
}

func TestKeepAlive(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{})
	c, br := dial(t, addr)
	for i := 0; i < 3; i++ {
		fmt.Fprintf(c, "GET /%d HTTP/1.1\r\nHost: x\r\n\r\n", i)
		resp := readResp(t, br, "GET")
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 || string(body) != "hello" {
			t.Fatalf("req %d: status=%d body=%q", i, resp.StatusCode, body)
		}
		if resp.Header.Get("X-Path") != fmt.Sprintf("/%d", i) {
			t.Fatalf("req %d path = %q", i, resp.Header.Get("X-Path"))
		}
	}
}

func TestPipeline(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{})
	c, br := dial(t, addr)
	// Two requests sent together; responses must come back in order.
	fmt.Fprintf(c, "GET /a HTTP/1.1\r\nHost: x\r\n\r\nGET /b HTTP/1.1\r\nHost: x\r\n\r\n")
	for _, want := range []string{"/a", "/b"} {
		resp := readResp(t, br, "GET")
		io.ReadAll(resp.Body)
		if resp.Header.Get("X-Path") != want {
			t.Fatalf("pipeline order: got %q want %q", resp.Header.Get("X-Path"), want)
		}
	}
}

func TestPostContentLength(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{})
	c, br := dial(t, addr)
	payload := "the quick brown fox"
	fmt.Fprintf(c, "POST /up HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(payload), payload)
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != payload {
		t.Fatalf("echo = %q want %q", body, payload)
	}
}

func TestChunkedRequestBody(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST /up HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
	fmt.Fprintf(c, "5\r\nhello\r\n6\r\n world\r\n0\r\n\r\n")
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "hello world" {
		t.Fatalf("chunked echo = %q want %q", body, "hello world")
	}
}

func TestChunkedResponse(t *testing.T) {
	// Explicit Flush before the handler returns commits chunked framing.
	addr := startServer(t, HandlerFunc(func(w ResponseWriter, r *Request) {
		_, _ = w.Write([]byte("part1"))
		_ = w.Flush()
		_, _ = w.Write([]byte("part2"))
	}), Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	if resp.TransferEncoding == nil || resp.TransferEncoding[0] != "chunked" {
		t.Fatalf("expected chunked response, got TE=%v", resp.TransferEncoding)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "part1part2" {
		t.Fatalf("body = %q", body)
	}
}

func TestHeadSuppression(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "HEAD / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "HEAD")
	body, _ := io.ReadAll(resp.Body)
	if len(body) != 0 {
		t.Fatalf("HEAD body should be empty, got %q", body)
	}
}

func TestNoContent(t *testing.T) {
	addr := startServer(t, HandlerFunc(func(w ResponseWriter, r *Request) {
		w.WriteHeader(StatusNoContent)
		w.Write([]byte("ignored"))
	}), Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	if resp.StatusCode != 204 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if len(body) != 0 {
		t.Fatalf("204 body should be empty, got %q", body)
	}
}

func TestConnectionClose(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
	resp := readResp(t, br, "GET")
	io.ReadAll(resp.Body)
	if !resp.Close {
		t.Fatal("expected Connection: close")
	}
	// The connection should EOF after the response.
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := br.ReadByte(); err == nil {
		t.Fatal("expected EOF after close")
	}
}

func TestSmugglingCLTE(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{})
	c, br := dial(t, addr)
	// Both Content-Length and Transfer-Encoding: ambiguous, must reject.
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 5\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n")
	resp := readResp(t, br, "POST")
	if resp.StatusCode != 400 {
		t.Fatalf("CL+TE status = %d, want 400", resp.StatusCode)
	}
}

func TestHeaderTooLarge(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{MaxHeaderBytes: 512})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\nX-Big: %s\r\n\r\n", strings.Repeat("a", 1024))
	resp := readResp(t, br, "GET")
	if resp.StatusCode != 431 {
		t.Fatalf("oversize header status = %d, want 431", resp.StatusCode)
	}
}

func TestBodyTooLarge(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{MaxBodyBytes: 16})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\n")
	fmt.Fprintf(c, "%s", strings.Repeat("x", 100))
	resp := readResp(t, br, "POST")
	if resp.StatusCode != 413 {
		t.Fatalf("oversize body status = %d, want 413", resp.StatusCode)
	}
}

func TestExpectContinue(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 4\r\nExpect: 100-continue\r\n\r\n")
	// Read the 100 Continue interim response.
	interim := readResp(t, br, "POST")
	if interim.StatusCode != 100 {
		t.Fatalf("interim status = %d, want 100", interim.StatusCode)
	}
	fmt.Fprintf(c, "data")
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "data" {
		t.Fatalf("body = %q", body)
	}
}

// Stats reflects traffic and byte counters.
func TestServerStats(t *testing.T) {
	srv := NewServer(Options{Handler: echoHandler()})
	go srv.Serve()
	defer srv.Close()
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
	if srv.Events() == nil {
		t.Fatal("Events nil")
	}
	for i := 0; i < 3; i++ {
		resp, err := http.Get("http://" + addr + "/")
		if err != nil {
			t.Fatal(err)
		}
		io.ReadAll(resp.Body)
		resp.Body.Close()
	}
	var st Stats
	statsDeadline := time.Now().Add(2 * time.Second)
	for {
		st = srv.Stats()
		if st.TotalRequests >= 3 && st.TotalResponses >= 3 && st.BytesRead > 0 && st.BytesWritten > 0 {
			break
		}
		if time.Now().After(statsDeadline) {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if st.TotalRequests < 3 || st.TotalResponses < 3 {
		t.Fatalf("stats = %+v", st)
	}
	if st.BytesRead == 0 || st.BytesWritten == 0 {
		t.Fatalf("byte counters zero: %+v", st)
	}
}

// No handler configured: 501.
func TestNoHandler404(t *testing.T) {
	addr := startServer(t, nil, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	io.ReadAll(resp.Body)
	if resp.StatusCode != 404 {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
}

// MaxConns rejects connections beyond the cap.
func TestMaxConns(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{MaxConns: 1})
	c1, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	_ = c1.SetDeadline(time.Now().Add(3 * time.Second))
	fmt.Fprintf(c1, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	br1 := bufio.NewReader(c1)
	readResp(t, br1, "GET")
	// Hold c1 open (keep-alive); a second connection should be rejected.
	c2, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	_ = c2.SetDeadline(time.Now().Add(2 * time.Second))
	fmt.Fprintf(c2, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	buf := make([]byte, 64)
	if _, err := c2.Read(buf); err == nil {
		t.Fatal("second connection should be rejected at MaxConns=1")
	}
}

// Shutdown with a short context force-closes a held in-flight request.
func TestShutdownCtxTimeout(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		<-release
		w.Write([]byte("late"))
	})
	srv := NewServer(Options{Handler: h})
	go srv.Serve()
	defer srv.Close()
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
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	time.Sleep(50 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := srv.Shutdown(ctx); err == nil {
		t.Fatal("Shutdown should return ctx error when drain times out")
	}
}

// Shutdown closes idle keep-alive connections promptly.
func TestShutdownIdleConn(t *testing.T) {
	srv := NewServer(Options{Handler: echoHandler()})
	go srv.Serve()
	defer srv.Close()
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
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	br := bufio.NewReader(c)
	resp := readResp(t, br, "GET")
	io.ReadAll(resp.Body)
	// Connection is now idle keep-alive; Shutdown should close it.
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := br.ReadByte(); err == nil {
		t.Fatal("idle connection should be closed by Shutdown")
	}
}

func waitConns(t *testing.T, srv *Server, want int64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for srv.Stats().ActiveConns != want && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := srv.Stats().ActiveConns; got != want {
		t.Fatalf("ActiveConns = %d, want %d", got, want)
	}
}

// MaxConns refusals must not drift ActiveConns negative (a refused connection
// was never counted), which would disable the limit and make Shutdown exit early.
func TestMaxConnsAccounting(t *testing.T) {
	srv := NewServer(Options{Handler: echoHandler(), MaxConns: 2})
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
	hold := make([]net.Conn, 2)
	for i := range hold {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		hold[i] = c
	}
	waitConns(t, srv, 2)
	// Extra dials are refused; they must not decrement the counter.
	for i := 0; i < 4; i++ {
		if c, err := net.Dial("tcp", addr); err == nil {
			_ = c.Close()
		}
	}
	time.Sleep(100 * time.Millisecond)
	for _, c := range hold {
		_ = c.Close()
	}
	waitConns(t, srv, 0)
	// The limit still admits a fresh connection.
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	waitConns(t, srv, 1)
}

// Shutdown stops accepting on listeners started via Serve(addrs...) while
// letting in-flight requests complete cleanly.
func TestShutdownStopsServeListeners(t *testing.T) {
	// Pick a free ephemeral port and release it right before Serve binds it.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.Addr().String()
	_ = probe.Close()

	entered := make(chan struct{})
	release := make(chan struct{})
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		close(entered)
		<-release
		_, _ = w.WriteString("done")
	})
	srv := NewServer(Options{Handler: h})
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve("tcp://" + addr) }()
	t.Cleanup(func() { _ = srv.Close(); _ = srv.Wait() })

	// Connect once Serve has bound addr.
	var c net.Conn
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err = net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Serve never bound %s: %v", addr, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	<-entered

	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- srv.Shutdown(context.Background()) }()

	// Wait until Shutdown closes the listener so new dials are refused while
	// the in-flight request is still running.
	refused := false
	stopWait := time.Now().Add(3 * time.Second)
	for time.Now().Before(stopWait) {
		nc, derr := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if derr != nil {
			refused = true
			break
		}
		_ = nc.Close()
		time.Sleep(10 * time.Millisecond)
	}
	if !refused {
		close(release)
		t.Fatal("Shutdown did not close the listener started by Serve(addr)")
	}

	// Release the in-flight request; it must finish and Shutdown must return nil.
	close(release)
	resp := readResp(t, bufio.NewReader(c), "GET")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != "done" {
		t.Fatalf("in-flight response: status=%d body=%q", resp.StatusCode, body)
	}
	if err := <-shutdownDone; err != nil {
		t.Fatalf("Shutdown returned %v, want nil", err)
	}
	select {
	case <-serveDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not exit after Shutdown")
	}
}

// ConnectTimeout defaults to zero (no deadline on ConnectDial's context) and
// bounds the dial when positive.
func TestConnectTimeoutDefaultZeroAndPositive(t *testing.T) {
	t.Run("default-zero-no-deadline", func(t *testing.T) {
		hasDeadline := make(chan bool, 1)
		addr := startServer(t, nil, Options{
			ConnectDial: func(ctx context.Context, target string) (net.Conn, error) {
				_, ok := ctx.Deadline()
				hasDeadline <- ok
				return nil, net.ErrClosed
			},
		})
		c, br := dial(t, addr)
		fmt.Fprintf(c, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
		resp := readResp(t, br, "CONNECT")
		if resp.StatusCode != 502 {
			t.Fatalf("status = %d, want 502", resp.StatusCode)
		}
		if <-hasDeadline {
			t.Fatal("ConnectTimeout=0 unexpectedly attached a deadline to ctx")
		}
	})

	t.Run("positive-cancels-dial", func(t *testing.T) {
		ctxErr := make(chan error, 1)
		addr := startServer(t, nil, Options{
			ConnectTimeout: 60 * time.Millisecond,
			ConnectDial: func(ctx context.Context, target string) (net.Conn, error) {
				<-ctx.Done()
				ctxErr <- ctx.Err()
				return nil, ctx.Err()
			},
		})
		c, br := dial(t, addr)
		fmt.Fprintf(c, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
		resp := readResp(t, br, "CONNECT")
		if resp.StatusCode != 502 {
			t.Fatalf("status = %d, want 502", resp.StatusCode)
		}
		if err := <-ctxErr; err != context.DeadlineExceeded {
			t.Fatalf("dial ctx err = %v, want DeadlineExceeded", err)
		}
	})
}

func TestSaturatingInboundLimit(t *testing.T) {
	const maxInt = int(^uint(0) >> 1)
	if got := saturatingInboundLimit(8<<20, 64<<10); got != (8<<20)+(64<<10) {
		t.Fatalf("normal sum = %d, want %d", got, (8<<20)+(64<<10))
	}
	if got := saturatingInboundLimit(int64(maxInt), 64<<10); got != maxInt {
		t.Fatalf("maxInt overflow = %d, want %d", got, maxInt)
	}
	if got := saturatingInboundLimit(1<<62, 64<<10); got != maxInt && int64(got) != (1<<62)+(64<<10) {
		t.Fatalf("large 64-bit value = %d", got)
	}
	srv := NewServer(Options{MaxBodyBytes: int64(maxInt)})
	if srv.Events().MaxInboundBuffered <= 0 {
		t.Fatalf("MaxInboundBuffered overflowed: %d", srv.Events().MaxInboundBuffered)
	}
}

func TestServerOptionsForwardedToEvents(t *testing.T) {
	srv := NewServer(Options{
		Pollers:             3,
		ReusePort:           true,
		AllowHalfOpen:       true,
		ReadBufferSize:      32 << 10,
		MaxOutboundBuffered: 1 << 20,
	})
	ev := srv.Events()
	if ev.Pollers != 3 || !ev.ReusePort || !ev.AllowHalfOpen ||
		ev.ReadBufferSize != 32<<10 || ev.MaxOutboundBuffered != 1<<20 {
		t.Fatalf("forwarded events = %+v", ev)
	}
}
