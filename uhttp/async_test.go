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
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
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

// writeBody sends size bytes of a fixed pattern in 64 KiB writes; the pattern
// lets a handler's sum check the bytes arrived whole and in order.
func writeBody(c net.Conn, size int) error {
	chunk := make([]byte, 64<<10)
	for i := range chunk {
		chunk[i] = byte(i % 251)
	}
	for sent := 0; sent < size; {
		n := min(len(chunk), size-sent)
		if _, err := c.Write(chunk[:n]); err != nil {
			return err
		}
		sent += n
	}
	return nil
}

// countingHandler reads the whole body and answers with its length; read, when
// set, receives the running count.
func countingHandler(started chan<- struct{}, read *atomic.Int64) Handler {
	return HandlerFunc(func(w ResponseWriter, r *Request) {
		if started != nil {
			started <- struct{}{}
		}
		buf := make([]byte, 32<<10)
		var n int64
		for {
			k, err := r.Body.Read(buf)
			n += int64(k)
			if read != nil {
				read.Store(n)
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				w.WriteHeader(StatusBadRequest)
				fmt.Fprintf(w, "%v", err)
				return
			}
		}
		fmt.Fprintf(w, "%d", n)
	})
}

// A body larger than the stream window reaches an async handler as it arrives:
// the handler starts with the head, not once the whole body is inbound.
func TestAsyncLargeBodyDispatchedAtHead(t *testing.T) {
	started := make(chan struct{}, 1)
	addr := startServer(t, countingHandler(started, nil), Options{Executor: testExec, MaxBodyBytes: 8 << 20})
	c, br := dial(t, addr)
	const size = 2 << 20
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", size)
	if err := writeBody(c, 64<<10); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("handler not started with 64 KiB of a 2 MiB body sent")
	}
	if err := writeBody(c, size-64<<10); err != nil {
		t.Fatal(err)
	}
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != fmt.Sprint(size) {
		t.Fatalf("status %d body %q, want 200 %d", resp.StatusCode, body, size)
	}
}

// A body within the stream window is delivered whole: the handler starts once
// all of it is inbound, so a slow client does not hold an executor worker.
func TestAsyncSmallBodyArrivesWhole(t *testing.T) {
	started := make(chan struct{}, 1)
	addr := startServer(t, countingHandler(started, nil), Options{Executor: testExec})
	c, br := dial(t, addr)
	const size = 100 << 10
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", size)
	if err := writeBody(c, size/2); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
		t.Fatal("handler started before a body within the window arrived whole")
	case <-time.After(200 * time.Millisecond):
	}
	if err := writeBody(c, size-size/2); err != nil {
		t.Fatal(err)
	}
	<-started
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != fmt.Sprint(size) {
		t.Fatalf("status %d body %q, want 200 %d", resp.StatusCode, body, size)
	}
}

// While the handler does not read, the connection holds at most the window and
// the read in flight: its reads pause, and the client's writes back up in TCP.
func TestAsyncUploadHeldByWindow(t *testing.T) {
	release := make(chan struct{})
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		<-release
		n, _ := io.Copy(io.Discard, r.Body)
		fmt.Fprintf(w, "%d", n)
	})
	srv, addr := startServerOf(t, h, Options{Executor: testExec, MaxBodyBytes: 64 << 20})
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	const size = 32 << 20
	head := fmt.Sprintf("POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", size)
	go func() {
		_, _ = io.WriteString(c, head)
		_ = writeBody(c, size)
	}()
	last := waitReadsSettle(t, srv)
	if held := int(last) - len(head); held > streamWindow+256<<10 {
		t.Fatalf("server took %d body bytes off the socket with the handler not reading (window %d)", held, streamWindow)
	}
	close(release)
	resp := readResp(t, bufio.NewReader(c), "POST")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != fmt.Sprint(size) {
		t.Fatalf("status %d body %q, want 200 %d", resp.StatusCode, body, size)
	}
}

// Over a layered connection a full window pauses the handler's delivery, and
// the stack stops pulling at DefaultDeliverBound, so the body holds only the
// window and a few delivery bounds — not MaxBodyBytes — and arrives whole once
// the handler reads.
func TestAsyncUploadOverLayers(t *testing.T) {
	release := make(chan struct{})
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		<-release
		n, _ := io.Copy(io.Discard, r.Body)
		fmt.Fprintf(w, "%d", n)
	})
	srv, addr := startServerOf(t, h, Options{Executor: testExec, MaxBodyBytes: 64 << 20}, uio.WithLayers(uio.PassThroughLayer))
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	const size = 32 << 20
	head := fmt.Sprintf("POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", size)
	go func() {
		_, _ = io.WriteString(c, head)
		_ = writeBody(c, size)
	}()
	last := waitReadsSettle(t, srv)
	if held := int(last) - len(head); held > streamWindow+512<<10 {
		t.Fatalf("layered upload held %d body bytes with the handler not reading (window %d)", held, streamWindow)
	}
	close(release)
	resp := readResp(t, bufio.NewReader(c), "POST")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != fmt.Sprint(size) {
		t.Fatalf("status %d body %q, want 200 %d", resp.StatusCode, body, size)
	}
}

// waitReadsSettle waits until the server's read count holds still — a
// connection's reads paused for a full window — and returns it.
func waitReadsSettle(t *testing.T, srv *Server) uint64 {
	t.Helper()
	var last uint64
	for stable, deadline := 0, time.Now().Add(10*time.Second); stable < 20; {
		if time.Now().After(deadline) {
			t.Fatal("server reads never settled")
		}
		time.Sleep(10 * time.Millisecond)
		if n := srv.Stats().BytesRead; n == last && n > 0 {
			stable++
		} else {
			last, stable = n, 0
		}
	}
	return last
}

// The turn finds the window full and the handler drains it before the turn's
// pause lands: the handler's resume came first, so the turn resumes after
// pausing, and the body keeps flowing instead of stalling for good.
func TestAsyncHoldAfterDrainResumes(t *testing.T) {
	full, proceed := make(chan struct{}), make(chan struct{})
	var once sync.Once
	hook := func() {
		once.Do(func() {
			close(full)
			<-proceed
		})
	}
	testHookAsyncHold.Store(&hook)
	t.Cleanup(func() { testHookAsyncHold.Store(nil) })

	startReading := make(chan struct{})
	var read atomic.Int64
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		<-startReading
		countingHandler(nil, &read).ServeHTTP(w, r)
	})
	addr := startServer(t, h, Options{Executor: testExec, MaxBodyBytes: 8 << 20})
	c, br := dial(t, addr)
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	const size = 4 << 20
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", size)
	go func() { _ = writeBody(c, size) }()

	<-full // the turn holds the window full, before its pause
	close(startReading)
	for read.Load() < streamWindow { // the handler drains the window and takes the pause back
		time.Sleep(time.Millisecond)
	}
	close(proceed)

	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != fmt.Sprint(size) {
		t.Fatalf("status %d body %q, want 200 %d", resp.StatusCode, body, size)
	}
}

// The handler returns while the turn holds a full window: the pause goes with
// the handler, and the connection — its body unread — closes after the reply.
func TestAsyncHandlerReturnsDuringHold(t *testing.T) {
	full, proceed := make(chan struct{}), make(chan struct{})
	var once sync.Once
	hook := func() {
		once.Do(func() {
			close(full)
			<-proceed
		})
	}
	testHookAsyncHold.Store(&hook)
	t.Cleanup(func() { testHookAsyncHold.Store(nil) })

	reject := make(chan struct{})
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		<-reject
		w.WriteHeader(401)
		_, _ = w.WriteString("denied")
	})
	addr := startServer(t, h, Options{Executor: testExec, MaxBodyBytes: 8 << 20})
	c, br := dial(t, addr)
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	const size = 4 << 20
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", size)
	go func() { _ = writeBody(c, size) }()

	<-full
	close(reject)
	resp := readResp(t, br, "POST")
	io.ReadAll(resp.Body)
	close(proceed)
	if resp.StatusCode != 401 {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := br.ReadByte(); err != io.EOF {
		t.Fatalf("after the reply: %v, want io.EOF (the connection closes)", err)
	}
}

// The handler returns while the connection's reads are paused for a full
// window: its completion releases the pause, so the turn finalizes and the
// connection, its body unread, closes after the reply.
func TestAsyncHandlerReturnsWhilePaused(t *testing.T) {
	reject := make(chan struct{})
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		<-reject
		w.WriteHeader(401)
		_, _ = w.WriteString("denied")
	})
	srv, addr := startServerOf(t, h, Options{Executor: testExec, MaxBodyBytes: 64 << 20})
	c, br := dial(t, addr)
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	const size = 32 << 20
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", size)
	go func() { _ = writeBody(c, size) }()
	waitReadsSettle(t, srv) // the window is full and the reads paused
	close(reject)
	resp := readResp(t, br, "POST")
	io.ReadAll(resp.Body)
	if resp.StatusCode != 401 {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := br.ReadByte(); err != io.EOF {
		t.Fatalf("after the reply: %v, want io.EOF (the connection closes)", err)
	}
}

// A streamed body that stops arriving fails the handler's read with
// ErrBodyTimeout; the handler still answers, and the connection then closes.
func TestAsyncBodyTimeout(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		_, err := io.Copy(io.Discard, r.Body)
		if errors.Is(err, ErrBodyTimeout) {
			w.WriteHeader(StatusRequestTimeout)
			return
		}
		fmt.Fprintf(w, "read: %v", err)
	})
	srv, addr := startServerOf(t, h, Options{Executor: testExec, MaxBodyBytes: 8 << 20, BodyTimeout: 200 * time.Millisecond})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", 1<<20)
	if err := writeBody(c, 100<<10); err != nil { // then stall
		t.Fatal(err)
	}
	resp := readResp(t, br, "POST")
	io.ReadAll(resp.Body)
	if resp.StatusCode != StatusRequestTimeout {
		t.Fatalf("status = %d, want 408", resp.StatusCode)
	}
	if srv.Stats().Timeouts == 0 {
		t.Fatal("body timeout not counted")
	}
	if _, err := br.ReadByte(); err == nil {
		t.Fatal("connection served more after a timed-out body")
	}
}

// A full window does not time the body out: the handler, not the client, is
// behind, and the clock restarts once it reads again.
func TestAsyncFullWindowDoesNotTimeOut(t *testing.T) {
	release := make(chan struct{})
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		<-release
		countingHandler(nil, nil).ServeHTTP(w, r)
	})
	addr := startServer(t, h, Options{Executor: testExec, MaxBodyBytes: 8 << 20, BodyTimeout: 100 * time.Millisecond})
	c, br := dial(t, addr)
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	const size = 4 << 20
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", size)
	go func() { _ = writeBody(c, size) }()
	time.Sleep(500 * time.Millisecond) // five timeouts' worth with the window full
	close(release)
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != fmt.Sprint(size) {
		t.Fatalf("status %d body %q, want 200 %d", resp.StatusCode, body, size)
	}
}

// With Expect: 100-continue the client waits for the interim before sending,
// so the body clock starts with the 100, not with the head.
func TestAsyncExpectBodyClockStartsAt100(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		time.Sleep(300 * time.Millisecond) // longer than BodyTimeout before the first read
		countingHandler(nil, nil).ServeHTTP(w, r)
	})
	addr := startServer(t, h, Options{Executor: testExec, MaxBodyBytes: 8 << 20, BodyTimeout: 100 * time.Millisecond})
	c, br := dial(t, addr)
	const size = 1 << 20
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\nExpect: 100-continue\r\n\r\n", size)
	if interim := readResp(t, br, "POST"); interim.StatusCode != 100 {
		t.Fatalf("interim status = %d, want 100", interim.StatusCode)
	}
	if err := writeBody(c, size); err != nil {
		t.Fatal(err)
	}
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != fmt.Sprint(size) {
		t.Fatalf("status %d body %q, want 200 %d", resp.StatusCode, body, size)
	}
}

// A request pipelined behind a streamed body is parsed once that body ends.
func TestAsyncPipelineAfterStreamedBody(t *testing.T) {
	addr := startServer(t, countingHandler(nil, nil), Options{Executor: testExec, MaxBodyBytes: 8 << 20})
	c, br := dial(t, addr)
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	const size = 1 << 20
	go func() {
		fmt.Fprintf(c, "POST /a HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", size)
		_ = writeBody(c, size)
		fmt.Fprintf(c, "POST /b HTTP/1.1\r\nHost: x\r\nContent-Length: 4\r\n\r\ndata")
	}()
	for _, want := range []string{fmt.Sprint(size), "4"} {
		resp := readResp(t, br, "POST")
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 || string(body) != want {
			t.Fatalf("status %d body %q, want 200 %s", resp.StatusCode, body, want)
		}
	}
}

// A body read whole returns its window's pooled blocks, so a keep-alive run of
// small uploads to an async handler does not allocate a fresh block for each.
// The bound leaves room for a race-enabled sync.Pool, which drops a share of
// what is put back.
func TestAsyncSmallBodiesReuseWindowBlocks(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Length", "2")
		_, _ = w.WriteString("ok")
	})
	addr := startServer(t, h, Options{Executor: testExec})
	c, br := dial(t, addr)
	msg := append([]byte("POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 1024\r\n\r\n"), bytes.Repeat([]byte("x"), 1024)...)
	roundTrip := func() {
		if _, err := c.Write(msg); err != nil {
			t.Fatal(err)
		}
		resp := readResp(t, br, "POST")
		_, _ = io.Copy(io.Discard, resp.Body)
	}
	for range 20 {
		roundTrip()
	}
	const n = 200
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range n {
		roundTrip()
	}
	runtime.ReadMemStats(&after)
	if per := (after.TotalAlloc - before.TotalAlloc) / n; per >= bodyBlockSize*3/4 {
		t.Fatalf("%d bytes allocated per 1 KiB upload: a window block per request", per)
	}
}

// patternReader yields size bytes of the writeBody pattern.
type patternReader struct{ left, off int }

func (r *patternReader) Read(p []byte) (int, error) {
	if r.left == 0 {
		return 0, io.EOF
	}
	n := min(len(p), r.left)
	for i := range p[:n] {
		p[i] = byte((r.off + i) % (64 << 10) % 251)
	}
	r.off += n
	r.left -= n
	return n, nil
}

// countingWriter counts what a handler has handed to the ResponseWriter.
type countingWriter struct {
	w ResponseWriter
	n *atomic.Int64
}

func (c countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n.Add(int64(n))
	return n, err
}

// waitSettled waits until n holds still and returns it.
func waitSettled(t *testing.T, n *atomic.Int64) int64 {
	t.Helper()
	var last int64 = -1
	for stable, deadline := 0, time.Now().Add(10*time.Second); stable < 20; {
		if time.Now().After(deadline) {
			t.Fatal("count never settled")
		}
		time.Sleep(10 * time.Millisecond)
		if v := n.Load(); v == last {
			stable++
		} else {
			last, stable = v, 0
		}
	}
	return last
}

// An async handler writing to a client that does not read waits for room: its
// writes stop near the response window plus what the sockets hold, instead of
// queueing the whole response in memory.
func TestAsyncWriteBackpressure(t *testing.T) {
	const size = 64 << 20
	var handed atomic.Int64
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Content-Length", fmt.Sprint(size))
		_, _ = io.Copy(countingWriter{w, &handed}, &patternReader{left: size})
	})
	addr := startServer(t, h, Options{Executor: testExec})
	c, br := dial(t, addr)
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	if got := waitSettled(t, &handed); got > 24<<20 {
		t.Fatalf("handler wrote %d of %d bytes to a client that is not reading", got, size)
	}
	resp := readResp(t, br, "GET")
	n, err := io.Copy(io.Discard, resp.Body)
	if err != nil || n != size {
		t.Fatalf("client read %d: %v", n, err)
	}
}

// A write waiting for room returns once the client goes away.
func TestAsyncWriteGateEndsOnClose(t *testing.T) {
	werr := make(chan error, 1)
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Content-Length", fmt.Sprint(64<<20))
		_, err := io.Copy(w, &patternReader{left: 64 << 20})
		werr <- err
	})
	addr := startServer(t, h, Options{Executor: testExec})
	c, _ := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	time.Sleep(200 * time.Millisecond) // the handler fills the window and waits
	_ = c.Close()
	select {
	case err := <-werr:
		if err == nil {
			t.Fatal("write to a closed connection succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a write waiting for room outlived the connection")
	}
}

// A client that stops reading is cut by the write deadline, which ends the wait.
func TestAsyncWriteGateEndsOnWriteTimeout(t *testing.T) {
	werr := make(chan error, 1)
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Content-Length", fmt.Sprint(64<<20))
		_, err := io.Copy(w, &patternReader{left: 64 << 20})
		werr <- err
	})
	addr := startServer(t, h, Options{Executor: testExec, WriteTimeout: 200 * time.Millisecond})
	c, _ := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	select {
	case err := <-werr:
		if err == nil {
			t.Fatal("write to a stalled client succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a write waiting for room outlived the write deadline")
	}
}

// The write deadline a lagging client arms during a gated response goes once
// the client catches up: the keep-alive connection then idles past
// WriteTimeout and serves the next request.
func TestAsyncGatedResponseThenIdlePastWriteTimeout(t *testing.T) {
	const size = 4 << 20
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Content-Length", fmt.Sprint(size))
		_, _ = io.Copy(w, &patternReader{left: size})
	})
	addr := startServer(t, h, Options{Executor: testExec, WriteTimeout: time.Second, IdleTimeout: 10 * time.Second})
	c, br := dial(t, addr)
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	for i := range 2 {
		fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		time.Sleep(100 * time.Millisecond) // lag: the handler fills the window and waits
		resp := readResp(t, br, "GET")
		if n, err := io.Copy(io.Discard, resp.Body); err != nil || n != size {
			t.Fatalf("response %d: %d bytes, %v", i, n, err)
		}
		time.Sleep(1300 * time.Millisecond) // idle: > WriteTimeout, < IdleTimeout
	}
}

// A large chunked response from an async handler goes out as several chunks
// and decodes whole.
func TestAsyncLargeChunkedResponse(t *testing.T) {
	const size = 8 << 20
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		_, _ = io.Copy(w, &patternReader{left: size})
	})
	addr := startServer(t, h, Options{Executor: testExec})
	c, br := dial(t, addr)
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	want, _ := io.ReadAll(&patternReader{left: size})
	got, err := io.ReadAll(resp.Body)
	if err != nil || !bytes.Equal(got, want) || len(resp.TransferEncoding) == 0 {
		t.Fatalf("chunked response: %d bytes, %v, encoding %v", len(got), err, resp.TransferEncoding)
	}
}

// A shared buffer larger than the response window goes once the queue drains,
// rather than waiting for room it can never have.
func TestAsyncWriteSharedLargerThanWindow(t *testing.T) {
	data, _ := io.ReadAll(&patternReader{left: 4 * responseWindow})
	sb := uio.NewSharedBuffer(data)
	t.Cleanup(sb.Release)
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Content-Length", fmt.Sprint(2*len(data)))
		_, _ = w.WriteShared(sb)
		_, _ = w.WriteShared(sb)
	})
	addr := startServer(t, h, Options{Executor: testExec})
	c, br := dial(t, addr)
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	got, err := io.ReadAll(resp.Body)
	if err != nil || !bytes.Equal(got, append(append([]byte(nil), data...), data...)) {
		t.Fatalf("shared response: %d bytes, %v", len(got), err)
	}
}

// On a connection that reads a file into memory to send it — a layered one
// here, any connection on the stdio backend — an async handler's SendFile of a
// range longer than the queue's room goes in pieces instead of failing.
func TestAsyncSendFileInPieces(t *testing.T) {
	const size = 16 << 20
	data, _ := io.ReadAll(&patternReader{left: size})
	file := t.TempDir() + "/file"
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		f, err := os.Open(file)
		if err != nil {
			w.WriteHeader(500)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Length", fmt.Sprint(size))
		count := int64(size)
		if string(r.URI.Path) == "/to-end" {
			count = -1
		}
		if _, err := w.SendFile(f, 0, count); err != nil {
			t.Errorf("SendFile: %v", err)
		}
	})
	_, addr := startServerOf(t, h, Options{Executor: testExec}, uio.WithLayers(uio.PassThroughLayer))
	for _, path := range []string{"/", "/to-end"} {
		c, br := dial(t, addr)
		_ = c.SetDeadline(time.Now().Add(20 * time.Second))
		fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: x\r\n\r\n", path)
		resp := readResp(t, br, "GET")
		got, err := io.ReadAll(resp.Body)
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("%s: %d bytes, %v", path, len(got), err)
		}
	}
}

// An async handler's SendFile waits for room as its writes do: with the client
// not reading, the handler stops near the window plus what the sockets hold
// instead of queueing every range — read into memory on a layered connection,
// held as file ranges on a plain one.
func TestAsyncSendFileWaitsForRoom(t *testing.T) {
	const piece, count = 2 << 20, 32
	data, _ := io.ReadAll(&patternReader{left: piece})
	file := t.TempDir() + "/file"
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	var handed atomic.Int64
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		f, err := os.Open(file)
		if err != nil {
			w.WriteHeader(500)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Length", fmt.Sprint(piece*count))
		for range count {
			n, err := w.SendFile(f, 0, piece)
			handed.Add(n)
			if err != nil {
				return
			}
		}
	})
	for _, layered := range []bool{false, true} {
		var lopts []uio.ListenOption
		if layered {
			lopts = append(lopts, uio.WithLayers(uio.PassThroughLayer))
		}
		handed.Store(0)
		_, addr := startServerOf(t, h, Options{Executor: testExec}, lopts...)
		c, br := dial(t, addr)
		_ = c.SetDeadline(time.Now().Add(30 * time.Second))
		fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		if got := waitSettled(t, &handed); got > 24<<20 {
			t.Fatalf("layered=%v: handler sent %d of %d bytes to a client that is not reading", layered, got, piece*count)
		}
		resp := readResp(t, br, "GET")
		if n, err := io.Copy(io.Discard, resp.Body); err != nil || n != piece*count {
			t.Fatalf("layered=%v: client read %d: %v", layered, n, err)
		}
	}
}

// Bytes a client pipelines behind a request whose response is still pending
// wait for that response; the server reads at most a head's worth of them,
// not MaxInboundBuffered per connection — from the Executor and deferred.
func TestReadAheadBehindPendingResponseBounded(t *testing.T) {
	for _, deferred := range []bool{false, true} {
		release := make(chan struct{})
		h := HandlerFunc(func(w ResponseWriter, r *Request) {
			if deferred {
				resume := w.Defer()
				go func() {
					<-release
					_, _ = w.WriteString("ok")
					resume()
				}()
				return
			}
			<-release
			_, _ = w.WriteString("ok")
		})
		opts := Options{MaxBodyBytes: 64 << 20}
		if !deferred {
			opts.Executor = testExec
		}
		srv, addr := startServerOf(t, h, opts)
		c, br := dial(t, addr)
		_ = c.SetDeadline(time.Now().Add(30 * time.Second))
		go func() {
			fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
			_ = writeBody(c, 48<<20) // junk pipelined behind the request
		}()
		if read := waitReadsSettle(t, srv); read > 1<<20 {
			t.Fatalf("deferred=%v: server read %d MiB behind a pending response", deferred, read>>20)
		}
		close(release)
		resp := readResp(t, br, "GET")
		if body, _ := io.ReadAll(resp.Body); string(body) != "ok" {
			t.Fatalf("deferred=%v: body %q", deferred, body)
		}
	}
}

// Pipelined requests behind a slow response are all served, in order, even
// when they exceed the read-ahead bound and pause the input on the way.
func TestPipelinedBehindSlowResponseAllServed(t *testing.T) {
	const n = 100
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		if r.Header.Get("X-First") != "" {
			time.Sleep(200 * time.Millisecond)
		}
		w.Header().Set("X-Seq", r.Header.Get("X-Seq"))
		_, _ = w.WriteString("ok")
	})
	addr := startServer(t, h, Options{Executor: testExec})
	c, br := dial(t, addr)
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	pad := strings.Repeat("p", 1024)
	go func() {
		for i := range n {
			fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\nX-Seq: %d\r\nX-Pad: %s\r\n", i, pad)
			if i == 0 {
				fmt.Fprintf(c, "X-First: 1\r\n")
			}
			fmt.Fprintf(c, "\r\n")
		}
	}()
	for i := range n {
		resp := readResp(t, br, "GET")
		io.ReadAll(resp.Body)
		if got := resp.Header.Get("X-Seq"); got != fmt.Sprint(i) {
			t.Fatalf("response %d: X-Seq = %q", i, got)
		}
	}
}

// The response completes between the turn finding read-ahead over the bound
// and pausing for it: its release came first, so the turn takes the pause back
// and the connection goes on to serve the next request instead of stalling.
func TestReadAheadHoldAfterCompletionResumes(t *testing.T) {
	over, proceed := make(chan struct{}), make(chan struct{})
	var once sync.Once
	hook := func() { once.Do(func() { close(over); <-proceed }) }
	testHookReadAhead.Store(&hook)
	t.Cleanup(func() { testHookReadAhead.Store(nil) })

	release := make(chan struct{})
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		<-release
		_, _ = w.WriteString("ok")
	})
	addr := startServer(t, h, Options{Executor: testExec})
	c, br := dial(t, addr)
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	const behind = 100
	pad := strings.Repeat("p", 1024)
	go func() {
		fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		for range behind { // valid requests pipelined past the bound
			fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\nX-Pad: %s\r\n\r\n", pad)
		}
	}()
	<-over         // the turn is about to pause for read-ahead
	close(release) // the handler completes and releases inside the gap
	resp := readResp(t, br, "GET")
	io.ReadAll(resp.Body)
	time.Sleep(20 * time.Millisecond) // let the completion's release land
	close(proceed)
	for i := range behind {
		resp := readResp(t, br, "GET")
		if body, _ := io.ReadAll(resp.Body); string(body) != "ok" {
			t.Fatalf("pipelined request %d after the gap: body %q, want ok", i, body)
		}
	}
}

// writeChunkedBody sends size bytes as 64 KiB chunks and the closing chunk.
func writeChunkedBody(c net.Conn, size int) {
	chunk := make([]byte, 64<<10)
	for sent := 0; sent < size; sent += len(chunk) {
		n := min(len(chunk), size-sent)
		fmt.Fprintf(c, "%x\r\n", n)
		_, _ = c.Write(chunk[:n])
		_, _ = io.WriteString(c, "\r\n")
	}
	_, _ = io.WriteString(c, "0\r\n\r\n")
}

// A chunked upload streams to an async handler as it arrives: with the handler
// not reading, the server holds the window and a few delivery bounds, not the
// whole body.
func TestAsyncChunkedUploadHeldByWindow(t *testing.T) {
	release := make(chan struct{})
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		<-release
		n, _ := io.Copy(io.Discard, r.Body)
		fmt.Fprintf(w, "%d", n)
	})
	srv, addr := startServerOf(t, h, Options{Executor: testExec, MaxBodyBytes: 64 << 20})
	c, br := dial(t, addr)
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	const size = 32 << 20
	go func() {
		fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
		writeChunkedBody(c, size)
	}()
	if last := waitReadsSettle(t, srv); last > streamWindow+512<<10 {
		t.Fatalf("server read %d bytes of a chunked body with the handler not reading (window %d)", last, streamWindow)
	}
	close(release)
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != fmt.Sprint(size) {
		t.Fatalf("status %d body %q, want 200 %d", resp.StatusCode, body, size)
	}
}

// A chunked body with extensions and trailers decodes for an async handler,
// and its trailers are readable once the body ends.
func TestAsyncChunkedExtensionsTrailers(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("X-Trailer", r.Trailer.Get("X-Checksum"))
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		_, _ = w.Write(body)
	})
	addr := startServer(t, h, Options{Executor: testExec})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\nTrailer: X-Checksum\r\n\r\n")
	fmt.Fprintf(c, "5;name=val\r\nhello\r\n6\r\n world\r\n0\r\nX-Checksum: sum123\r\n\r\n")
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "hello world" || resp.Header.Get("X-Trailer") != "sum123" {
		t.Fatalf("body %q trailer %q", body, resp.Header.Get("X-Trailer"))
	}
}

// A chunked body past MaxBodyBytes fails the async handler's read; it may still
// answer, and the connection closes afterwards.
func TestAsyncChunkedTooLarge(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		_, err := io.Copy(io.Discard, r.Body)
		if errors.Is(err, ErrBodyTooLarge) {
			w.WriteHeader(StatusContentTooLarge)
			return
		}
		fmt.Fprintf(w, "read: %v", err)
	})
	addr := startServer(t, h, Options{Executor: testExec, MaxBodyBytes: 100 << 10})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
	writeChunkedBody(c, 1<<20)
	resp := readResp(t, br, "POST")
	io.ReadAll(resp.Body)
	if resp.StatusCode != StatusContentTooLarge {
		t.Fatalf("status = %d, want 413", resp.StatusCode)
	}
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := br.ReadByte(); err == nil {
		t.Fatal("connection served more after an oversize chunked body")
	}
}

// Malformed chunked framing fails the async handler's read with ErrChunked.
func TestAsyncChunkedMalformed(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		_, err := io.Copy(io.Discard, r.Body)
		if errors.Is(err, ErrChunked) {
			w.WriteHeader(StatusBadRequest)
			return
		}
		fmt.Fprintf(w, "read: %v", err)
	})
	addr := startServer(t, h, Options{Executor: testExec})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
	fmt.Fprintf(c, "5\r\nhelloXX") // data not followed by CRLF
	resp := readResp(t, br, "POST")
	io.ReadAll(resp.Body)
	if resp.StatusCode != StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
}

// With Expect: 100-continue a chunked request is dispatched at the head and the
// interim goes out on the handler's first read.
func TestAsyncChunkedExpectContinue(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		_, _ = w.Write(body)
	})
	addr := startServer(t, h, Options{Executor: testExec})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\nExpect: 100-continue\r\n\r\n")
	if interim := readResp(t, br, "POST"); interim.StatusCode != 100 {
		t.Fatalf("interim status = %d, want 100", interim.StatusCode)
	}
	fmt.Fprintf(c, "5\r\nhello\r\n0\r\n\r\n")
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "hello" {
		t.Fatalf("body = %q", body)
	}
}

// A chunked body that stops arriving fails the async handler's read with
// ErrBodyTimeout.
func TestAsyncChunkedBodyTimeout(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		_, err := io.Copy(io.Discard, r.Body)
		if errors.Is(err, ErrBodyTimeout) {
			w.WriteHeader(StatusRequestTimeout)
			return
		}
		fmt.Fprintf(w, "read: %v", err)
	})
	addr := startServer(t, h, Options{Executor: testExec, BodyTimeout: 200 * time.Millisecond})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
	fmt.Fprintf(c, "5\r\nhello\r\n") // then silence
	resp := readResp(t, br, "POST")
	io.ReadAll(resp.Body)
	if resp.StatusCode != StatusRequestTimeout {
		t.Fatalf("status = %d, want 408", resp.StatusCode)
	}
}

// A request pipelined behind a streamed chunked body is served after it.
func TestAsyncChunkedPipelineAfter(t *testing.T) {
	addr := startServer(t, countingHandler(nil, nil), Options{Executor: testExec})
	c, br := dial(t, addr)
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	go func() {
		fmt.Fprintf(c, "POST /a HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
		writeChunkedBody(c, 1<<20)
		fmt.Fprintf(c, "POST /b HTTP/1.1\r\nHost: x\r\nContent-Length: 4\r\n\r\ndata")
	}()
	for _, want := range []string{fmt.Sprint(1 << 20), "4"} {
		resp := readResp(t, br, "POST")
		body, _ := io.ReadAll(resp.Body)
		if string(body) != want {
			t.Fatalf("body %q, want %s", body, want)
		}
	}
}

// An async handler that leaves a chunked body unread closes the connection
// after its reply, so the unread framing is never parsed as a request.
func TestAsyncChunkedUnreadBodyCloses(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("ok") // does not read r.Body
	})
	addr := startServer(t, h, Options{Executor: testExec})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
	writeChunkedBody(c, 1<<20)
	resp := readResp(t, br, "POST")
	io.ReadAll(resp.Body)
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := br.ReadByte(); err != io.EOF {
		t.Fatalf("after the reply: %v, want io.EOF", err)
	}
}

// A MaxOutboundBuffered below the response window bounds the gate instead: an
// async handler's large writes go in pieces that fit the limit and wait for
// room, rather than being refused with ErrOutboundOverflow — on a plain and a
// layered connection, for a sized, a chunked and a file response.
func TestAsyncWritesFitOutboundLimit(t *testing.T) {
	const size = 4 << 20
	data, _ := io.ReadAll(&patternReader{left: size})
	file := t.TempDir() + "/file"
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	werr := make(chan error, 1)
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		var err error
		switch string(r.URI.Path) {
		case "/write":
			w.Header().Set("Content-Length", fmt.Sprint(size))
			_, err = w.Write(data)
		case "/chunked":
			_, err = w.Write(data)
		case "/file":
			var f *os.File
			if f, err = os.Open(file); err == nil {
				w.Header().Set("Content-Length", fmt.Sprint(size))
				_, err = w.SendFile(f, 0, size)
				_ = f.Close()
			}
		}
		werr <- err
	})
	for _, layered := range []bool{false, true} {
		srv := NewServer(Options{Handler: h, Executor: testExec})
		srv.Events().MaxOutboundBuffered = 256 << 10
		var lopts []uio.ListenOption
		if layered {
			lopts = append(lopts, uio.WithLayers(uio.PassThroughLayer))
		}
		addr := serveLocal(t, srv, lopts...)
		for _, path := range []string{"/write", "/chunked", "/file"} {
			c, br := dial(t, addr)
			_ = c.SetDeadline(time.Now().Add(20 * time.Second))
			fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: x\r\n\r\n", path)
			resp := readResp(t, br, "GET")
			got, err := io.ReadAll(resp.Body)
			if herr := <-werr; herr != nil || err != nil || !bytes.Equal(got, data) {
				t.Fatalf("layered=%v %s: handler %v; client read %d bytes, %v", layered, path, herr, len(got), err)
			}
		}
	}
}

// A handler on the turn never waits for room: its writes queue as before.
func TestSyncWriteNotGated(t *testing.T) {
	done := make(chan struct{})
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Content-Length", fmt.Sprint(16<<20))
		_, _ = io.Copy(w, &patternReader{left: 16 << 20})
		close(done)
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a handler on the turn waited for a client that is not reading")
	}
	resp := readResp(t, br, "GET")
	if n, err := io.Copy(io.Discard, resp.Body); err != nil || n != 16<<20 {
		t.Fatalf("client read %d: %v", n, err)
	}
}

// A deferred response's completer never waits for room either: it may run on
// any goroutine, another connection's turn included.
func TestDeferredWriteNotGated(t *testing.T) {
	done := make(chan struct{})
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		resume := w.Defer()
		if resume == nil {
			w.WriteHeader(StatusInternalError)
			return
		}
		go func() {
			w.Header().Set("Content-Length", fmt.Sprint(16<<20))
			_, _ = io.Copy(w, &patternReader{left: 16 << 20})
			close(done)
			resume()
		}()
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a deferred response's completer waited for a client that is not reading")
	}
	resp := readResp(t, br, "GET")
	if n, err := io.Copy(io.Discard, resp.Body); err != nil || n != 16<<20 {
		t.Fatalf("client read %d: %v", n, err)
	}
}

// A handler on the turn can send a regular file larger than MaxOutboundBuffered
// whole on layered and stdio connections alike (admitted lazily while the queue
// is under the limit); a second SendFile while the queue is already full is
// still refused with ErrOutboundOverflow.
func TestSyncSendFileLongRangeAdmittedAndOverflowEnforced(t *testing.T) {
	const size = 8 << 20
	data, _ := io.ReadAll(&patternReader{left: size})
	file := t.TempDir() + "/file"
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	resCh := make(chan [2]error, 1)
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		f, err := os.Open(file)
		if err != nil {
			w.WriteHeader(500)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Length", fmt.Sprint(size))
		n, err1 := w.SendFile(f, 0, size)
		if err1 == nil && n != size {
			err1 = fmt.Errorf("SendFile = %d, want %d", n, size)
		}
		// While the 8 MiB file is queued under the 64 KiB limit, a follow-up
		// SendFile must be refused with ErrOutboundOverflow.
		_, err2 := w.SendFile(f, 0, 1)
		resCh <- [2]error{err1, err2}
	})
	srv := NewServer(Options{Handler: h})
	srv.Events().MaxOutboundBuffered = 64 << 10
	go func() { _ = srv.Serve() }()
	t.Cleanup(func() { _ = srv.Close() })
	var ln uio.Listener
	deadline := time.Now().Add(5 * time.Second)
	for {
		var err error
		ln, err = srv.Listen("127.0.0.1:0", uio.WithLayers(uio.PassThroughLayer))
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Listen: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
	c, br := dial(t, ln.Addr().String())
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	got, err := io.ReadAll(resp.Body)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("response: %d bytes, %v", len(got), err)
	}
	res := <-resCh
	if res[0] != nil {
		t.Fatalf("first SendFile on the turn: %v, want nil", res[0])
	}
	if !errors.Is(res[1], uio.ErrOutboundOverflow) {
		t.Fatalf("second SendFile on full queue: %v, want ErrOutboundOverflow", res[1])
	}
}

// A chunked request whose chunk header declares more than MaxBodyBytes fails
// before any excess byte is delivered to the handler; cumulative chunks past
// MaxBodyBytes never deliver more than MaxBodyBytes either.
func TestAsyncChunkedOversizeRejectsBeforeDelivery(t *testing.T) {
	const limit = 100 << 10
	t.Run("declared-single-chunk", func(t *testing.T) {
		gotBytes := make(chan int64, 1)
		h := HandlerFunc(func(w ResponseWriter, r *Request) {
			n, err := io.Copy(io.Discard, r.Body)
			gotBytes <- n
			if errors.Is(err, ErrBodyTooLarge) {
				w.WriteHeader(StatusContentTooLarge)
				return
			}
			fmt.Fprintf(w, "err=%v", err)
		})
		addr := startServer(t, h, Options{Executor: testExec, MaxBodyBytes: limit})
		c, br := dial(t, addr)
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		// Send only the oversized chunk-size line and a few bytes; the server
		// must reject immediately without waiting for the rest of the chunk.
		fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\nabcd", limit+1)
		resp := readResp(t, br, "POST")
		_, _ = io.Copy(io.Discard, resp.Body)
		if resp.StatusCode != StatusContentTooLarge {
			t.Fatalf("status = %d, want 413", resp.StatusCode)
		}
		if n := <-gotBytes; n != 0 {
			t.Fatalf("handler received %d bytes for oversized single chunk, want 0", n)
		}
	})

	t.Run("cumulative-never-exceeds-limit", func(t *testing.T) {
		gotBytes := make(chan int64, 1)
		h := HandlerFunc(func(w ResponseWriter, r *Request) {
			n, err := io.Copy(io.Discard, r.Body)
			gotBytes <- n
			if errors.Is(err, ErrBodyTooLarge) {
				w.WriteHeader(StatusContentTooLarge)
				return
			}
			fmt.Fprintf(w, "err=%v", err)
		})
		addr := startServer(t, h, Options{Executor: testExec, MaxBodyBytes: limit})
		c, br := dial(t, addr)
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		go func() {
			fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
			writeChunkedBody(c, 256<<10)
		}()
		resp := readResp(t, br, "POST")
		_, _ = io.Copy(io.Discard, resp.Body)
		if resp.StatusCode != StatusContentTooLarge {
			t.Fatalf("status = %d, want 413", resp.StatusCode)
		}
		if n := <-gotBytes; n > limit {
			t.Fatalf("handler received %d bytes, exceeded MaxBodyBytes %d", n, limit)
		}
	})
}

// A response whose serialized head plus half-window piece exceeds
// MaxOutboundBuffered still completes without ErrOutboundOverflow for both
// fixed-length and chunked async responses: the head flushes separately first.
func TestAsyncLargeHeaderSmallOutboundLimit(t *testing.T) {
	const (
		outLimit = 32 << 10
		bodySize = 128 << 10
	)
	pad := strings.Repeat("h", 4<<10)
	wantBody, _ := io.ReadAll(&patternReader{left: bodySize})
	for _, tc := range []struct {
		name    string
		chunked bool
	}{
		{"fixed", false},
		{"chunked", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeErr := make(chan error, 1)
			h := HandlerFunc(func(w ResponseWriter, r *Request) {
				// ~20 KiB response head (> outLimit/2 = 16 KiB).
				for i := range 5 {
					w.Header().Set(fmt.Sprintf("X-Pad-%d", i), pad)
				}
				if !tc.chunked {
					w.Header().Set("Content-Length", fmt.Sprint(bodySize))
				}
				_, err := w.Write(wantBody)
				writeErr <- err
			})
			srv := NewServer(Options{Handler: h, Executor: testExec})
			srv.Events().MaxOutboundBuffered = outLimit
			addr := serveLocal(t, srv)
			c, br := dial(t, addr)
			_ = c.SetDeadline(time.Now().Add(10 * time.Second))
			fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
			resp := readResp(t, br, "GET")
			got, err := io.ReadAll(resp.Body)
			if err != nil || !bytes.Equal(got, wantBody) {
				t.Fatalf("body: %d bytes, err=%v", len(got), err)
			}
			if err := <-writeErr; err != nil {
				t.Fatalf("handler Write failed: %v", err)
			}
		})
	}
}

// SendFile on an async layered connection streams a synthetic zero-size file
// (such as Linux /proc/cpuinfo) to EOF when its content exceeds the connection
// outbound budget.
func TestAsyncSendFileSyntheticFileToEOF(t *testing.T) {
	const path = "/proc/cpuinfo"
	sample, err := os.ReadFile(path)
	if err != nil || len(sample) <= 1024 {
		t.Skip("synthetic /proc/cpuinfo unavailable")
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Size() != 0 {
		t.Skip("/proc/cpuinfo is not zero-sized")
	}
	sentN := make(chan int64, 1)
	sendErr := make(chan error, 1)
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		f, err := os.Open(path)
		if err != nil {
			w.WriteHeader(500)
			sentN <- 0
			sendErr <- err
			return
		}
		defer f.Close()
		n, err := w.SendFile(f, 0, -1)
		sentN <- n
		sendErr <- err
	})
	srv := NewServer(Options{Handler: h, Executor: testExec})
	// Smaller than /proc/cpuinfo (>1 KiB) so the initial uio.SendFile returns
	// ErrOutboundOverflow and falls back to sendFileStreamPieces, yet large
	// enough for the HTTP/1.0 response head (~120 B).
	srv.Events().MaxOutboundBuffered = 512
	addr := serveLocal(t, srv, uio.WithLayers(uio.PassThroughLayer))
	c, br := dial(t, addr)
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprintf(c, "GET / HTTP/1.0\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	if err := <-sendErr; err != nil {
		t.Fatalf("SendFile failed: %v", err)
	}
	if n := <-sentN; n != int64(len(got)) || n <= 512 {
		t.Fatalf("SendFile sent %d bytes, client read %d (expected >512 and equal)", n, len(got))
	}
}
