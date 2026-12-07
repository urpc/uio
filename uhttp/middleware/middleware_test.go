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

package middleware_test

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/uhttp"
	"github.com/urpc/uio/uhttp/middleware"
)

func startServer(t *testing.T, h uhttp.Handler) (string, *http.Client) {
	t.Helper()
	srv := uhttp.NewServer(uhttp.Options{Handler: h})
	done := make(chan error, 1)
	go func() { done <- srv.Serve() }()
	var (
		ln  uio.Listener
		err error
	)
	deadline := time.Now().Add(5 * time.Second)
	for {
		ln, err = srv.Listen("127.0.0.1:0")
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Listen: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
	tr := &http.Transport{
		DisableCompression: true,
		MaxIdleConnsPerHost: 32,
	}
	client := &http.Client{
		Transport: tr,
		Timeout:   5 * time.Second,
	}
	t.Cleanup(func() {
		tr.CloseIdleConnections()
		_ = ln.Close()
		_ = srv.Close()
		<-done
	})
	return "http://" + ln.Addr().String(), client
}

func dialRaw(t *testing.T, baseURL string) (net.Conn, *bufio.Reader) {
	t.Helper()
	addr := strings.TrimPrefix(baseURL, "http://")
	c, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	t.Cleanup(func() { _ = c.Close() })
	return c, bufio.NewReader(c)
}

// ---------- Chain ----------

func TestChainOrderAndNilHandling(t *testing.T) {
	if middleware.Chain(nil, middleware.Recover()) != nil {
		t.Fatal("Chain(nil, ...) != nil")
	}
	var (
		mu    sync.Mutex
		order []string
		done  = make(chan struct{})
	)
	mk := func(tag string) middleware.Middleware {
		return func(next uhttp.Handler) uhttp.Handler {
			return uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
				mu.Lock()
				order = append(order, "before:"+tag)
				mu.Unlock()
				next.ServeHTTP(w, r)
				mu.Lock()
				order = append(order, "after:"+tag)
				mu.Unlock()
				if tag == "A" {
					close(done)
				}
			})
		}
	}
	base := uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		mu.Lock()
		order = append(order, "handler")
		mu.Unlock()
		_, _ = w.WriteString("ok")
	})
	h := middleware.Chain(base, nil, mk("A"), nil, mk("B"), mk("C"))
	url, client := startServer(t, h)
	resp, err := client.Get(url + "/")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	<-done

	mu.Lock()
	got := strings.Join(order, ",")
	mu.Unlock()
	want := "before:A,before:B,before:C,handler,after:C,after:B,after:A"
	if got != want {
		t.Fatalf("order = %q, want %q", got, want)
	}
}

func TestNilNextHandlers(t *testing.T) {
	mws := []middleware.Middleware{
		middleware.Recover(),
		middleware.Logger(nil),
		middleware.RequestID(),
		middleware.Timeout(time.Second),
		middleware.CORS(),
		middleware.Compress(),
	}
	for i, mw := range mws {
		if mw(nil) != nil {
			t.Fatalf("middleware[%d](nil) != nil", i)
		}
	}
}

// ---------- Recover ----------

func TestRecoverDefaultAndPartialWrite(t *testing.T) {
	mux := uhttp.NewServeMux()
	mux.HandleFunc("GET /ok", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		_, _ = w.WriteString("healthy")
	})
	mux.HandleFunc("GET /panic", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		panic("unexpected failure")
	})
	mux.HandleFunc("GET /partial", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		w.WriteHeader(uhttp.StatusOK)
		_, _ = w.WriteString("part1")
		panic("late panic")
	})
	mux.HandleFunc("GET /hijack-panic", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		c, err := w.Hijack()
		if err != nil {
			t.Errorf("Hijack: %v", err)
			return
		}
		_, _ = c.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\nraw!"))
		_ = c.Close()
		panic("post-hijack panic")
	})

	url, client := startServer(t, middleware.Chain(mux, middleware.Recover()))

	// 1. Panic before headers -> 500 Internal Server Error; connection stays usable.
	resp, err := client.Get(url + "/panic")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 500 {
		t.Fatalf("/panic status = %d, want 500", resp.StatusCode)
	}

	// 2. Subsequent keep-alive request works normally.
	resp, err = client.Get(url + "/ok")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "healthy" {
		t.Fatalf("/ok = %d %q, want 200 healthy", resp.StatusCode, body)
	}

	// 3. Panic after WriteHeader(200) must not clobber status with 500.
	resp, err = client.Get(url + "/partial")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "part1" {
		t.Fatalf("/partial = %d %q, want 200 part1", resp.StatusCode, body)
	}

	// 4. Panic after Hijack must not corrupt the hijacked stream.
	c, br := dialRaw(t, url)
	fmt.Fprintf(c, "GET /hijack-panic HTTP/1.1\r\nHost: x\r\n\r\n")
	rawResp, err := http.ReadResponse(br, &http.Request{Method: "GET"})
	if err != nil {
		t.Fatal(err)
	}
	rawBody, _ := io.ReadAll(rawResp.Body)
	rawResp.Body.Close()
	if rawResp.StatusCode != 200 || string(rawBody) != "raw!" {
		t.Fatalf("/hijack-panic = %d %q, want 200 raw!", rawResp.StatusCode, rawBody)
	}
}

func TestRecoverWithCustomHookAndStack(t *testing.T) {
	type panicInfo struct {
		val   any
		stack []byte
	}
	infoCh := make(chan panicInfo, 1)
	h := middleware.Chain(
		uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			panic(42)
		}),
		middleware.RecoverWith(middleware.RecoverConfig{
			CaptureStack: true,
			StackSize:    2048,
			OnPanic: func(w uhttp.ResponseWriter, r *uhttp.Request, v any, stack []byte) {
				infoCh <- panicInfo{val: v, stack: bytes.Clone(stack)}
				w.Header().Set("X-Recovered", "1")
				w.WriteHeader(uhttp.StatusInternalError)
				_, _ = w.WriteString("custom-500")
			},
		}),
	)
	url, client := startServer(t, h)
	resp, err := client.Get(url + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 500 || string(body) != "custom-500" || resp.Header.Get("X-Recovered") != "1" {
		t.Fatalf("resp = %d %q X-Recovered=%q", resp.StatusCode, body, resp.Header.Get("X-Recovered"))
	}
	info := <-infoCh
	if info.val != 42 {
		t.Fatalf("panic value = %v, want 42", info.val)
	}
	if !bytes.Contains(info.stack, []byte("TestRecoverWithCustomHookAndStack")) {
		t.Fatalf("stack missing caller frame:\n%s", info.stack)
	}
}

func TestRecoverRePanicsErrAbortHandler(t *testing.T) {
	var onPanicCalled atomic.Int32
	mux := uhttp.NewServeMux()
	mux.HandleFunc("GET /abort-uhttp", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		panic(uhttp.ErrAbortHandler)
	})
	mux.HandleFunc("GET /abort-stdlib", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		panic(http.ErrAbortHandler)
	})
	mux.HandleFunc("GET /ok", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		_, _ = w.WriteString("alive")
	})

	h := middleware.Chain(mux, middleware.RecoverWith(middleware.RecoverConfig{
		OnPanic: func(w uhttp.ResponseWriter, r *uhttp.Request, v any, stack []byte) {
			onPanicCalled.Add(1)
		},
	}))
	url, client := startServer(t, h)

	for _, path := range []string{"/abort-uhttp", "/abort-stdlib"} {
		c, br := dialRaw(t, url)
		_, _ = fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: x\r\n\r\n", path)
		if _, err := http.ReadResponse(br, &http.Request{Method: "GET"}); err == nil {
			t.Fatalf("%s: expected aborted connection, got HTTP response", path)
		}
	}
	if n := onPanicCalled.Load(); n != 0 {
		t.Fatalf("OnPanic called %d times for ErrAbortHandler, want 0", n)
	}

	resp, err := client.Get(url + "/ok")
	if err != nil {
		t.Fatalf("/ok after abort: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "alive" {
		t.Fatalf("/ok = %d %q, want 200 alive", resp.StatusCode, body)
	}
}

func TestCompressSwitchProtocolsPassthrough(t *testing.T) {
	h := middleware.Chain(
		uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			c, err := w.SwitchProtocols("demo")
			if err != nil {
				t.Errorf("SwitchProtocols: %v", err)
				return
			}
			_, _ = c.Write([]byte("switched-ok"))
			_ = c.Close()
		}),
		middleware.Compress(),
	)
	url, _ := startServer(t, h)
	c, br := dialRaw(t, url)
	_, _ = fmt.Fprintf(c, "GET /up HTTP/1.1\r\nHost: x\r\nAccept-Encoding: gzip\r\nConnection: Upgrade\r\nUpgrade: demo\r\n\r\n")
	resp, err := http.ReadResponse(br, &http.Request{Method: "GET"})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 101 {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
	tail, err := io.ReadAll(br)
	if err != nil || string(tail) != "switched-ok" {
		t.Fatalf("switched tail = (%q, %v), want switched-ok", tail, err)
	}
}

func TestCompressSendFileAndFlushModes(t *testing.T) {
	smallData := []byte("short-file")
	bigData := bytes.Repeat([]byte("compressible-sendfile-content-"), 128) // ~3.8 KiB
	smallPath := t.TempDir() + "/small.txt"
	bigPath := t.TempDir() + "/big.txt"
	if err := os.WriteFile(smallPath, smallData, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bigPath, bigData, 0o600); err != nil {
		t.Fatal(err)
	}

	mux := uhttp.NewServeMux()
	mux.HandleFunc("GET /flush-small", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.WriteString("")
		_, _ = w.WriteString("tiny-")
		_ = w.Flush()
		_, _ = w.WriteString("stream")
	})
	mux.HandleFunc("GET /flush-big", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write(bytes.Repeat([]byte("A"), 2048))
		_ = w.Flush()
		_, _ = w.WriteString("tail")
	})
	mux.HandleFunc("GET /sf-small", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		f, err := os.Open(smallPath)
		if err != nil {
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(smallData)))
		_, _ = w.SendFile(f, 0, int64(len(smallData)))
	})
	mux.HandleFunc("GET /sf-big-sized", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		f, err := os.Open(bigPath)
		if err != nil {
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.SendFile(f, 0, int64(len(bigData)))
	})
	mux.HandleFunc("GET /sf-big-unsized", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		f, err := os.Open(bigPath)
		if err != nil {
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.SendFile(f, 0, -1)
	})

	url, cli := startServer(t, middleware.Chain(mux, middleware.Compress()))

	doGet := func(path string) (string, []byte) {
		req, _ := http.NewRequest("GET", url+path, nil)
		req.Header.Set("Accept-Encoding", "gzip")
		resp, err := cli.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		ce := resp.Header.Get("Content-Encoding")
		if ce == "gzip" {
			gz, err := gzip.NewReader(bytes.NewReader(raw))
			if err != nil {
				t.Fatalf("%s gzip.NewReader: %v", path, err)
			}
			dec, err := io.ReadAll(gz)
			_ = gz.Close()
			if err != nil {
				t.Fatalf("%s gzip read: %v", path, err)
			}
			return ce, dec
		}
		return ce, raw
	}

	if ce, got := doGet("/flush-small"); ce != "" || string(got) != "tiny-stream" {
		t.Fatalf("/flush-small = (ce=%q, %q)", ce, got)
	}
	if ce, got := doGet("/flush-big"); ce != "gzip" || string(got) != strings.Repeat("A", 2048)+"tail" {
		t.Fatalf("/flush-big = (ce=%q, len=%d)", ce, len(got))
	}
	if ce, got := doGet("/sf-small"); ce != "" || !bytes.Equal(got, smallData) {
		t.Fatalf("/sf-small = (ce=%q, %q)", ce, got)
	}
	if ce, got := doGet("/sf-big-sized"); ce != "gzip" || !bytes.Equal(got, bigData) {
		t.Fatalf("/sf-big-sized = (ce=%q, len=%d)", ce, len(got))
	}
	if ce, got := doGet("/sf-big-unsized"); ce != "gzip" || !bytes.Equal(got, bigData) {
		t.Fatalf("/sf-big-unsized = (ce=%q, len=%d)", ce, len(got))
	}

	// Interim 1xx, pre-set Content-Encoding bypass, and WriteShared passthrough.
	mux2 := uhttp.NewServeMux()
	mux2.HandleFunc("GET /bypass-and-1xx", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		w.Header().Set("Link", "</a.css>; rel=preload")
		w.WriteHeader(103) // interim 1xx forwarded directly
		w.Header().Set("Content-Encoding", "identity")
		w.Header().Set("Content-Length", "4")
		sb := uio.AcquireBuffer(4)
		_, _ = sb.WriteString("abcd")
		var shared uio.SharedBuffer
		shared.InitOwned(sb)
		defer shared.Release()
		_, _ = w.WriteShared(&shared)
	})
	url2, cli2 := startServer(t, middleware.Chain(mux2, middleware.Compress()))
	req, _ := http.NewRequest("GET", url2+"/bypass-and-1xx", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := cli2.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(got) != "abcd" {
		t.Fatalf("/bypass-and-1xx = (%d, %q)", resp.StatusCode, got)
	}
}

// ---------- RequestID ----------

func TestRequestIDPropagationValidationAndGeneration(t *testing.T) {
	if middleware.GetRequestID(nil) != "" {
		t.Fatal("GetRequestID(nil) != empty")
	}
	if middleware.GetRequestID(context.Background()) != "" {
		t.Fatal("GetRequestID(Background) != empty")
	}

	var retainedIDs []string
	var mu sync.Mutex
	h := middleware.Chain(
		uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			id := middleware.GetRequestID(r.Context())
			mu.Lock()
			retainedIDs = append(retainedIDs, id)
			mu.Unlock()
			_, _ = w.WriteString(id)
		}),
		middleware.RequestID(),
	)
	url, client := startServer(t, h)

	// 1. Valid incoming ID is propagated and copied out of borrowed buffer.
	req, _ := http.NewRequest("GET", url+"/a", nil)
	req.Header.Set("X-Request-Id", "trace-abc-123")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b1, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.Header.Get("X-Request-Id") != "trace-abc-123" || string(b1) != "trace-abc-123" {
		t.Fatalf("propagated = hdr=%q body=%q", resp.Header.Get("X-Request-Id"), b1)
	}

	// 2. Missing incoming ID generates a unique ID on the same keep-alive conn.
	resp, err = client.Get(url + "/b")
	if err != nil {
		t.Fatal(err)
	}
	b2, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	id2 := resp.Header.Get("X-Request-Id")
	if id2 == "" || string(b2) != id2 || id2 == "trace-abc-123" {
		t.Fatalf("generated id2 = %q body=%q", id2, b2)
	}

	// 3. Invalid incoming IDs (whitespace, >128 bytes) are replaced with fresh IDs.
	for _, bad := range []string{"has space", strings.Repeat("x", 129)} {
		req, _ = http.NewRequest("GET", url+"/c", nil)
		req.Header.Set("X-Request-Id", bad)
		resp, err = client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		got := resp.Header.Get("X-Request-Id")
		if got == "" || got == bad || string(b) != got {
			t.Fatalf("bad incoming %q was not replaced: got=%q body=%q", bad, got, b)
		}
	}

	// Verify retained ID from request 1 was not mutated by subsequent keep-alive reuse.
	mu.Lock()
	firstRetained := retainedIDs[0]
	mu.Unlock()
	if firstRetained != "trace-abc-123" {
		t.Fatalf("retained ID mutated after keep-alive reuse: %q", firstRetained)
	}
}

func TestRequestIDWithCustomConfigAndIgnoreIncoming(t *testing.T) {
	var n atomic.Int32
	h := middleware.Chain(
		uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			_, _ = w.WriteString(middleware.GetRequestID(r.Context()))
		}),
		middleware.RequestIDWith(middleware.RequestIDConfig{
			Header:         "X-Correlation-Id",
			IgnoreIncoming: true,
			Generator: func() string {
				return fmt.Sprintf("custom-%d", n.Add(1))
			},
		}),
	)
	url, client := startServer(t, h)
	req, _ := http.NewRequest("GET", url+"/", nil)
	req.Header.Set("X-Correlation-Id", "client-spoof")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.Header.Get("X-Correlation-Id") != "custom-1" || string(body) != "custom-1" {
		t.Fatalf("got hdr=%q body=%q, want custom-1", resp.Header.Get("X-Correlation-Id"), body)
	}
}

// ---------- Timeout ----------

func TestTimeoutCooperativeDeadlineAndZeroPassthrough(t *testing.T) {
	// d <= 0 is a no-op passthrough.
	noop := middleware.Timeout(0)
	base := uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		if _, ok := r.Context().Deadline(); ok {
			t.Error("expected no deadline for Timeout(0)")
		}
		_, _ = w.WriteString("ok")
	})
	url0, client0 := startServer(t, noop(base))
	resp, err := client0.Get(url0 + "/")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("Timeout(0) status = %d, want 200", resp.StatusCode)
	}

	mux := uhttp.NewServeMux()
	mux.HandleFunc("GET /fast", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		if _, ok := r.Context().Deadline(); !ok {
			t.Error("expected deadline on r.Context()")
		}
		_, _ = w.WriteString("fast")
	})
	mux.HandleFunc("GET /expire-default", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		<-r.Context().Done()
		if !errors.Is(r.Context().Err(), context.DeadlineExceeded) {
			t.Errorf("ctx.Err() = %v, want DeadlineExceeded", r.Context().Err())
		}
		// Return without writing -> Timeout writes 504 Gateway Timeout.
	})
	mux.HandleFunc("GET /expire-custom", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		<-r.Context().Done()
		w.WriteHeader(uhttp.StatusServiceUnavailable)
		_, _ = w.WriteString("custom-timeout")
	})

	url, client := startServer(t, middleware.Chain(mux, middleware.Timeout(60*time.Millisecond)))

	resp, err = client.Get(url + "/fast")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "fast" {
		t.Fatalf("/fast = %d %q", resp.StatusCode, body)
	}

	resp, err = client.Get(url + "/expire-default")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 504 {
		t.Fatalf("/expire-default status = %d, want 504", resp.StatusCode)
	}

	resp, err = client.Get(url + "/expire-custom")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 503 || string(body) != "custom-timeout" {
		t.Fatalf("/expire-custom = %d %q, want 503 custom-timeout", resp.StatusCode, body)
	}
}

func TestTimeoutCancelsEarlyOnClientDisconnect(t *testing.T) {
	entered := make(chan string, 1)
	doneErr := make(chan error, 1)
	h := middleware.Chain(
		uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			entered <- middleware.GetRequestID(r.Context())
			<-r.Context().Done()
			doneErr <- r.Context().Err()
		}),
		middleware.RequestID(),
		middleware.Timeout(5*time.Second),
	)
	baseURL, _ := startServer(t, h)
	c, _ := dialRaw(t, baseURL)
	_, _ = io.WriteString(c, "GET /slow HTTP/1.1\r\nHost: x\r\nX-Request-Id: rid-cancel\r\n\r\n")

	if gotID := <-entered; gotID != "rid-cancel" {
		t.Fatalf("RequestID = %q, want rid-cancel", gotID)
	}
	start := time.Now()
	_ = c.Close()

	select {
	case err := <-doneErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ctx.Err() = %v, want context.Canceled (not DeadlineExceeded)", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("disconnect cancel took %v (should not wait for 5s Timeout)", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Timeout-wrapped handler did not cancel on client disconnect")
	}
}

// ---------- Logger ----------

func TestLoggerCapturesFieldsSkipSendFileSharedAndHijack(t *testing.T) {
	tmpFile, err := os.CreateTemp(t.TempDir(), "log-sendfile-*")
	if err != nil {
		t.Fatal(err)
	}
	filePayload := bytes.Repeat([]byte("F"), 128)
	if _, err := tmpFile.Write(filePayload); err != nil {
		t.Fatal(err)
	}
	tmpPath := tmpFile.Name()
	tmpFile.Close()

	var (
		mu      sync.Mutex
		entries []middleware.LogEntry
	)
	record := func(e middleware.LogEntry) {
		// Copy borrowed strings before storing past callback return.
		e.Path = strings.Clone(e.Path)
		e.RawQuery = strings.Clone(e.RawQuery)
		mu.Lock()
		entries = append(entries, e)
		mu.Unlock()
	}

	mux := uhttp.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		_, _ = w.WriteString("ok")
	})
	mux.HandleFunc("GET /implicit", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		// Verify Unwrap() exposes underlying writer.
		if uw, ok := w.(interface{ Unwrap() uhttp.ResponseWriter }); !ok || uw.Unwrap() == nil {
			t.Error("expected Unwrap() on logger ResponseWriter")
		}
		_, _ = w.Write([]byte("hi"))
		_ = w.Flush()
	})
	mux.HandleFunc("POST /explicit", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		w.WriteHeader(201)
		_, _ = w.WriteString("created!")
	})
	mux.HandleFunc("GET /file", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		f, err := os.Open(tmpPath)
		if err != nil {
			w.WriteHeader(500)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Length", "128")
		_, _ = w.SendFile(f, 0, 128)
	})
	mux.HandleFunc("GET /shared", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		sb := uio.NewSharedBuffer([]byte("shared-bytes"))
		defer sb.Release()
		w.Header().Set("Content-Length", "12")
		_, _ = w.WriteShared(sb)
	})
	mux.HandleFunc("GET /upgrade", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		c, err := w.SwitchProtocols("demo")
		if err != nil {
			t.Errorf("SwitchProtocols: %v", err)
			return
		}
		_, _ = c.Write([]byte("upgraded"))
		_ = c.Close()
	})
	mux.HandleFunc("GET /hijack", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		c, err := w.Hijack()
		if err != nil {
			t.Errorf("Hijack: %v", err)
			return
		}
		_, _ = c.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nhi"))
		_ = c.Close()
	})

	h := middleware.Chain(
		mux,
		middleware.RequestID(),
		middleware.LoggerWith(middleware.LoggerConfig{
			Output: record,
			Skip: func(r *uhttp.Request) bool {
				return string(r.URI.Path) == "/healthz"
			},
		}),
	)
	url, client := startServer(t, h)

	// Skipped route produces no log entry.
	resp, err := client.Get(url + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()

	// Implicit 200 with query + Write + Flush.
	req, _ := http.NewRequest("GET", url+"/implicit?a=1&b=2", nil)
	req.Header.Set("X-Request-Id", "req-log-1")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()

	// Explicit 201 via WriteString.
	resp, err = client.Post(url+"/explicit", "text/plain", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()

	// SendFile.
	resp, err = client.Get(url + "/file")
	if err != nil {
		t.Fatal(err)
	}
	fb, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(fb, filePayload) {
		t.Fatalf("/file body mismatch: %d bytes", len(fb))
	}

	// WriteShared.
	resp, err = client.Get(url + "/shared")
	if err != nil {
		t.Fatal(err)
	}
	sb, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(sb) != "shared-bytes" {
		t.Fatalf("/shared body = %q", sb)
	}

	// SwitchProtocols.
	c1, br1 := dialRaw(t, url)
	fmt.Fprintf(c1, "GET /upgrade HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: demo\r\n\r\n")
	upResp, err := http.ReadResponse(br1, &http.Request{Method: "GET"})
	if err != nil || upResp.StatusCode != 101 {
		t.Fatalf("/upgrade = %v, %v", upResp, err)
	}
	tail, _ := io.ReadAll(br1)
	if string(tail) != "upgraded" {
		t.Fatalf("/upgrade tail = %q", tail)
	}

	// Hijack.
	c2, br2 := dialRaw(t, url)
	fmt.Fprintf(c2, "GET /hijack HTTP/1.1\r\nHost: x\r\n\r\n")
	hjResp, err := http.ReadResponse(br2, &http.Request{Method: "GET"})
	if err != nil || hjResp.StatusCode != 200 {
		t.Fatalf("/hijack = %v, %v", hjResp, err)
	}
	_, _ = io.ReadAll(hjResp.Body)
	hjResp.Body.Close()

	// Wait briefly for server handler goroutines of raw connections to finish logging.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(entries)
		mu.Unlock()
		if n >= 6 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(entries) != 6 {
		t.Fatalf("logged %d entries, want 6: %+v", len(entries), entries)
	}
	byPath := make(map[string]middleware.LogEntry, len(entries))
	for _, e := range entries {
		byPath[e.Path] = e
	}
	if e, ok := byPath["/implicit"]; !ok || e.RawQuery != "a=1&b=2" ||
		e.Status != 200 || e.BytesWritten != 2 ||
		e.RequestID != "req-log-1" || !e.RemoteAddr.IsValid() {
		t.Fatalf("/implicit entry = %+v (ok=%v)", e, ok)
	}
	if e, ok := byPath["/explicit"]; !ok || e.Method != "POST" || e.Status != 201 || e.BytesWritten != 8 {
		t.Fatalf("/explicit entry = %+v (ok=%v)", e, ok)
	}
	if e, ok := byPath["/file"]; !ok || e.BytesWritten != 128 {
		t.Fatalf("/file entry = %+v (ok=%v)", e, ok)
	}
	if e, ok := byPath["/shared"]; !ok || e.BytesWritten != 12 {
		t.Fatalf("/shared entry = %+v (ok=%v)", e, ok)
	}
	if up, ok := byPath["/upgrade"]; !ok || !up.Hijacked {
		t.Fatalf("/upgrade entry = %+v (ok=%v), want Hijacked=true", up, ok)
	}
	if hj, ok := byPath["/hijack"]; !ok || !hj.Hijacked {
		t.Fatalf("/hijack entry = %+v (ok=%v), want Hijacked=true", hj, ok)
	}
}

func TestLoggerDefaultSlogAndPanicRecovery(t *testing.T) {
	// Logger(nil) uses slog.Default() and cleans up on downstream panic.
	h := middleware.Chain(
		uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			if string(r.URI.Path) == "/boom" {
				panic("log-boom")
			}
			_, _ = w.WriteString("ok")
		}),
		middleware.Recover(),
		middleware.Logger(nil),
	)
	url, client := startServer(t, h)

	resp, err := client.Get(url + "/ok")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("/ok status = %d", resp.StatusCode)
	}

	resp, err = client.Get(url + "/boom")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 500 {
		t.Fatalf("/boom status = %d, want 500", resp.StatusCode)
	}
}

// ---------- CORS ----------

func TestCORSDefaultWildcardAndPreflight(t *testing.T) {
	var handlerCalls atomic.Int32
	h := middleware.Chain(
		uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			handlerCalls.Add(1)
			_, _ = w.WriteString("data")
		}),
		middleware.CORS(),
	)
	url, client := startServer(t, h)

	// 1. No Origin -> no CORS headers added.
	resp, err := client.Get(url + "/api")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("unexpected ACAO without Origin: %q", resp.Header.Get("Access-Control-Allow-Origin"))
	}

	// 2. Simple request with Origin -> ACAO: *.
	req, _ := http.NewRequest("GET", url+"/api", nil)
	req.Header.Set("Origin", "https://web.example.com")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("ACAO = %q, want *", resp.Header.Get("Access-Control-Allow-Origin"))
	}

	// 3. Preflight OPTIONS -> 204, echoes requested headers, does not invoke handler.
	before := handlerCalls.Load()
	req, _ = http.NewRequest("OPTIONS", url+"/api", nil)
	req.Header.Set("Origin", "https://web.example.com")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "Authorization, Content-Type")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 204 {
		t.Fatalf("preflight status = %d, want 204", resp.StatusCode)
	}
	if handlerCalls.Load() != before {
		t.Fatal("preflight invoked downstream handler")
	}
	if resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("preflight ACAO = %q", resp.Header.Get("Access-Control-Allow-Origin"))
	}
	if resp.Header.Get("Access-Control-Allow-Headers") != "Authorization, Content-Type" {
		t.Fatalf("preflight ACAH = %q", resp.Header.Get("Access-Control-Allow-Headers"))
	}
	if !strings.Contains(resp.Header.Get("Access-Control-Allow-Methods"), "POST") {
		t.Fatalf("preflight ACAM = %q", resp.Header.Get("Access-Control-Allow-Methods"))
	}
}

func TestCORSWithExplicitOriginsCredentialsAndDynamicFunc(t *testing.T) {
	// Invalid config: wildcard + AllowCredentials must panic.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic for AllowOrigins=* with AllowCredentials=true")
			}
		}()
		middleware.CORSWith(middleware.CORSConfig{
			AllowOrigins:     []string{"*"},
			AllowCredentials: true,
		})
	}()

	var passthroughHits atomic.Int32
	h := middleware.Chain(
		uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			if r.Method == uhttp.MethodOptions {
				passthroughHits.Add(1)
			}
			_, _ = w.WriteString("ok")
		}),
		middleware.CORSWith(middleware.CORSConfig{
			AllowOrigins:     []string{"https://app.example.com"},
			AllowOriginFunc:  func(origin string) bool { return strings.HasSuffix(origin, ".trusted.dev") },
			AllowMethods:     []string{"GET", "POST"},
			AllowHeaders:     []string{"X-Token", "Content-Type"},
			ExposeHeaders:    []string{"X-Request-Id"},
			AllowCredentials: true,
			MaxAge:           10 * time.Minute,
		}),
	)
	url, client := startServer(t, h)

	// Allowed exact origin.
	req, _ := http.NewRequest("GET", url+"/data", nil)
	req.Header.Set("Origin", "https://app.example.com")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.Header.Get("Access-Control-Allow-Origin") != "https://app.example.com" ||
		resp.Header.Get("Access-Control-Allow-Credentials") != "true" ||
		resp.Header.Get("Access-Control-Expose-Headers") != "X-Request-Id" ||
		!strings.Contains(strings.Join(resp.Header.Values("Vary"), ","), "Origin") {
		t.Fatalf("unexpected headers for allowed origin: %v", resp.Header)
	}

	// Dynamic AllowOriginFunc preflight.
	req, _ = http.NewRequest("OPTIONS", url+"/data", nil)
	req.Header.Set("Origin", "https://sub.trusted.dev")
	req.Header.Set("Access-Control-Request-Method", "POST")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 204 ||
		resp.Header.Get("Access-Control-Allow-Origin") != "https://sub.trusted.dev" ||
		resp.Header.Get("Access-Control-Allow-Methods") != "GET, POST" ||
		resp.Header.Get("Access-Control-Allow-Headers") != "X-Token, Content-Type" ||
		resp.Header.Get("Access-Control-Max-Age") != "600" {
		t.Fatalf("unexpected preflight headers: status=%d hdr=%v", resp.StatusCode, resp.Header)
	}

	// Disallowed origin -> no ACAO on both simple and preflight requests.
	req, _ = http.NewRequest("GET", url+"/data", nil)
	req.Header.Set("Origin", "https://evil.example")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("disallowed origin received ACAO: %q", resp.Header.Get("Access-Control-Allow-Origin"))
	}

	req, _ = http.NewRequest("OPTIONS", url+"/data", nil)
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Access-Control-Request-Method", "POST")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 204 || resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("disallowed preflight = %d %v", resp.StatusCode, resp.Header)
	}

	// OptionsPassthrough=true forwards preflight to downstream handler.
	h2 := middleware.Chain(
		uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			passthroughHits.Add(1)
			w.WriteHeader(200)
			_, _ = w.WriteString("custom-options")
		}),
		middleware.CORSWith(middleware.CORSConfig{OptionsPassthrough: true}),
	)
	url2, client2 := startServer(t, h2)
	req, _ = http.NewRequest("OPTIONS", url2+"/", nil)
	req.Header.Set("Origin", "https://any.example")
	req.Header.Set("Access-Control-Request-Method", "DELETE")
	resp, err = client2.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "custom-options" || passthroughHits.Load() != 1 {
		t.Fatalf("OptionsPassthrough = %d %q hits=%d", resp.StatusCode, body, passthroughHits.Load())
	}
}

// ---------- Full-Stack Integration under Concurrency ----------

func TestFullMiddlewareStackConcurrent(t *testing.T) {
	var logged atomic.Int64
	mux := uhttp.NewServeMux()
	payload := strings.Repeat("hello uhttp middleware stack! ", 100) // ~3 KiB (> MinSize)
	mux.HandleFunc("GET /items/{id}", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.WriteString(r.PathValue("id") + ":" + middleware.GetRequestID(r.Context()) + ":" + payload)
	})
	mux.HandleFunc("GET /panic", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		panic("boom")
	})

	h := middleware.Chain(
		mux,
		middleware.RequestID(),
		middleware.Logger(func(e middleware.LogEntry) {
			if e.RequestID == "" {
				t.Errorf("missing RequestID in LogEntry for %s", e.Path)
			}
			logged.Add(1)
		}),
		middleware.Recover(),
		middleware.Timeout(2*time.Second),
		middleware.CORS(),
		middleware.Compress(),
	)
	url, client := startServer(t, h)

	const workers = 8
	const perWorker = 25
	var wg sync.WaitGroup
	wg.Add(workers)
	for g := range workers {
		go func(gid int) {
			defer wg.Done()
			for i := range perWorker {
				if i%10 == 9 {
					resp, err := client.Get(url + "/panic")
					if err != nil {
						t.Errorf("panic req: %v", err)
						return
					}
					_, _ = io.ReadAll(resp.Body)
					resp.Body.Close()
					if resp.StatusCode != 500 {
						t.Errorf("panic status = %d, want 500", resp.StatusCode)
					}
					continue
				}
				id := fmt.Sprintf("g%d-%d", gid, i)
				req, _ := http.NewRequest("GET", url+"/items/"+id, nil)
				req.Header.Set("Origin", "https://client.example")
				req.Header.Set("Accept-Encoding", "gzip")
				resp, err := client.Do(req)
				if err != nil {
					t.Errorf("get %s: %v", id, err)
					return
				}
				raw, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil {
					t.Errorf("read %s: %v", id, err)
					return
				}
				if resp.StatusCode != 200 || resp.Header.Get("Content-Encoding") != "gzip" ||
					resp.Header.Get("Access-Control-Allow-Origin") != "*" ||
					resp.Header.Get("X-Request-Id") == "" {
					t.Errorf("unexpected response for %s: status=%d hdr=%v", id, resp.StatusCode, resp.Header)
					return
				}
				gr, err := gzip.NewReader(bytes.NewReader(raw))
				if err != nil {
					t.Errorf("gzip reader %s: %v", id, err)
					return
				}
				plain, err := io.ReadAll(gr)
				_ = gr.Close()
				if err != nil {
					t.Errorf("gunzip %s: %v", id, err)
					return
				}
				wantPrefix := id + ":" + resp.Header.Get("X-Request-Id") + ":"
				if !strings.HasPrefix(string(plain), wantPrefix) || !strings.HasSuffix(string(plain), payload) {
					t.Errorf("body mismatch for %s", id)
				}
			}
		}(g)
	}
	wg.Wait()

	deadline := time.Now().Add(2 * time.Second)
	for logged.Load() < workers*perWorker && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := logged.Load(); got != workers*perWorker {
		t.Fatalf("logged = %d, want %d", got, workers*perWorker)
	}
}

// ---------- Allocation & Benchmark Checks ----------

type benchWriter struct {
	hdr    uhttp.Header
	status int
}

func (b *benchWriter) Header() *uhttp.Header                        { return &b.hdr }
func (b *benchWriter) WriteHeader(s int)                            { b.status = s }
func (b *benchWriter) Write(p []byte) (int, error)                  { return len(p), nil }
func (b *benchWriter) WriteString(s string) (int, error)            { return len(s), nil }
func (b *benchWriter) Flush() error                                 { return nil }
func (b *benchWriter) Status() int                                  { return b.status }
func (b *benchWriter) SendFile(*os.File, int64, int64) (int64, error) { return 0, nil }
func (b *benchWriter) WriteShared(sb *uio.SharedBuffer) (int, error) { return sb.Len(), nil }
func (b *benchWriter) Hijack() (uio.Conn, error)                    { return nil, uhttp.ErrUnsupported }
func (b *benchWriter) SwitchProtocols(string) (uio.Conn, error)     { return nil, uhttp.ErrUnsupported }

func TestMiddlewareHotPathAllocs(t *testing.T) {
	noop := uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		_, _ = w.WriteString("ok")
	})
	var bw benchWriter
	req := &uhttp.Request{
		Method: uhttp.MethodGet,
		URI:    uhttp.URI{Path: []byte("/ping")},
	}
	req.Header.Set("Origin", "https://app.example.com")

	// Recover + CORS(*) + Compress (non-gzip) + Logger(noop) must allocate 0 per call.
	h := middleware.Chain(
		noop,
		middleware.Recover(),
		middleware.Logger(func(middleware.LogEntry) {}),
		middleware.CORS(),
		middleware.Compress(),
	)
	allocs := testing.AllocsPerRun(200, func() {
		bw.hdr.Del("Access-Control-Allow-Origin")
		bw.status = 0
		h.ServeHTTP(&bw, req)
	})
	if allocs > 0 {
		t.Fatalf("hot-path allocs = %.1f, want 0", allocs)
	}
}

func BenchmarkMiddlewareStackPlain(b *testing.B) {
	noop := uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		_, _ = w.WriteString("ok")
	})
	h := middleware.Chain(
		noop,
		middleware.Recover(),
		middleware.Logger(func(middleware.LogEntry) {}),
		middleware.CORS(),
		middleware.Compress(),
	)
	var bw benchWriter
	req := &uhttp.Request{
		Method: uhttp.MethodGet,
		URI:    uhttp.URI{Path: []byte("/ping")},
	}
	req.Header.Set("Origin", "https://app.example.com")
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		bw.status = 0
		h.ServeHTTP(&bw, req)
	}
}
