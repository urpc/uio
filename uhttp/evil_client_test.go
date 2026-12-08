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
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestEvilUnboundedHeaderFloodNoTerminator verifies that a client blasting
// megabytes of header bytes with no CRLFCRLF terminator is rejected with 431
// without invoking the handler and without unbounded server-side reading.
func TestEvilUnboundedHeaderFloodNoTerminator(t *testing.T) {
	t.Run("oversize-header-returns-431", func(t *testing.T) {
		var handlerCalled atomic.Bool
		srv, addr := startServerOf(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			handlerCalled.Store(true)
			w.WriteHeader(StatusOK)
		}), Options{
			MaxHeaderBytes: 4096,
			HeaderTimeout:  2 * time.Second,
		})

		c, br := dial(t, addr)
		_, _ = io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\nX-Big: "+strings.Repeat("A", 8192))
		resp := readResp(t, br, "GET")
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != StatusHeaderTooLarge {
			t.Fatalf("status = %d, want %d", resp.StatusCode, StatusHeaderTooLarge)
		}
		_ = c.Close()
		if handlerCalled.Load() {
			t.Fatal("handler must not be invoked on oversize header")
		}
		waitConns(t, srv, 0)
	})

	t.Run("continuous-8mib-flood-cut-before-linger-timeout", func(t *testing.T) {
		var handlerCalled atomic.Bool
		srv, addr := startServerOf(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			handlerCalled.Store(true)
			w.WriteHeader(StatusOK)
		}), Options{
			MaxHeaderBytes: 4096,
			HeaderTimeout:  2 * time.Second,
		})

		c, br := dial(t, addr)
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))

		// Blast an 8 MiB header flood without closing the client socket: the server
		// must reject with 431 and cut the connection itself once maxLingerBytes is
		// reached, rather than draining all 8 MiB for lingerTimeout (2s).
		floodDone := make(chan error, 1)
		go func() {
			_, _ = c.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\nX-Flood: "))
			chunk := bytes.Repeat([]byte("A"), 32<<10)
			for i := 0; i < 256; i++ { // 8 MiB total
				if _, err := c.Write(chunk); err != nil {
					floodDone <- err
					return
				}
			}
			floodDone <- nil
		}()

		// Depending on OS TCP RST ordering while the client keeps blasting,
		// the reader either observes the 431 response or a reset after the
		// server aborts the flooding linger. Either way, any parsed response
		// must be 431 and the flood writer must be cut well before 2s.
		if resp, err := http.ReadResponse(br, &http.Request{Method: "GET"}); err == nil {
			_, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != StatusHeaderTooLarge {
				t.Fatalf("status = %d, want %d", resp.StatusCode, StatusHeaderTooLarge)
			}
		}

		select {
		case err := <-floodDone:
			if err == nil {
				t.Fatal("client wrote full 8 MiB flood without server closing")
			}
		case <-time.After(1500 * time.Millisecond):
			t.Fatal("server failed to cut flooding client before lingerTimeout")
		}
		_ = c.Close()

		if handlerCalled.Load() {
			t.Fatal("handler must not be invoked on oversize header flood")
		}
		waitConns(t, srv, 0)
		if read := srv.Stats().BytesRead; read > 1<<20 {
			t.Fatalf("server read %d bytes on 8 MiB flood with 4 KiB header cap (want <= 1 MiB)", read)
		}
	})
}

// TestEvilHugeAndOverflowContentLength verifies that overflowing, negative,
// malformed, conflicting, or over-limit Content-Length headers are rejected
// before invoking the handler.
func TestEvilHugeAndOverflowContentLength(t *testing.T) {
	var handlerCalled atomic.Bool
	srv, addr := startServerOf(t, HandlerFunc(func(w ResponseWriter, r *Request) {
		handlerCalled.Store(true)
		w.WriteHeader(StatusOK)
	}), Options{
		MaxBodyBytes: 4096,
	})

	cases := []struct {
		name       string
		cl         string
		wantStatus int
	}{
		{"int64-overflow", "999999999999999999999999", StatusBadRequest},
		{"uint64-max", "18446744073709551615", StatusBadRequest},
		{"negative", "-5", StatusBadRequest},
		{"plus-sign", "+10", StatusBadRequest},
		{"hex-prefix", "0x10", StatusBadRequest},
		{"conflicting-list", "10, 20", StatusBadRequest},
		{"trailing-comma", "5,", StatusBadRequest},
		{"leading-comma", ",5", StatusBadRequest},
		{"huge-100mib", "104857600", StatusContentTooLarge},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, br := dial(t, addr)
			fmt.Fprintf(c, "POST /upload HTTP/1.1\r\nHost: x\r\nContent-Length: %s\r\n\r\n", tc.cl)
			resp := readResp(t, br, "POST")
			_, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("Content-Length %q: status = %d, want %d", tc.cl, resp.StatusCode, tc.wantStatus)
			}
			// Connection must close after framing/limit error.
			_ = c.SetReadDeadline(time.Now().Add(time.Second))
			if _, err := br.ReadByte(); err == nil {
				t.Fatalf("Content-Length %q: expected connection close", tc.cl)
			}
		})
	}
	if handlerCalled.Load() {
		t.Fatal("handler must not be invoked on malformed/oversize Content-Length")
	}
	waitConns(t, srv, 0)
}

// TestEvilChunkedFloodsAndMalformations tests unbounded chunked streams,
// 1-byte chunk floods, hex size overflows, oversized chunk extensions, and
// oversized/smuggled trailers.
func TestEvilChunkedFloodsAndMalformations(t *testing.T) {
	t.Run("infinite-chunked-stream", func(t *testing.T) {
		var bodyBytes atomic.Int64
		var bodyErr atomic.Pointer[error]
		done := make(chan struct{})
		srv, addr := startServerOf(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			defer close(done)
			n, err := io.Copy(io.Discard, r.Body)
			bodyBytes.Store(n)
			if err != nil {
				bodyErr.Store(&err)
				w.WriteHeader(StatusContentTooLarge)
				return
			}
			w.WriteHeader(StatusOK)
		}), Options{
			MaxBodyBytes: 8192,
		})

		c, br := dial(t, addr)
		writeDone := make(chan struct{})
		go func() {
			defer close(writeDone)
			_, _ = io.WriteString(c, "POST /stream HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
			block := fmt.Sprintf("1000\r\n%s\r\n", strings.Repeat("Z", 4096))
			for i := 0; i < 64; i++ { // 256 KiB, never sends 0\r\n\r\n
				if _, err := io.WriteString(c, block); err != nil {
					return
				}
			}
		}()

		resp := readResp(t, br, "POST")
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		_ = c.Close()
		<-writeDone
		<-done

		if resp.StatusCode != StatusContentTooLarge {
			t.Fatalf("status = %d, want 413", resp.StatusCode)
		}
		if got := bodyBytes.Load(); got > 8192 {
			t.Fatalf("handler received %d bytes, exceeding MaxBodyBytes 8192", got)
		}
		ep := bodyErr.Load()
		if ep == nil || !errors.Is(*ep, ErrBodyTooLarge) {
			t.Fatalf("handler body err = %v, want ErrBodyTooLarge", ep)
		}
		waitConns(t, srv, 0)
	})

	t.Run("1-byte-chunk-flood", func(t *testing.T) {
		var bodyBytes atomic.Int64
		var gotErr atomic.Pointer[error]
		done := make(chan struct{})
		srv, addr := startServerOf(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			defer close(done)
			n, err := io.Copy(io.Discard, r.Body)
			bodyBytes.Store(n)
			if err != nil {
				gotErr.Store(&err)
				w.WriteHeader(StatusContentTooLarge)
				return
			}
			w.WriteHeader(StatusOK)
		}), Options{
			MaxBodyBytes: 2048,
		})

		c, br := dial(t, addr)
		writeDone := make(chan struct{})
		go func() {
			defer close(writeDone)
			_, _ = io.WriteString(c, "POST /tiny HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
			// 4096 chunks of 1 byte each -> exceeds 2048 MaxBodyBytes.
			batch := strings.Repeat("1\r\na\r\n", 256)
			for i := 0; i < 16; i++ {
				if _, err := io.WriteString(c, batch); err != nil {
					return
				}
			}
		}()

		resp := readResp(t, br, "POST")
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		_ = c.Close()
		<-writeDone
		<-done

		if resp.StatusCode != StatusContentTooLarge {
			t.Fatalf("status = %d, want 413", resp.StatusCode)
		}
		if bodyBytes.Load() > 2048 {
			t.Fatalf("delivered %d bytes > 2048", bodyBytes.Load())
		}
		ep := gotErr.Load()
		if ep == nil || !errors.Is(*ep, ErrBodyTooLarge) {
			t.Fatalf("body err = %v, want ErrBodyTooLarge", ep)
		}
		waitConns(t, srv, 0)
	})

	t.Run("chunk-size-overflow-and-extension-and-trailers", func(t *testing.T) {
		srv, addr := startServerOf(t, echoHandler(), Options{
			MaxHeaderBytes: 1024,
			MaxBodyBytes:   4096,
		})

		malformed := []struct {
			name    string
			payload string
		}{
			{
				name:    "hex-overflow",
				payload: "ffffffffffffffff\r\nabc\r\n0\r\n\r\n",
			},
			{
				name:    "oversize-extension-line",
				payload: "1;" + strings.Repeat("e", 5000) + "\r\na\r\n0\r\n\r\n",
			},
			{
				name:    "oversize-trailers",
				payload: "1\r\na\r\n0\r\nX-Trail: " + strings.Repeat("t", 2048) + "\r\n\r\n",
			},
			{
				name:    "smuggled-cl-trailer",
				payload: "1\r\na\r\n0\r\nContent-Length: 5\r\n\r\n",
			},
			{
				name:    "smuggled-te-trailer",
				payload: "1\r\na\r\n0\r\nTransfer-Encoding: chunked\r\n\r\n",
			},
		}

		for _, tc := range malformed {
			t.Run(tc.name, func(t *testing.T) {
				c, br := dial(t, addr)
				_, _ = io.WriteString(c, "POST /c HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
				_, _ = io.WriteString(c, tc.payload)
				resp := readResp(t, br, "POST")
				_, _ = io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode < 400 || resp.StatusCode >= 500 {
					t.Fatalf("%s: status = %d, want 4xx", tc.name, resp.StatusCode)
				}
				_ = c.Close()
			})
		}
		waitConns(t, srv, 0)
	})
}

// TestEvilSlowlorisDripHeaderAndBody verifies that slow-drip attacks on
// request headers and fixed/chunked request bodies are cut cleanly by
// HeaderTimeout and BodyTimeout without leaking connections.
func TestEvilSlowlorisDripHeaderAndBody(t *testing.T) {
	t.Run("drip-header", func(t *testing.T) {
		var handlerCalled atomic.Bool
		srv, addr := startServerOf(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			handlerCalled.Store(true)
			w.WriteHeader(StatusOK)
		}), Options{
			HeaderTimeout: 120 * time.Millisecond,
		})

		c, br := dial(t, addr)
		head := "GET /slow HTTP/1.1\r\nHost: x\r\nX-Slow: 1234567890\r\n\r\n"
		dripDone := make(chan struct{})
		go func() {
			defer close(dripDone)
			for i := 0; i < len(head); i++ {
				if _, err := c.Write([]byte{head[i]}); err != nil {
					return
				}
				time.Sleep(25 * time.Millisecond)
			}
		}()

		resp := readResp(t, br, "GET")
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != StatusRequestTimeout {
			t.Fatalf("status = %d, want 408", resp.StatusCode)
		}
		_ = c.Close()
		<-dripDone
		if handlerCalled.Load() {
			t.Fatal("handler must not run after HeaderTimeout")
		}
		waitConns(t, srv, 0)
	})

	t.Run("stall-mid-fixed-body", func(t *testing.T) {
		srv, addr := startServerOf(t, echoHandler(), Options{
			BodyTimeout: 120 * time.Millisecond,
		})

		c, br := dial(t, addr)
		// Claim 1024 bytes, send only 10, then go silent.
		_, _ = io.WriteString(c, "POST /slowbody HTTP/1.1\r\nHost: x\r\nContent-Length: 1024\r\n\r\n0123456789")
		resp := readResp(t, br, "POST")
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != StatusRequestTimeout {
			t.Fatalf("status = %d, want 408", resp.StatusCode)
		}
		_ = c.Close()
		waitConns(t, srv, 0)
	})

	t.Run("stall-mid-chunked-body", func(t *testing.T) {
		errCh := make(chan error, 1)
		srv, addr := startServerOf(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			_, err := io.ReadAll(r.Body)
			errCh <- err
			if errors.Is(err, ErrBodyTimeout) {
				w.WriteHeader(StatusRequestTimeout)
				return
			}
			w.WriteHeader(StatusBadRequest)
		}), Options{
			BodyTimeout: 120 * time.Millisecond,
		})

		c, br := dial(t, addr)
		_, _ = io.WriteString(c, "POST /slowchunk HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhe")
		resp := readResp(t, br, "POST")
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != StatusRequestTimeout {
			t.Fatalf("status = %d, want 408", resp.StatusCode)
		}
		if err := <-errCh; !errors.Is(err, ErrBodyTimeout) {
			t.Fatalf("handler err = %v, want ErrBodyTimeout", err)
		}
		_ = c.Close()
		waitConns(t, srv, 0)
	})
}

// TestEvilSlowReadZeroWindowBackpressure verifies that a client requesting a
// multi-megabyte response and never reading from the socket triggers outbound
// backpressure and WriteTimeout, terminating the handler cleanly without leaks.
func TestEvilSlowReadZeroWindowBackpressure(t *testing.T) {
	handlerErr := make(chan error, 1)
	srv, addr := startServerOf(t, HandlerFunc(func(w ResponseWriter, r *Request) {
		chunk := bytes.Repeat([]byte("X"), 32<<10)
		var lastErr error
		for i := 0; i < 256; i++ { // 8 MiB total
			if _, err := w.Write(chunk); err != nil {
				lastErr = err
				break
			}
		}
		handlerErr <- lastErr
	}), Options{
		WriteTimeout:        150 * time.Millisecond,
		MaxOutboundBuffered: 128 << 10,
	})

	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetReadBuffer(4096)
	}
	// Send GET and intentionally never read a byte from c.
	if _, err := io.WriteString(c, "GET /big HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-handlerErr:
		if err == nil {
			t.Fatal("handler wrote 8 MiB without error to a client that never reads")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("handler hung on slow-read client (WriteTimeout did not fire)")
	}
	_ = c.Close()
	waitConns(t, srv, 0)
}

// TestEvilTCPRSTFloodAndServerHealth sends a concurrent wave of TCP RSTs
// (SO_LINGER=0) across request-line, headers, chunked body, and mid-response,
// verifying zero panics, clean ActiveConns accounting, and continued server health.
func TestEvilTCPRSTFloodAndServerHealth(t *testing.T) {
	bigResp := bytes.Repeat([]byte("R"), 256<<10)
	srv, addr := startServerOf(t, HandlerFunc(func(w ResponseWriter, r *Request) {
		switch string(r.URI.Path) {
		case "/big":
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(bigResp)))
			_, _ = w.Write(bigResp)
		case "/upload":
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(StatusOK)
		default:
			_, _ = w.WriteString("healthy")
		}
	}), Options{
		HeaderTimeout: 500 * time.Millisecond,
		BodyTimeout:   500 * time.Millisecond,
		WriteTimeout:  500 * time.Millisecond,
	})

	const workers = 32
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		kind := i % 4
		go func() {
			defer wg.Done()
			nc, err := net.DialTimeout("tcp", addr, 2*time.Second)
			if err != nil {
				return
			}
			if tc, ok := nc.(*net.TCPConn); ok {
				_ = tc.SetLinger(0)
			}
			switch kind {
			case 0:
				// RST mid request-line.
				_, _ = io.WriteString(nc, "GET /partial")
			case 1:
				// RST mid headers.
				_, _ = io.WriteString(nc, "GET /ok HTTP/1.1\r\nHost: x\r\nX-Cut: ")
			case 2:
				// RST mid chunked body.
				_, _ = io.WriteString(nc, "POST /upload HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n200\r\nabc")
			case 3:
				// RST mid large response.
				_, _ = io.WriteString(nc, "GET /big HTTP/1.1\r\nHost: x\r\n\r\n")
				var buf [16]byte
				_ = nc.SetReadDeadline(time.Now().Add(time.Second))
				_, _ = nc.Read(buf[:])
			}
			_ = nc.Close() // triggers RST due to SO_LINGER=0
		}()
	}
	wg.Wait()
	waitConns(t, srv, 0)

	// Server must still serve normal requests cleanly.
	c, br := dial(t, addr)
	_, _ = io.WriteString(c, "GET /ok HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != StatusOK || string(body) != "healthy" {
		t.Fatalf("post-RST health check = %d %q, want 200 healthy", resp.StatusCode, body)
	}
}

// TestEvilSmugglingPipelineNeverReachesSecondRequest verifies that malformed
// or smuggling requests pipelined ahead of a trailing "GET /secret" are
// rejected and close the connection before /secret can ever execute.
func TestEvilSmugglingPipelineNeverReachesSecondRequest(t *testing.T) {
	var secretHits atomic.Int64
	srv, addr := startServerOf(t, HandlerFunc(func(w ResponseWriter, r *Request) {
		if string(r.URI.Path) == "/secret" {
			secretHits.Add(1)
		}
		_, _ = w.WriteString("ok:" + string(r.URI.Path))
	}), Options{})

	smuggled := "GET /secret HTTP/1.1\r\nHost: x\r\n\r\n"
	cases := []struct {
		name         string
		wire         string
		expectFirst  int // if non-zero, first response status before the rejected 400
		expectReject int
	}{
		{
			name:         "cl-plus-te",
			wire:         "POST /a HTTP/1.1\r\nHost: x\r\nContent-Length: 0\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n" + smuggled,
			expectReject: StatusBadRequest,
		},
		{
			name:         "obs-fold",
			wire:         "GET /a HTTP/1.1\r\nHost: x\r\nX-Fold: a\r\n b\r\n\r\n" + smuggled,
			expectReject: StatusBadRequest,
		},
		{
			name:         "space-before-colon",
			wire:         "POST /a HTTP/1.1\r\nHost: x\r\nContent-Length : 0\r\n\r\n" + smuggled,
			expectReject: StatusBadRequest,
		},
		{
			name:         "bare-lf",
			wire:         "GET /a HTTP/1.1\nHost: x\n\n" + smuggled,
			expectReject: StatusBadRequest,
		},
		{
			name:         "valid-then-smuggling-then-secret",
			wire:         "GET /ok HTTP/1.1\r\nHost: x\r\n\r\nPOST /a HTTP/1.1\r\nHost: x\r\nContent-Length: 5\r\nContent-Length: 6\r\n\r\n12345" + smuggled,
			expectFirst:  StatusOK,
			expectReject: StatusBadRequest,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, br := dial(t, addr)
			if _, err := io.WriteString(c, tc.wire); err != nil {
				t.Fatal(err)
			}
			if tc.expectFirst != 0 {
				r1 := readResp(t, br, "GET")
				_, _ = io.ReadAll(r1.Body)
				r1.Body.Close()
				if r1.StatusCode != tc.expectFirst {
					t.Fatalf("first status = %d, want %d", r1.StatusCode, tc.expectFirst)
				}
			}
			r2 := readResp(t, br, "POST")
			_, _ = io.ReadAll(r2.Body)
			r2.Body.Close()
			if r2.StatusCode != tc.expectReject {
				t.Fatalf("reject status = %d, want %d", r2.StatusCode, tc.expectReject)
			}
			// Connection must close immediately without processing smuggled /secret.
			_ = c.SetReadDeadline(time.Now().Add(time.Second))
			if _, err := br.ReadByte(); err == nil {
				t.Fatalf("expected EOF after rejecting %s", tc.name)
			}
		})
	}

	if hits := secretHits.Load(); hits != 0 {
		t.Fatalf("smuggled /secret executed %d times, want 0", hits)
	}
	waitConns(t, srv, 0)
}

// TestEvilInboundGzipBombBounded verifies that uhttp does not auto-decompress
// inbound Content-Encoding: gzip bodies (preventing framework-level zip-bomb
// memory expansion), enforces MaxBodyBytes strictly on the wire bytes, and
// lets handlers safely bound decompression with io.LimitReader.
func TestEvilInboundGzipBombBounded(t *testing.T) {
	// Build a real high-ratio gzip bomb: 8 MiB of zeros compresses to ~8 KiB.
	const rawUncompressed = 8 << 20
	var bombBuf bytes.Buffer
	gw, err := gzip.NewWriterLevel(&bombBuf, gzip.BestCompression)
	if err != nil {
		t.Fatal(err)
	}
	zeros := make([]byte, 64<<10)
	for written := 0; written < rawUncompressed; written += len(zeros) {
		if _, err := gw.Write(zeros); err != nil {
			t.Fatal(err)
		}
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	bomb := bombBuf.Bytes()
	if len(bomb) >= 64<<10 {
		t.Fatalf("expected compact gzip bomb, got %d bytes", len(bomb))
	}

	t.Run("not-auto-decompressed-and-bounded-read", func(t *testing.T) {
		var sawWireLen atomic.Int64
		const appDecompressCap = 4096
		srv, addr := startServerOf(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(StatusBadRequest)
				return
			}
			sawWireLen.Store(int64(len(raw)))
			// Demonstrate safe bounded gunzip in application code.
			gr, err := gzip.NewReader(bytes.NewReader(raw))
			if err != nil {
				w.WriteHeader(StatusBadRequest)
				return
			}
			defer gr.Close()
			limited, err := io.ReadAll(io.LimitReader(gr, appDecompressCap+1))
			if err != nil {
				w.WriteHeader(StatusBadRequest)
				return
			}
			if len(limited) > appDecompressCap {
				w.WriteHeader(StatusContentTooLarge)
				return
			}
			w.WriteHeader(StatusOK)
		}), Options{
			MaxBodyBytes: 64 << 10,
		})

		c, br := dial(t, addr)
		fmt.Fprintf(c, "POST /bomb HTTP/1.1\r\nHost: x\r\nContent-Encoding: gzip\r\nContent-Length: %d\r\n\r\n", len(bomb))
		if _, err := c.Write(bomb); err != nil {
			t.Fatal(err)
		}
		resp := readResp(t, br, "POST")
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != StatusContentTooLarge {
			t.Fatalf("status = %d, want 413 (app cap tripped)", resp.StatusCode)
		}
		if got := sawWireLen.Load(); got != int64(len(bomb)) {
			t.Fatalf("handler received %d bytes, want exact wire bytes %d (no auto-gunzip)", got, len(bomb))
		}
		_ = c.Close()
		waitConns(t, srv, 0)
	})

	t.Run("oversize-compressed-bomb-rejected-413", func(t *testing.T) {
		var handlerCalled atomic.Bool
		srv, addr := startServerOf(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			handlerCalled.Store(true)
			w.WriteHeader(StatusOK)
		}), Options{
			MaxBodyBytes: 1024, // smaller than the ~8 KiB compressed bomb
		})

		c, br := dial(t, addr)
		fmt.Fprintf(c, "POST /bomb HTTP/1.1\r\nHost: x\r\nContent-Encoding: gzip\r\nContent-Length: %d\r\n\r\n", len(bomb))
		_, _ = c.Write(bomb)
		resp := readResp(t, br, "POST")
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != StatusContentTooLarge {
			t.Fatalf("status = %d, want 413", resp.StatusCode)
		}
		if handlerCalled.Load() {
			t.Fatal("handler must not run when compressed bomb exceeds MaxBodyBytes")
		}
		_ = c.Close()
		waitConns(t, srv, 0)
	})
}

// TestEvilRFC9112ComplianceProbe pins the RFC 9112 §3.2 / §7.1 / §7.1.1 edge
// cases verified by Http11Probe: strict chunk extensions, no trailing OWS
// without ';', immediate rejection of bare LF in trailers, non-ASCII /
// overlong-UTF8 request-targets, and 400 (not 431) on oversized method tokens.
func TestEvilRFC9112ComplianceProbe(t *testing.T) {
	t.Run("chunked-framing-and-extensions", func(t *testing.T) {
		srv, addr := startServerOf(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				w.Header().Set("Connection", "close")
				w.WriteHeader(StatusBadRequest)
				return
			}
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
			_, _ = w.Write(body)
		}), Options{})

		bad := []struct {
			name    string
			payload string
		}{
			{"bare-semicolon", "5;\r\nhello\r\n0\r\n\r\n"},
			{"ext-invalid-token", "5;bad name=1\r\nhello\r\n0\r\n\r\n"},
			{"ext-empty-val", "5;a=\r\nhello\r\n0\r\n\r\n"},
			{"ext-trailing-bws-token", "5;a=1 \r\nhello\r\n0\r\n\r\n"},
			{"ext-trailing-bws-quoted", "5;a=\"x\" \r\nhello\r\n0\r\n\r\n"},
			{"ext-unterminated-quote", "5;k=\"unterminated\r\nhello\r\n0\r\n\r\n"},
			{"size-trailing-ows-no-semi", "5 \r\nhello\r\n0\r\n\r\n"},
			{"size-trailing-tab-no-semi", "5\t\r\nhello\r\n0\r\n\r\n"},
			{"bare-lf-trailer-term", "0\r\n\n"},
			{"bare-lf-in-trailer", "0\r\nX-T: v\n\r\n"},
		}
		for _, tc := range bad {
			t.Run(tc.name, func(t *testing.T) {
				c, br := dial(t, addr)
				_, _ = io.WriteString(c, "POST /spec HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n"+tc.payload)
				resp := readResp(t, br, "POST")
				_, _ = io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != StatusBadRequest {
					t.Fatalf("%s: status = %d, want 400", tc.name, resp.StatusCode)
				}
				_ = c.Close()
			})
		}

		// Valid chunk-ext with BWS around ';' and '=' and quoted-string value.
		c, br := dial(t, addr)
		_, _ = io.WriteString(c, "POST /spec HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n5 ; k = \"v\\\"1\";flag\r\nhello\r\n0\r\n\r\n")
		resp := readResp(t, br, "POST")
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != StatusOK || string(got) != "hello" {
			t.Fatalf("valid chunk-ext: status=%d body=%q, want 200 \"hello\"", resp.StatusCode, got)
		}
		_ = c.Close()
		waitConns(t, srv, 0)
	})

	t.Run("non-ascii-and-oversized-method", func(t *testing.T) {
		srv, addr := startServerOf(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			w.WriteHeader(StatusOK)
		}), Options{
			MaxHeaderBytes: 4 << 10,
		})

		cases := []struct {
			name string
			raw  string
		}{
			{"non-ascii-utf8-path", "GET /caf\xc3\xa9 HTTP/1.1\r\nHost: x\r\n\r\n"},
			{"non-ascii-utf8-query", "GET /p?q=\xc3\xa9 HTTP/1.1\r\nHost: x\r\n\r\n"},
			{"overlong-utf8-slash", "GET /\xc0\xafetc/passwd HTTP/1.1\r\nHost: x\r\n\r\n"},
			{"oversized-method", strings.Repeat("A", 8<<10) + " / HTTP/1.1\r\nHost: x\r\n\r\n"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				c, br := dial(t, addr)
				_, _ = io.WriteString(c, tc.raw)
				resp := readResp(t, br, "GET")
				_, _ = io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != StatusBadRequest {
					t.Fatalf("%s: status = %d, want 400", tc.name, resp.StatusCode)
				}
				_ = c.Close()
			})
		}
		waitConns(t, srv, 0)
	})
}

// Sanity check that bufio.Reader/http.Response imports remain used cleanly.
var _ = (*bufio.Reader)(nil)
var _ = (*http.Response)(nil)
