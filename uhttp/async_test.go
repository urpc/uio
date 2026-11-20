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
	"bytes"
	"fmt"
	"io"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urpc/uio"
)

// testExec schedules async handlers in tests; one shared pool serves them all.
var testExec = uio.NewExecutor(0)

func TestAsyncGet(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{Executor: testExec})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET /a HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "hello" || resp.Header.Get("X-Path") != "/a" {
		t.Fatalf("body=%q path=%q", body, resp.Header.Get("X-Path"))
	}
}

func TestAsyncKeepAlive(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{Executor: testExec})
	c, br := dial(t, addr)
	for i := 0; i < 5; i++ {
		fmt.Fprintf(c, "GET /%d HTTP/1.1\r\nHost: x\r\n\r\n", i)
		resp := readResp(t, br, "GET")
		body, _ := io.ReadAll(resp.Body)
		if string(body) != "hello" || resp.Header.Get("X-Path") != fmt.Sprintf("/%d", i) {
			t.Fatalf("req %d: body=%q path=%q", i, body, resp.Header.Get("X-Path"))
		}
	}
}

// A body larger than the stream window, sent in chunks: the handler streams it
// with backpressure (the turn pauses the socket when the window fills).
func TestAsyncStreamingBody(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		fmt.Fprintf(w, "%d", n)
	})
	addr := startServer(t, h, Options{Executor: testExec, MaxBodyBytes: 4 << 20})
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(15 * time.Second))
	const size = 1 << 20 // 1 MiB > 256 KiB window
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", size)
	go func() {
		chunk := make([]byte, 64<<10)
		for sent := 0; sent < size; sent += len(chunk) {
			if _, err := c.Write(chunk); err != nil {
				return
			}
			time.Sleep(500 * time.Microsecond)
		}
	}()
	br := newBufio(c)
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != fmt.Sprintf("%d", size) {
		t.Fatalf("streamed %q bytes, want %d", body, size)
	}
}

// A slow async handler must not block other connections (off-turn dispatch).
func TestAsyncSlowHandlerDoesNotBlockOthers(t *testing.T) {
	var inSlow atomic.Int64
	release := make(chan struct{})
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		if string(r.URI.Path) == "/slow" {
			inSlow.Add(1)
			<-release
			w.Write([]byte("slow-done"))
		} else {
			w.Write([]byte("fast"))
		}
	})
	addr := startServer(t, h, Options{Executor: testExec})
	// Start a slow request.
	slow, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer slow.Close()
	_ = slow.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprintf(slow, "GET /slow HTTP/1.1\r\nHost: x\r\n\r\n")
	for inSlow.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	// A fast request on another connection must complete while slow is held.
	fast, br := dial(t, addr)
	fmt.Fprintf(fast, "GET /fast HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "fast" {
		t.Fatalf("fast body = %q (slow handler blocked the turn?)", body)
	}
	close(release)
	sbr := newBufio(slow)
	sresp := readResp(t, sbr, "GET")
	sbody, _ := io.ReadAll(sresp.Body)
	if string(sbody) != "slow-done" {
		t.Fatalf("slow body = %q", sbody)
	}
}

// Zero-copy receive: the handler splices the body to a file (buffered prefix +
// splice remainder for a body larger than the stream window).
func TestAsyncReceiveFile(t *testing.T) {
	pattern := bytes.Repeat([]byte("0123456789abcdef"), 64) // 1 KiB tile
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		f, err := os.CreateTemp("", "uhttp-recv-*")
		if err != nil {
			w.WriteHeader(500)
			return
		}
		defer os.Remove(f.Name())
		defer f.Close()
		n, err := r.ReceiveFile(f)
		if err != nil {
			w.WriteHeader(500)
			fmt.Fprintf(w, "recv err: %v", err)
			return
		}
		if _, err := f.Seek(0, 0); err != nil {
			w.WriteHeader(500)
			return
		}
		data, _ := io.ReadAll(f)
		if int64(len(data)) != n {
			w.WriteHeader(500)
			fmt.Fprintf(w, "len %d != %d", len(data), n)
			return
		}
		for i := range data {
			if data[i] != pattern[i%len(pattern)] {
				w.WriteHeader(500)
				fmt.Fprintf(w, "corrupt at %d", i)
				return
			}
		}
		fmt.Fprintf(w, "%d", n)
	})
	addr := startServer(t, h, Options{Executor: testExec, MaxBodyBytes: 4 << 20})
	c, br := dial(t, addr)
	payload := bytes.Repeat(pattern, 512) // 512 KiB > 256 KiB window
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", len(payload))
	if _, err := c.Write(payload); err != nil {
		t.Fatal(err)
	}
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != fmt.Sprintf("%d", len(payload)) {
		t.Fatalf("status=%d body=%q, want %d", resp.StatusCode, body, len(payload))
	}
}

// Async 100-continue happy path: the handler reads the body, which lazily sends
// the 100 Continue interim, then the client transmits and the body echoes.
func TestExpectAsyncContinue(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{Executor: testExec})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 4\r\nExpect: 100-continue\r\n\r\n")
	interim := readResp(t, br, "POST")
	if interim.StatusCode != 100 {
		t.Fatalf("interim status = %d, want 100", interim.StatusCode)
	}
	fmt.Fprintf(c, "data")
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "data" {
		t.Fatalf("body = %q, want data", body)
	}
}

// An async handler that answers without reading the body must not leave the
// unread body to be parsed as the next request (request smuggling).
func TestAsyncUnreadBodyNotSmuggled(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.WriteHeader(401) // reject without reading Body
		_, _ = w.WriteString("denied")
	})
	addr := startServer(t, h, Options{Executor: testExec})
	c, br := dial(t, addr)
	// Body larger than the stream window, with a smuggled request at the tail.
	body := append(bytes.Repeat([]byte("a"), 300000), []byte("GET /smuggled HTTP/1.1\r\nHost: x\r\n\r\n")...)
	fmt.Fprintf(c, "POST /upload HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	resp := readResp(t, br, "POST")
	io.ReadAll(resp.Body)
	if resp.StatusCode != 401 {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
	// The connection must close, not serve the smuggled request.
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := br.ReadByte(); err == nil {
		t.Fatal("unread async body was parsed as a second request (smuggling)")
	}
}

// A slow async handler must not be cut by the inbound-phase wake deadline
// (header/body timeout) firing a spurious 408 into its response.
func TestAsyncSlowHandlerNo408(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		time.Sleep(400 * time.Millisecond)
		_, _ = w.WriteString("ok")
	})
	addr := startServer(t, h, Options{Executor: testExec, HeaderTimeout: 200 * time.Millisecond})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != "ok" {
		t.Fatalf("status=%d body=%q, want 200 ok (no spurious 408)", resp.StatusCode, body)
	}
}

// An async handler blocked reading the body must be released when the client
// hangs up mid-body, not park forever (goroutine + window-buffer leak / DoS).
func TestAsyncBodyReadUnblocksOnClose(t *testing.T) {
	var returned atomic.Int64
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		returned.Add(1)
	})
	addr := startServer(t, h, Options{Executor: testExec})
	const n = 5
	for i := 0; i < n; i++ {
		c, _ := dial(t, addr)
		// Expect: 100-continue dispatches the handler before the body arrives,
		// so it parks reading the body when the client hangs up mid-transfer.
		fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 1000\r\nExpect: 100-continue\r\n\r\npartial")
		_ = c.Close() // hang up before the body is complete
	}
	deadline := time.Now().Add(3 * time.Second)
	for returned.Load() < n && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := returned.Load(); got < n {
		t.Fatalf("only %d/%d handlers returned; body Read leaked on close", got, n)
	}
}

// Pipelined requests on one async connection both get responses (finalize must
// parse the next request already inbound, not stall until another byte arrives).
func TestAsyncPipeline(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{Executor: testExec})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET /a HTTP/1.1\r\nHost: x\r\n\r\nGET /b HTTP/1.1\r\nHost: x\r\n\r\n")
	r1 := readResp(t, br, "GET")
	b1, _ := io.ReadAll(r1.Body)
	r2 := readResp(t, br, "GET")
	b2, _ := io.ReadAll(r2.Body)
	if r1.Header.Get("X-Path") != "/a" || r2.Header.Get("X-Path") != "/b" ||
		string(b1) != "hello" || string(b2) != "hello" {
		t.Fatalf("pipeline stalled: r1 path=%s r2 path=%s", r1.Header.Get("X-Path"), r2.Header.Get("X-Path"))
	}
}

// Reading an async body past its end reports io.EOF (io.Reader contract).
func TestAsyncBodyReadAfterEOF(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		buf := make([]byte, 4)
		_, _ = io.ReadFull(r.Body, buf)
		if _, err := r.Body.Read(buf); err != io.EOF {
			w.Header().Set("X-Err", "1")
		}
		w.Header().Set("Content-Length", "2")
		_, _ = w.WriteString("ok")
	})
	addr := startServer(t, h, Options{Executor: testExec})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 4\r\n\r\ndata")
	resp := readResp(t, br, "POST")
	io.ReadAll(resp.Body)
	if resp.Header.Get("X-Err") != "" {
		t.Fatal("Read after the body ended should report io.EOF")
	}
}

// A zero-copy splice receive must not be cut by the inbound body timeout: the
// handler owns the transfer once it claims the body (no spurious 408).
func TestAsyncSpliceSurvivesBodyTimeout(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		n, err := r.SpliceTo(io.Discard)
		if err != nil {
			w.WriteHeader(500)
			fmt.Fprintf(w, "err: %v", err)
			return
		}
		fmt.Fprintf(w, "%d", n)
	})
	addr := startServer(t, h, Options{Executor: testExec, MaxBodyBytes: 8 << 20, BodyTimeout: 50 * time.Millisecond})
	c, br := dial(t, addr)
	payload := bytes.Repeat([]byte("x"), 4<<20)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", len(payload))
	if _, err := c.Write(payload); err != nil {
		t.Fatal(err)
	}
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != fmt.Sprintf("%d", len(payload)) {
		t.Fatalf("status=%d body=%q (splice cut by body timeout?)", resp.StatusCode, body)
	}
}
