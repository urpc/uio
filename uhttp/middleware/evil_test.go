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
	"bytes"
	"compress/gzip"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urpc/uio/uhttp"
	"github.com/urpc/uio/uhttp/middleware"
)

// TestEvilCompressSlowReadClientWriteTimeout verifies that a slow-read /
// zero-window client requesting a large gzip-compressed stream through
// Compress() hits outbound backpressure and WriteTimeout without hanging or
// leaking connections.
func TestEvilCompressSlowReadClientWriteTimeout(t *testing.T) {
	handlerErr := make(chan error, 1)

	h := middleware.Chain(
		uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			w.Header().Set("Content-Type", "text/plain")
			// Generate fresh pseudorandom bytes per write so deflate's 32 KiB
			// sliding window cannot collapse the stream into a few kilobytes;
			// the compressed wire output reliably fills the socket + outbound
			// buffer and exercises backpressure + WriteTimeout.
			block := make([]byte, 32<<10)
			var state uint64 = 0x9e3779b97f4a7c15
			var lastErr error
			for i := 0; i < 256; i++ { // 8 MiB
				for j := 0; j < len(block); j += 8 {
					state ^= state << 13
					state ^= state >> 7
					state ^= state << 17
					block[j] = byte(state)
					block[j+1] = byte(state >> 8)
					block[j+2] = byte(state >> 16)
					block[j+3] = byte(state >> 24)
					block[j+4] = byte(state >> 32)
					block[j+5] = byte(state >> 40)
					block[j+6] = byte(state >> 48)
					block[j+7] = byte(state >> 56)
				}
				if _, err := w.Write(block); err != nil {
					lastErr = err
					break
				}
				if err := w.Flush(); err != nil {
					lastErr = err
					break
				}
			}
			handlerErr <- lastErr
		}),
		middleware.Compress(),
	)

	srv := uhttp.NewServer(uhttp.Options{
		Handler:             h,
		WriteTimeout:        150 * time.Millisecond,
		MaxOutboundBuffered: 64 << 10,
	})
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve() }()
	var addr string
	deadline := time.Now().Add(5 * time.Second)
	for {
		ln, err := srv.Listen("127.0.0.1:0")
		if err == nil {
			addr = ln.Addr().String()
			t.Cleanup(func() {
				_ = ln.Close()
				_ = srv.Close()
				<-serveDone
			})
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Listen: %v", err)
		}
		time.Sleep(time.Millisecond)
	}

	c, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetReadBuffer(4096)
	}
	// Request gzip stream and intentionally never read a byte.
	if _, err := io.WriteString(c, "GET /stream HTTP/1.1\r\nHost: x\r\nAccept-Encoding: gzip\r\n\r\n"); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-handlerErr:
		if err == nil {
			t.Fatal("compressed stream finished 8 MiB without error to a non-reading client")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("compressed stream hung on slow-read client (WriteTimeout did not fire)")
	}
	_ = c.Close()

	waitDeadline := time.Now().Add(3 * time.Second)
	for srv.Stats().ActiveConns != 0 && time.Now().Before(waitDeadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := srv.Stats().ActiveConns; got != 0 {
		t.Fatalf("ActiveConns = %d, want 0", got)
	}
}

// TestEvilPathologicalAcceptEncodingHeader verifies that a huge, malformed
// Accept-Encoding header does not panic or blow up CPU in Compress().
func TestEvilPathologicalAcceptEncodingHeader(t *testing.T) {
	payload := strings.Repeat("compressible-payload-", 128)
	h := middleware.Chain(
		uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.WriteString(payload)
		}),
		middleware.Compress(),
	)
	baseURL, client := startServer(t, h)

	// ~4 KiB Accept-Encoding filled with repeated codings and malformed q-values.
	evilAE := strings.Repeat("br;q=0.5;x=1, deflate;q=NaN, foo;q=-9, ", 100) + "gzip;q=0.001"
	req, err := http.NewRequest("GET", baseURL+"/test", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept-Encoding", evilAE)

	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("pathological Accept-Encoding took %v", elapsed)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", resp.Header.Get("Content-Encoding"))
	}
	gr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	plain, err := io.ReadAll(gr)
	_ = gr.Close()
	if err != nil {
		t.Fatalf("gzip read: %v", err)
	}
	if string(plain) != payload {
		t.Fatalf("decompressed mismatch: len=%d want %d", len(plain), len(payload))
	}
}

// TestEvilCORSAndRequestIDHardening verifies over real TCP that CORS rejects
// prefix-spoofed / null origins and RequestID discards oversize or whitespace-
// containing incoming IDs in favor of freshly generated safe IDs.
func TestEvilCORSAndRequestIDHardening(t *testing.T) {
	h := middleware.Chain(
		uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			_, _ = w.WriteString("id=" + middleware.GetRequestID(r.Context()))
		}),
		middleware.RequestID(),
		middleware.CORSWith(middleware.CORSConfig{
			AllowOrigins:     []string{"https://app.example.com"},
			AllowCredentials: true,
		}),
	)
	baseURL, client := startServer(t, h)

	evilOrigins := []string{
		"null",
		"https://app.example.com.evil.com",
		"http://app.example.com",
		"https://evil.com?https://app.example.com",
	}
	for _, origin := range evilOrigins {
		req, _ := http.NewRequest("GET", baseURL+"/check", nil)
		req.Header.Set("Origin", origin)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("origin %q: %v", origin, err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if acao := resp.Header.Get("Access-Control-Allow-Origin"); acao != "" {
			t.Fatalf("origin %q unexpectedly allowed with ACAO=%q", origin, acao)
		}
		if resp.Header.Get("Access-Control-Allow-Credentials") != "" {
			t.Fatalf("origin %q leaked ACAC", origin)
		}
	}

	evilIDs := []string{
		strings.Repeat("a", 200), // > 128 bytes
		"id with spaces",
		"id\twith\ttab",
	}
	for _, badID := range evilIDs {
		req, _ := http.NewRequest("GET", baseURL+"/check", nil)
		req.Header.Set(middleware.DefaultRequestIDHeader, badID)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("badID %q: %v", badID, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		gotID := resp.Header.Get(middleware.DefaultRequestIDHeader)
		if gotID == "" || gotID == badID {
			t.Fatalf("badID %q was echoed or empty: got %q", badID, gotID)
		}
		if string(body) != "id="+gotID {
			t.Fatalf("context ID mismatch: body=%q header=%q", body, gotID)
		}
	}
}
