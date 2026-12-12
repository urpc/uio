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
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/uhttp"
	"github.com/urpc/uio/uhttp/middleware"
)

func startResilienceHTTPServer(t *testing.T, h uhttp.Handler, opts uhttp.Options) (*uhttp.Server, string) {
	t.Helper()
	opts.Handler = h
	if opts.HeaderTimeout == 0 {
		opts.HeaderTimeout = 3 * time.Second
	}
	if opts.BodyTimeout == 0 {
		opts.BodyTimeout = 3 * time.Second
	}
	if opts.IdleTimeout == 0 {
		opts.IdleTimeout = 5 * time.Second
	}
	if opts.WriteTimeout == 0 {
		opts.WriteTimeout = 3 * time.Second
	}
	srv := uhttp.NewServer(opts)
	ev := srv.Events()
	ready := make(chan string, 1)
	errCh := make(chan error, 1)
	ev.Hooks = uio.FuncHandler{
		Start: func(e *uio.Events) {
			ln, err := srv.Listen("tcp://127.0.0.1:0")
			if err != nil {
				errCh <- err
				_ = e.Close(err)
				return
			}
			ready <- ln.Addr().String()
		},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := srv.Serve(); err != nil {
			select {
			case errCh <- err:
			default:
			}
		}
	}()
	var addr string
	select {
	case addr = <-ready:
	case err := <-errCh:
		t.Fatalf("uhttp server start failed: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("uhttp server start timed out")
	}
	t.Cleanup(func() {
		_ = srv.Close()
		<-done
	})
	return srv, addr
}

func dialResilienceTCP(t *testing.T, addr string, timeout time.Duration) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	_ = c.SetDeadline(time.Now().Add(timeout))
	t.Cleanup(func() { _ = c.Close() })
	return c, bufio.NewReader(c)
}

func waitActiveConnsZero(t *testing.T, srv *uhttp.Server) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if srv.Stats().ActiveConns == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("ActiveConns = %d, want 0", srv.Stats().ActiveConns)
}

// TestEvilResilienceTinyChunkOverheadAndFaultMapping verifies:
//  1. Excessive chunk framing overhead (thousands of 1-byte chunks whose
//     payload stays well below MaxBodyBytes) is rejected with 413 rather than
//     amplifying wire and CPU work unboundedly.
//  2. Handlers that drain r.Body (io.Copy / SpliceTo) without explicitly writing
//     an error status still emit 413/400/431 when uncommitted or buffered in
//     autoCL, and abort mid-stream without a clean chunked terminator when
//     chunked response headers have already left the wire.
func TestEvilResilienceTinyChunkOverheadAndFaultMapping(t *testing.T) {
	mux := uhttp.NewServeMux()
	// Uncommitted handler ignoring body error (common io.Copy(io.Discard, r.Body)).
	mux.HandleFunc("POST /discard", func(_ uhttp.ResponseWriter, r *uhttp.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
	})
	// Handler that writes a small (< 4 KiB) body into autoCL buffer before the
	// chunked request stream faults, without checking the copy error.
	mux.HandleFunc("POST /autocl-echo", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		_, _ = io.CopyN(w, r.Body, 512)
		_, _ = io.Copy(io.Discard, r.Body)
	})
	// Handler that echoes via SpliceTo (used for flushed >64 KiB chunked abort
	// and legitimate chunked echo).
	mux.HandleFunc("POST /flushed-echo", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		_, _ = r.SpliceTo(w)
	})

	srv, addr := startResilienceHTTPServer(t, mux, uhttp.Options{
		MaxBodyBytes:   256 << 10, // 256 KiB payload cap -> 32 KiB framing overhead cap
		MaxHeaderBytes: 16 << 10,
		MaxHeaderCount: 32,
	})

	t.Run("uncommitted_handler_tiny_chunk_overhead_returns_413", func(t *testing.T) {
		c, br := dialResilienceTCP(t, addr, 5*time.Second)
		// 12,000 1-byte chunks = 12,000 B payload (<< 256 KiB) + 60,000 B framing (> 32 KiB cap).
		var wire bytes.Buffer
		wire.Grow(128 + 12000*6)
		wire.WriteString("POST /discard HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
		for range 12000 {
			wire.WriteString("1\r\nx\r\n")
		}
		wire.WriteString("0\r\n\r\n")

		writeDone := make(chan struct{})
		go func() {
			defer close(writeDone)
			_, _ = c.Write(wire.Bytes())
		}()

		resp, err := http.ReadResponse(br, &http.Request{Method: "POST"})
		if err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		_ = c.Close()
		<-writeDone

		if resp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413 for tiny-chunk framing amplification", resp.StatusCode)
		}
		if !resp.Close {
			t.Fatal("expected Connection: close after chunk stream fault")
		}
	})

	t.Run("autocl_buffered_echo_maps_body_fault_to_413", func(t *testing.T) {
		c, br := dialResilienceTCP(t, addr, 5*time.Second)
		// Write 512 B valid chunk (stays inside 4 KiB autoCL response buffer),
		// then 12,000 1-byte chunks that trip the framing overhead cap.
		var wire bytes.Buffer
		wire.Grow(1024 + 12000*6)
		wire.WriteString("POST /autocl-echo HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
		wire.WriteString("200\r\n")
		wire.Write(bytes.Repeat([]byte("a"), 0x200))
		wire.WriteString("\r\n")
		for range 12000 {
			wire.WriteString("1\r\nb\r\n")
		}
		wire.WriteString("0\r\n\r\n")

		writeDone := make(chan struct{})
		go func() {
			defer close(writeDone)
			_, _ = c.Write(wire.Bytes())
		}()

		resp, err := http.ReadResponse(br, &http.Request{Method: "POST"})
		if err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		_ = c.Close()
		<-writeDone

		if resp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413 when autoCL buffer is still uncommitted", resp.StatusCode)
		}
	})

	t.Run("flushed_chunked_response_aborts_without_clean_eof", func(t *testing.T) {
		c, br := dialResilienceTCP(t, addr, 5*time.Second)
		// First send an 80 KiB chunk and pause briefly so SpliceTo flushes > 64 KiB
		// of response bytes (committing 200 OK chunked headers to the wire), then
		// trigger a tiny-chunk framing fault. The server must NOT append 0\r\n\r\n.
		headAndFirst := bytes.NewBuffer(make([]byte, 0, 84<<10))
		headAndFirst.WriteString("POST /flushed-echo HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
		fmt.Fprintf(headAndFirst, "%x\r\n", 80<<10)
		headAndFirst.Write(bytes.Repeat([]byte("z"), 80<<10))
		headAndFirst.WriteString("\r\n")

		writeDone := make(chan struct{})
		go func() {
			defer close(writeDone)
			if _, err := c.Write(headAndFirst.Bytes()); err != nil {
				return
			}
			time.Sleep(25 * time.Millisecond)
			var flood bytes.Buffer
			flood.Grow(12000*6 + 8)
			for range 12000 {
				flood.WriteString("1\r\nq\r\n")
			}
			flood.WriteString("0\r\n\r\n")
			_, _ = c.Write(flood.Bytes())
		}()

		resp, err := http.ReadResponse(br, &http.Request{Method: "POST"})
		if err != nil {
			_ = c.Close()
			<-writeDone
			return
		}
		_, bodyErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		_ = c.Close()
		<-writeDone

		if resp.StatusCode == http.StatusRequestEntityTooLarge {
			return
		}
		if bodyErr == nil {
			t.Fatal("expected mid-stream chunked response abort (non-nil body read error), got clean 200 EOF")
		}
	})

	t.Run("legitimate_large_chunks_near_limit_succeed", func(t *testing.T) {
		c, br := dialResilienceTCP(t, addr, 5*time.Second)
		var wire bytes.Buffer
		wire.WriteString("POST /flushed-echo HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
		chunk := bytes.Repeat([]byte("k"), 64<<10)
		for range 3 {
			fmt.Fprintf(&wire, "%x\r\n", len(chunk))
			wire.Write(chunk)
			wire.WriteString("\r\n")
		}
		wire.WriteString("0\r\n\r\n")

		writeDone := make(chan struct{})
		go func() {
			defer close(writeDone)
			_, _ = c.Write(wire.Bytes())
		}()
		resp, err := http.ReadResponse(br, &http.Request{Method: "POST"})
		if err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		got, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		<-writeDone
		if err != nil {
			t.Fatalf("legitimate body ReadAll: %v", err)
		}
		if resp.StatusCode != http.StatusOK || len(got) != 3*(64<<10) {
			t.Fatalf("status=%d len=%d, want 200 len=%d", resp.StatusCode, len(got), 3*(64<<10))
		}
		_ = c.Close()
	})

	waitActiveConnsZero(t, srv)
}

// TestEvilResilienceChunkedTrailerCountCap verifies that chunked trailer fields
// enforce MaxHeaderCount in addition to MaxHeaderBytes, returning 431 when too
// many tiny trailer lines arrive within the byte budget.
func TestEvilResilienceChunkedTrailerCountCap(t *testing.T) {
	var seenTrailers atomic.Int32
	srv, addr := startResilienceHTTPServer(t, uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			return
		}
		seenTrailers.Store(int32(r.Trailer.Len()))
		_, _ = w.WriteString("ok")
	}), uhttp.Options{
		MaxHeaderBytes: 16 << 10,
		MaxHeaderCount: 16,
		MaxBodyBytes:   128 << 10,
	})

	t.Run("excess_tiny_trailers_under_byte_cap_returns_431", func(t *testing.T) {
		c, br := dialResilienceTCP(t, addr, 5*time.Second)
		var wire strings.Builder
		wire.WriteString("POST /t HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n1\r\na\r\n0\r\n")
		// 40 tiny trailers (~420 bytes << 16 KiB MaxHeaderBytes, > 16 MaxHeaderCount).
		for i := range 40 {
			fmt.Fprintf(&wire, "X-T%d: 1\r\n", i)
		}
		wire.WriteString("\r\n")
		if _, err := io.WriteString(c, wire.String()); err != nil {
			t.Fatalf("write: %v", err)
		}
		resp, err := http.ReadResponse(br, &http.Request{Method: "POST"})
		if err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		_ = c.Close()
		if resp.StatusCode != uhttp.StatusHeaderTooLarge {
			t.Fatalf("status = %d, want 431 for trailer field count overflow", resp.StatusCode)
		}
	})

	t.Run("trailers_within_count_cap_succeed", func(t *testing.T) {
		seenTrailers.Store(0)
		c, br := dialResilienceTCP(t, addr, 5*time.Second)
		var wire strings.Builder
		wire.WriteString("POST /t HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n1\r\na\r\n0\r\n")
		for i := range 8 {
			fmt.Fprintf(&wire, "X-Ok-%d: v\r\n", i)
		}
		wire.WriteString("\r\n")
		if _, err := io.WriteString(c, wire.String()); err != nil {
			t.Fatalf("write: %v", err)
		}
		resp, err := http.ReadResponse(br, &http.Request{Method: "POST"})
		if err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		_ = c.Close()
		if resp.StatusCode != http.StatusOK || seenTrailers.Load() != 8 {
			t.Fatalf("status=%d trailers=%d, want 200 trailers=8", resp.StatusCode, seenTrailers.Load())
		}
	})

	waitActiveConnsZero(t, srv)
}

// TestEvilResilienceUnpacedPipelineCapVsSlidingWindow verifies that an
// un-drained continuous pipeline stream on a single connection is bounded via
// Connection: close once maxUnidledPipelineReqs is exceeded, whereas a
// well-behaved sliding-window pipelining client (-p 16 proportional refills and
// drained bursts) runs thousands of requests on one connection with 0 closes.
func TestEvilResilienceUnpacedPipelineCapVsSlidingWindow(t *testing.T) {
	srv, addr := startResilienceHTTPServer(t, uhttp.HandlerFunc(func(w uhttp.ResponseWriter, _ *uhttp.Request) {
		_, _ = w.WriteString("ok")
	}), uhttp.Options{})

	const rawReq = "GET /ok HTTP/1.1\r\nHost: x\r\n\r\n" // 29 bytes (prime vs 4096 read chunks)

	t.Run("undrained_continuous_pipeline_stream_is_capped", func(t *testing.T) {
		c, br := dialResilienceTCP(t, addr, 5*time.Second)
		const totalSent = 1500
		payload := []byte(strings.Repeat(rawReq, totalSent))

		writeDone := make(chan struct{})
		go func() {
			defer close(writeDone)
			_, _ = c.Write(payload)
		}()

		count := 0
		sawClose := false
		for {
			resp, err := http.ReadResponse(br, &http.Request{Method: "GET"})
			if err != nil {
				break
			}
			count++
			if resp.Close {
				sawClose = true
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.Close {
				break
			}
		}
		_ = c.Close()
		<-writeDone

		if !sawClose {
			t.Fatalf("expected Connection: close on un-drained %d-request pipeline stream (served=%d)", totalSent, count)
		}
		if count < 256 || count >= totalSent {
			t.Fatalf("served = %d responses before close, want in [256, %d)", count, totalSent)
		}
	})

	t.Run("sliding_window_depth_16_stays_alive_across_2000_requests", func(t *testing.T) {
		c, br := dialResilienceTCP(t, addr, 10*time.Second)
		const (
			depth  = 16
			refill = 5
			target = 2000
		)
		sent := depth
		if _, err := io.WriteString(c, strings.Repeat(rawReq, depth)); err != nil {
			t.Fatalf("initial window write: %v", err)
		}
		inFlight := depth
		received := 0
		for received < target {
			resp, err := http.ReadResponse(br, &http.Request{Method: "GET"})
			if err != nil {
				t.Fatalf("sliding window ReadResponse #%d: %v", received+1, err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK || resp.Close {
				t.Fatalf("sliding window #%d: status=%d close=%v, want 200 keep-alive", received+1, resp.StatusCode, resp.Close)
			}
			received++
			inFlight--
			if sent < target && depth-inFlight >= refill {
				n := min(depth-inFlight, target-sent)
				if _, err := io.WriteString(c, strings.Repeat(rawReq, n)); err != nil {
					t.Fatalf("refill write at %d: %v", received, err)
				}
				sent += n
				inFlight += n
			}
		}
		_ = c.Close()
	})

	waitActiveConnsZero(t, srv)
}

// TestEvilResilienceHeaderAndParserExhaustionMatrix covers HTTP/1.1 parser and
// middleware CPU/memory amplification vectors:
//   - header-count-flood (many tiny headers under MaxHeaderBytes -> 431)
//   - duplicate-header-merge (linear Header.Values / Get)
//   - expect-100-continue with oversize Content-Length -> immediate 413 without 100
//   - cookie-flood, qvalue Accept-Encoding flood through middleware.Compress,
//     percent-encoded path segments through ServeMux, and pathological quoted headers
//   - streaming multipart tiny-part flood exceeding MultipartLimits
func TestEvilResilienceHeaderAndParserExhaustionMatrix(t *testing.T) {
	mux := uhttp.NewServeMux()
	mux.HandleFunc("GET /dup", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		vals := r.Header.Values("X-Dup")
		fmt.Fprintf(w, "%d", len(vals))
	})
	mux.HandleFunc("POST /expect", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /items/{slug}", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		cookies := r.Cookies()
		fmt.Fprintf(w, "cookies=%d slug=%d", len(cookies), len(r.PathValue("slug")))
	})
	mux.HandleFunc("POST /mp", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		ms, err := r.MultipartStream(uhttp.MultipartLimits{
			MaxBodyBytes:  16 << 10,
			MaxFields:     32,
			MaxFieldBytes: 1024,
			MaxFiles:      16,
		})
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for fp, ferr := range ms.Files() {
			if ferr != nil {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				return
			}
			if _, rerr := io.Copy(io.Discard, fp); rerr != nil {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
	})

	handler := middleware.Chain(mux, middleware.Compress())
	srv, addr := startResilienceHTTPServer(t, handler, uhttp.Options{
		MaxHeaderBytes: 32 << 10,
		MaxHeaderCount: 64,
		MaxBodyBytes:   64 << 10,
	})

	t.Run("header_count_flood_returns_431", func(t *testing.T) {
		c, br := dialResilienceTCP(t, addr, 3*time.Second)
		var req strings.Builder
		req.WriteString("GET /dup HTTP/1.1\r\nHost: x\r\n")
		for i := range 90 {
			fmt.Fprintf(&req, "X-H%d: 1\r\n", i)
		}
		req.WriteString("\r\n")
		_, _ = io.WriteString(c, req.String())
		resp, err := http.ReadResponse(br, &http.Request{Method: "GET"})
		if err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		_ = c.Close()
		if resp.StatusCode != uhttp.StatusHeaderTooLarge {
			t.Fatalf("status = %d, want 431", resp.StatusCode)
		}
	})

	t.Run("duplicate_headers_linear_values", func(t *testing.T) {
		c, br := dialResilienceTCP(t, addr, 3*time.Second)
		var req strings.Builder
		req.WriteString("GET /dup HTTP/1.1\r\nHost: x\r\n")
		for range 50 {
			req.WriteString("X-Dup: val\r\n")
		}
		req.WriteString("\r\n")
		_, _ = io.WriteString(c, req.String())
		resp, err := http.ReadResponse(br, &http.Request{Method: "GET"})
		if err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		_ = c.Close()
		if resp.StatusCode != http.StatusOK || string(body) != "50" {
			t.Fatalf("status=%d body=%q, want 200 body=50", resp.StatusCode, body)
		}
	})

	t.Run("expect_100_continue_oversize_cl_immediate_413_without_100", func(t *testing.T) {
		c, br := dialResilienceTCP(t, addr, 2*time.Second)
		// Declare 1 MiB > 64 KiB MaxBodyBytes and withhold the body entirely.
		_, _ = io.WriteString(c, "POST /expect HTTP/1.1\r\nHost: x\r\nExpect: 100-continue\r\nContent-Length: 1048576\r\n\r\n")
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read status line: %v", err)
		}
		if strings.Contains(line, " 100 ") {
			t.Fatalf("server emitted 100 Continue for declared oversize Content-Length: %q", line)
		}
		if !strings.Contains(line, " 413 ") {
			t.Fatalf("status line = %q, want 413", line)
		}
		_ = c.Close()
	})

	t.Run("cookie_qvalue_percent_path_and_redos_headers_linear", func(t *testing.T) {
		c, br := dialResilienceTCP(t, addr, 3*time.Second)
		var cookies strings.Builder
		for i := range 600 {
			if i > 0 {
				cookies.WriteString("; ")
			}
			fmt.Fprintf(&cookies, "k%d=v%d", i, i)
		}
		var ae strings.Builder
		for i := range 250 {
			if i > 0 {
				ae.WriteString(", ")
			}
			fmt.Fprintf(&ae, "enc%d;q=0.%03d", i, i%999)
		}
		ae.WriteString(", identity;q=1.0")

		slug := strings.Repeat("%41%42", 200)
		cd := `attachment; filename="` + strings.Repeat("a\\", 500)
		rng := "bytes=" + strings.TrimSuffix(strings.Repeat("0-0,", 300), ",")

		t0 := time.Now()
		req := fmt.Sprintf(
			"GET /items/%s HTTP/1.1\r\nHost: x\r\nCookie: %s\r\nAccept-Encoding: %s\r\nContent-Disposition: %s\r\nRange: %s\r\n\r\n",
			slug, cookies.String(), ae.String(), cd, rng,
		)
		if _, err := io.WriteString(c, req); err != nil {
			t.Fatalf("write: %v", err)
		}
		resp, err := http.ReadResponse(br, &http.Request{Method: "GET"})
		if err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		_ = c.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d body=%q, want 200", resp.StatusCode, body)
		}
		if elapsed := time.Since(t0); elapsed > 2*time.Second {
			t.Fatalf("parser/middleware took %s (>2s)", elapsed)
		}
	})

	t.Run("multipart_tiny_field_flood_capped", func(t *testing.T) {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		for i := range 80 {
			_ = mw.WriteField(fmt.Sprintf("f%d", i), "x")
		}
		_ = mw.Close()

		c, br := dialResilienceTCP(t, addr, 3*time.Second)
		fmt.Fprintf(c, "POST /mp HTTP/1.1\r\nHost: x\r\nContent-Type: %s\r\nContent-Length: %d\r\n\r\n",
			mw.FormDataContentType(), body.Len())
		_, _ = c.Write(body.Bytes())
		resp, err := http.ReadResponse(br, &http.Request{Method: "POST"})
		if err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		_ = c.Close()
		if resp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413 on multipart field count cap", resp.StatusCode)
		}
	})

	waitActiveConnsZero(t, srv)
}

// TestEvilResilienceStalledStreamingDoesNotStarveLiveness verifies that
// dozens of concurrent chunked uploads stalled mid-stream or mid-trailer on
// defaultStreamPool do not starve ready bodyless GET /live requests on
// defaultPool.
func TestEvilResilienceStalledStreamingDoesNotStarveLiveness(t *testing.T) {
	mux := uhttp.NewServeMux()
	var parked atomic.Int32
	mux.HandleFunc("POST /upload", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		parked.Add(1)
		defer parked.Add(-1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /live", func(w uhttp.ResponseWriter, _ *uhttp.Request) {
		_, _ = w.WriteString("alive")
	})

	srv, addr := startResilienceHTTPServer(t, mux, uhttp.Options{
		BodyTimeout: 2 * time.Second,
	})

	const nStalled = 48
	stalled := make([]net.Conn, 0, nStalled)
	defer func() {
		for _, c := range stalled {
			_ = c.Close()
		}
	}()

	for i := range nStalled {
		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("dial stalled #%d: %v", i, err)
		}
		stalled = append(stalled, c)
		// Send chunked request paused at trailer boundary ("1\r\na\r\n0\r\n" with no final CRLF).
		if _, err := io.WriteString(c, "POST /upload HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n1\r\na\r\n0\r\n"); err != nil {
			t.Fatalf("write stalled #%d: %v", i, err)
		}
	}

	deadline := time.Now().Add(1 * time.Second)
	for parked.Load() < nStalled/2 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}

	// Concurrent liveness probes must answer promptly while streaming workers sit parked.
	const nProbes = 16
	var wg sync.WaitGroup
	errs := make(chan error, nProbes)
	for i := range nProbes {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			c, err := net.DialTimeout("tcp", addr, 1*time.Second)
			if err != nil {
				errs <- fmt.Errorf("probe #%d dial: %w", id, err)
				return
			}
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(1 * time.Second))
			if _, err := io.WriteString(c, "GET /live HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
				errs <- fmt.Errorf("probe #%d write: %w", id, err)
				return
			}
			resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: "GET"})
			if err != nil {
				errs <- fmt.Errorf("probe #%d read: %w", id, err)
				return
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK || string(body) != "alive" {
				errs <- fmt.Errorf("probe #%d status=%d body=%q", id, resp.StatusCode, body)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	for _, c := range stalled {
		_ = c.Close()
	}
	stalled = nil
	waitActiveConnsZero(t, srv)
}
