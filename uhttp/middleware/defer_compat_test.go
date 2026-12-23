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
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/uhttp"
	"github.com/urpc/uio/uhttp/middleware"
)

// TestMiddlewareLoggerAndCompressSupportDeferredResponse reproduces M8: when a
// handler wrapped by middleware.Logger and middleware.Compress calls
// uhttp.Defer(w) and writes the response after ServeHTTP returns, the pooled
// wrappers must remain live until Deferred.Complete() runs rather than being
// reset and returned to sync.Pool while the deferred writer is in flight.
func TestMiddlewareLoggerAndCompressSupportDeferredResponse(t *testing.T) {
	var mu sync.Mutex
	var entries []middleware.LogEntry

	wantBody := bytes.Repeat([]byte("deferred-compressible-payload-"), 100)

	base := uhttp.HandlerFunc(func(w uhttp.ResponseWriter, _ *uhttp.Request) {
		d, err := uhttp.Defer(w)
		if err != nil {
			t.Errorf("Defer failed: %v", err)
			w.WriteHeader(uhttp.StatusInternalError)
			return
		}
		go func() {
			time.Sleep(15 * time.Millisecond)
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write(wantBody)
			d.Complete()
		}()
	})

	wrapped := middleware.Chain(
		base,
		middleware.Logger(func(e middleware.LogEntry) {
			mu.Lock()
			entries = append(entries, e)
			mu.Unlock()
		}),
		middleware.CompressWith(middleware.CompressConfig{MinSize: 64}),
	)

	srv := uhttp.NewServer(uhttp.Options{Handler: wrapped})
	started := make(chan struct{})
	srv.Events().Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(started) }}
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve() }()
	<-started
	t.Cleanup(func() {
		_ = srv.Close()
		<-serveDone
	})
	ln, err := srv.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	client := &http.Client{
		Transport: &http.Transport{DisableCompression: true},
		Timeout:   2 * time.Second,
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/defer", nil)
			req.Header.Set("Accept-Encoding", "gzip")
			resp, rerr := client.Do(req)
			if rerr != nil {
				t.Errorf("client.Do: %v", rerr)
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusCreated {
				t.Errorf("status = %d, want 201", resp.StatusCode)
				return
			}
			if resp.Header.Get("Content-Encoding") != "gzip" {
				t.Errorf("Content-Encoding = %q, want gzip", resp.Header.Get("Content-Encoding"))
				return
			}
			gr, gerr := gzip.NewReader(resp.Body)
			if gerr != nil {
				t.Errorf("gzip.NewReader: %v", gerr)
				return
			}
			got, _ := io.ReadAll(gr)
			_ = gr.Close()
			if !bytes.Equal(got, wantBody) {
				t.Errorf("decompressed len=%d, want %d", len(got), len(wantBody))
			}
		}()
	}
	wg.Wait()

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(entries)
		mu.Unlock()
		if n == 8 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(entries) != 8 {
		t.Fatalf("got %d log entries, want 8", len(entries))
	}
	for i, e := range entries {
		if e.Status != http.StatusCreated || e.BytesWritten <= 0 {
			t.Fatalf("entry[%d] = (status=%d, bytes=%d), want (201, >0)", i, e.Status, e.BytesWritten)
		}
	}
}

// TestMiddlewareLoggerAndCompressDeferAsyncHijackBeforeReturn verifies that
// when a handler wrapped by Logger and Compress calls Defer(w) and an async
// goroutine invokes Hijack or SwitchProtocols BEFORE ServeHTTP returns,
// neither middleware wrapper nor ResponseWriter is finalized or recycled to
// sync.Pool until Deferred.Complete() is explicitly invoked.
func TestMiddlewareLoggerAndCompressDeferAsyncHijackBeforeReturn(t *testing.T) {
	for _, tc := range []struct {
		name           string
		switchProtocol bool
	}{
		{name: "hijack", switchProtocol: false},
		{name: "switch_protocols", switchProtocol: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logged := make(chan middleware.LogEntry, 2)
			hijacked := make(chan struct{})
			allowComplete := make(chan struct{})

			base := uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
				d, err := uhttp.Defer(w)
				if err != nil {
					t.Errorf("Defer failed: %v", err)
					w.WriteHeader(uhttp.StatusInternalError)
					return
				}
				go func() {
					var (
						conn uio.Conn
						herr error
					)
					if tc.switchProtocol {
						conn, herr = w.SwitchProtocols("demo")
					} else {
						conn, herr = w.Hijack()
					}
					close(hijacked)
					if herr != nil {
						t.Errorf("handoff failed: %v", herr)
						d.Complete()
						return
					}
					// Hold past ServeHTTP's return before completing to prove
					// wrappers stay alive and unrecycled until d.Complete().
					<-allowComplete
					// r must still be readable and unrecycled before Complete.
					if gotPath := string(r.URI.Path); gotPath != "/handoff" {
						t.Errorf("r.URI.Path = %q, want /handoff", gotPath)
					}
					if tc.switchProtocol {
						_, _ = conn.Write([]byte("upgraded"))
					} else {
						_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 3\r\n\r\nhij"))
					}
					_ = conn.Close()
					d.Complete()
				}()
				// Force Hijack/SwitchProtocols to run BEFORE ServeHTTP returns.
				<-hijacked
			})

			wrapped := middleware.Chain(
				base,
				middleware.Logger(func(e middleware.LogEntry) {
					logged <- e
				}),
				middleware.CompressWith(middleware.CompressConfig{MinSize: 64}),
			)

			srv := uhttp.NewServer(uhttp.Options{Handler: wrapped})
			started := make(chan struct{})
			srv.Events().Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(started) }}
			serveDone := make(chan error, 1)
			go func() { serveDone <- srv.Serve() }()
			<-started
			t.Cleanup(func() {
				_ = srv.Close()
				<-serveDone
			})
			ln, err := srv.Listen("127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}

			c, err := net.Dial("tcp", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()

			if tc.switchProtocol {
				_, _ = io.WriteString(c, "GET /handoff HTTP/1.1\r\nHost: x\r\nAccept-Encoding: gzip\r\nConnection: Upgrade\r\nUpgrade: demo\r\n\r\n")
			} else {
				_, _ = io.WriteString(c, "GET /handoff HTTP/1.1\r\nHost: x\r\nAccept-Encoding: gzip\r\n\r\n")
			}

			// Wait until Hijack/SwitchProtocols ran and ServeHTTP returned.
			select {
			case <-hijacked:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for async handoff")
			}
			// Give ServeHTTP's return path a moment: Logger must NOT have fired
			// or recycled its wrapper before d.Complete() is called.
			select {
			case e := <-logged:
				t.Fatalf("Logger finalized prematurely before Deferred.Complete(): %+v", e)
			case <-time.After(30 * time.Millisecond):
			}

			close(allowComplete)

			raw, err := io.ReadAll(c)
			if err != nil {
				t.Fatal(err)
			}
			if tc.switchProtocol {
				if !bytes.Contains(raw, []byte("HTTP/1.1 101 Switching Protocols")) || !bytes.Contains(raw, []byte("upgraded")) {
					t.Fatalf("unexpected 101 payload: %q", raw)
				}
			} else {
				if !bytes.Contains(raw, []byte("HTTP/1.1 200 OK")) || !bytes.HasSuffix(raw, []byte("hij")) {
					t.Fatalf("unexpected hijack payload: %q", raw)
				}
			}

			select {
			case e := <-logged:
				if !e.Hijacked || e.Path != "/handoff" {
					t.Fatalf("log entry = %+v, want Hijacked=true Path=/handoff", e)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Logger did not emit entry after Deferred.Complete()")
			}
		})
	}
}

// TestMiddlewareRequestIDTimeoutAndRecoverWithDefer verifies that:
//   - RequestID preserves the request ID on r.Context() until Deferred.Complete()
//   - Timeout keeps its deadline active (neither canceling on ServeHTTP return
//     nor racing on r.ctx) until Deferred.Complete()
//   - Recover does not swallow a post-Defer panic into a stuck deferWaiting
//     connection, and Logger/Compress retire their wrappers to GC on panic
//     instead of recycling them into sync.Pool while an async goroutine runs.
func TestMiddlewareRequestIDTimeoutAndRecoverWithDefer(t *testing.T) {
	t.Run("requestid_and_timeout_persist_across_defer", func(t *testing.T) {
		var mu sync.Mutex
		var loggedIDs []string

		base := uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			d, err := uhttp.Defer(w)
			if err != nil {
				t.Errorf("Defer: %v", err)
				w.WriteHeader(uhttp.StatusInternalError)
				return
			}
			go func() {
				time.Sleep(15 * time.Millisecond)
				ctx := r.Context()
				if err := ctx.Err(); err != nil {
					t.Errorf("deferred r.Context() canceled early: %v", err)
				}
				if _, ok := ctx.Deadline(); !ok {
					t.Errorf("deferred r.Context() lost Timeout deadline")
				}
				id := middleware.GetRequestID(ctx)
				w.Header().Set("Content-Type", "text/plain")
				_, _ = w.WriteString("id=" + id)
				d.Complete()
			}()
		})

		wrapped := middleware.Chain(
			base,
			middleware.RequestID(),
			middleware.Logger(func(e middleware.LogEntry) {
				mu.Lock()
				loggedIDs = append(loggedIDs, e.RequestID)
				mu.Unlock()
			}),
			middleware.Timeout(2*time.Second),
		)

		srv := uhttp.NewServer(uhttp.Options{Handler: wrapped})
		started := make(chan struct{})
		srv.Events().Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(started) }}
		serveDone := make(chan error, 1)
		go func() { serveDone <- srv.Serve() }()
		<-started
		t.Cleanup(func() {
			_ = srv.Close()
			<-serveDone
		})
		ln, err := srv.Listen("127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}

		client := &http.Client{Timeout: 2 * time.Second}
		for i := range 4 {
			req, _ := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/ctx", nil)
			wantID := "req-defer-" + string(rune('a'+i))
			req.Header.Set(middleware.DefaultRequestIDHeader, wantID)
			resp, rerr := client.Do(req)
			if rerr != nil {
				t.Fatalf("req %d: %v", i, rerr)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK || string(body) != "id="+wantID {
				t.Fatalf("req %d: got %d %q, want 200 %q", i, resp.StatusCode, body, "id="+wantID)
			}
		}

		mu.Lock()
		defer mu.Unlock()
		if len(loggedIDs) != 4 {
			t.Fatalf("got %d logged entries, want 4", len(loggedIDs))
		}
		for i, id := range loggedIDs {
			wantID := "req-defer-" + string(rune('a'+i))
			if id != wantID {
				t.Fatalf("loggedIDs[%d] = %q, want %q", i, id, wantID)
			}
		}
	})

	t.Run("recover_and_pooled_wrappers_panic_after_defer", func(t *testing.T) {
		releaseStray := make(chan struct{})
		strayDone := make(chan struct{})
		var onPanicCalled sync.Once
		panicSeen := make(chan struct{})
		var reqNum int
		var reqMu sync.Mutex

		base := uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			reqMu.Lock()
			reqNum++
			n := reqNum
			reqMu.Unlock()
			if n == 1 {
				d, err := uhttp.Defer(w)
				if err != nil {
					t.Errorf("Defer: %v", err)
					return
				}
				go func() {
					defer close(strayDone)
					<-releaseStray
					// Touch wrapped w (Compress+Logger) after conn 1 panicked
					// and conn 2 reused the server — under -race this verifies
					// wrappers were retired to GC rather than recycled.
					_, _ = w.WriteString("late-after-panic")
					d.Complete()
				}()
				panic("boom-after-defer")
			}
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.WriteString("healthy-response-" + string(bytes.Repeat([]byte("x"), 128)))
		})

		wrapped := middleware.Chain(
			base,
			middleware.Logger(func(middleware.LogEntry) {}),
			middleware.CompressWith(middleware.CompressConfig{MinSize: 64}),
			middleware.RecoverWith(middleware.RecoverConfig{
				OnPanic: func(w uhttp.ResponseWriter, r *uhttp.Request, v any, stack []byte) {
					onPanicCalled.Do(func() { close(panicSeen) })
				},
			}),
		)

		srv := uhttp.NewServer(uhttp.Options{Handler: wrapped})
		started := make(chan struct{})
		srv.Events().Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(started) }}
		serveDone := make(chan error, 1)
		go func() { serveDone <- srv.Serve() }()
		<-started
		t.Cleanup(func() {
			_ = srv.Close()
			<-serveDone
		})
		ln, err := srv.Listen("127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}

		// Request 1 panics after Defer; Recover must abort the connection cleanly.
		c1, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(c1, "GET /boom HTTP/1.1\r\nHost: x\r\nAccept-Encoding: gzip\r\n\r\n")
		var buf [1]byte
		_, _ = c1.Read(buf[:])
		_ = c1.Close()

		select {
		case <-panicSeen:
		case <-time.After(2 * time.Second):
			t.Fatal("Recover OnPanic was not invoked")
		}

		// Request 2 must succeed cleanly without touching conn 1's retired wrappers.
		client := &http.Client{Transport: &http.Transport{DisableCompression: true}, Timeout: 2 * time.Second}
		for range 4 {
			req, _ := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/ok", nil)
			req.Header.Set("Accept-Encoding", "gzip")
			resp, rerr := client.Do(req)
			if rerr != nil {
				t.Fatalf("healthy req: %v", rerr)
			}
			gr, gerr := gzip.NewReader(resp.Body)
			if gerr != nil {
				resp.Body.Close()
				t.Fatalf("gzip reader: %v", gerr)
			}
			body, _ := io.ReadAll(gr)
			_ = gr.Close()
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK || !bytes.HasPrefix(body, []byte("healthy-response-")) {
				t.Fatalf("healthy req = %d %q", resp.StatusCode, body)
			}
		}

		close(releaseStray)
		<-strayDone
	})

	t.Run("sync_fast_path_complete_before_return_full_stack", func(t *testing.T) {
		// Exercises deferArmed -> deferCalled (Complete() called synchronously
		// before ServeHTTP returns) across the full middleware chain, including
		// both small (<MinSize passthrough) and large (gzip) responses to verify
		// innermost-to-outermost OnDefer hook ordering (Compress before Logger).
		var mu sync.Mutex
		var entries []middleware.LogEntry

		largeBody := bytes.Repeat([]byte("sync-fast-path-compress-"), 40)
		smallBody := []byte("tiny")

		base := uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			d, err := uhttp.Defer(w)
			if err != nil {
				t.Errorf("Defer: %v", err)
				w.WriteHeader(uhttp.StatusInternalError)
				return
			}
			w.Header().Set("Content-Type", "text/plain")
			if string(r.URI.Path) == "/small" {
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write(smallBody)
			} else {
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write(largeBody)
			}
			d.Complete()
		})

		wrapped := middleware.Chain(
			base,
			middleware.RequestID(),
			middleware.Logger(func(e middleware.LogEntry) {
				e.Path = strings.Clone(e.Path)
				mu.Lock()
				entries = append(entries, e)
				mu.Unlock()
			}),
			middleware.Timeout(2*time.Second),
			middleware.CompressWith(middleware.CompressConfig{MinSize: 64}),
		)

		srv := uhttp.NewServer(uhttp.Options{Handler: wrapped})
		started := make(chan struct{})
		srv.Events().Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(started) }}
		serveDone := make(chan error, 1)
		go func() { serveDone <- srv.Serve() }()
		<-started
		t.Cleanup(func() {
			_ = srv.Close()
			<-serveDone
		})
		ln, err := srv.Listen("127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}

		client := &http.Client{
			Transport: &http.Transport{DisableCompression: true},
			Timeout:   2 * time.Second,
		}

		// Small response (<MinSize): Compress switches to passthrough inside
		// OnDefer hook, and Logger sees final status 202 + non-zero bytes.
		req1, _ := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/small", nil)
		req1.Header.Set("Accept-Encoding", "gzip")
		req1.Header.Set(middleware.DefaultRequestIDHeader, "fast-small")
		resp1, err := client.Do(req1)
		if err != nil {
			t.Fatalf("small req: %v", err)
		}
		got1, _ := io.ReadAll(resp1.Body)
		resp1.Body.Close()
		if resp1.StatusCode != http.StatusAccepted || resp1.Header.Get("Content-Encoding") != "" || !bytes.Equal(got1, smallBody) {
			t.Fatalf("small resp = (%d, ce=%q, %q)", resp1.StatusCode, resp1.Header.Get("Content-Encoding"), got1)
		}

		// Large response (>=MinSize): Compress closes gzip inside OnDefer hook,
		// and Logger sees final status 201 + compressed bytes written.
		req2, _ := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/large", nil)
		req2.Header.Set("Accept-Encoding", "gzip")
		req2.Header.Set(middleware.DefaultRequestIDHeader, "fast-large")
		resp2, err := client.Do(req2)
		if err != nil {
			t.Fatalf("large req: %v", err)
		}
		if resp2.StatusCode != http.StatusCreated || resp2.Header.Get("Content-Encoding") != "gzip" {
			resp2.Body.Close()
			t.Fatalf("large resp = (%d, ce=%q)", resp2.StatusCode, resp2.Header.Get("Content-Encoding"))
		}
		gr, err := gzip.NewReader(resp2.Body)
		if err != nil {
			resp2.Body.Close()
			t.Fatalf("gzip.NewReader: %v", err)
		}
		got2, _ := io.ReadAll(gr)
		_ = gr.Close()
		resp2.Body.Close()
		if !bytes.Equal(got2, largeBody) {
			t.Fatalf("large body len = %d, want %d", len(got2), len(largeBody))
		}

		mu.Lock()
		defer mu.Unlock()
		if len(entries) != 2 {
			t.Fatalf("got %d log entries, want 2", len(entries))
		}
		if entries[0].RequestID != "fast-small" || entries[0].Status != http.StatusAccepted || entries[0].BytesWritten != int64(len(smallBody)) {
			t.Fatalf("entries[0] = %+v, want id=fast-small status=202 bytes=%d", entries[0], len(smallBody))
		}
		if entries[1].RequestID != "fast-large" || entries[1].Status != http.StatusCreated || entries[1].BytesWritten <= 0 {
			t.Fatalf("entries[1] = %+v, want id=fast-large status=201 bytes>0", entries[1])
		}
	})

	t.Run("timeout_context_expires_while_deferred", func(t *testing.T) {
		ctxExpired := make(chan error, 1)
		base := uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			d, err := uhttp.Defer(w)
			if err != nil {
				t.Errorf("Defer: %v", err)
				return
			}
			go func() {
				<-r.Context().Done()
				ctxExpired <- r.Context().Err()
				w.WriteHeader(uhttp.StatusGatewayTimeout)
				_, _ = w.WriteString("timeout")
				d.Complete()
			}()
		})

		wrapped := middleware.Chain(base, middleware.Timeout(30*time.Millisecond))
		srv := uhttp.NewServer(uhttp.Options{Handler: wrapped})
		started := make(chan struct{})
		srv.Events().Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(started) }}
		serveDone := make(chan error, 1)
		go func() { serveDone <- srv.Serve() }()
		<-started
		t.Cleanup(func() {
			_ = srv.Close()
			<-serveDone
		})
		ln, err := srv.Listen("127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}

		client := &http.Client{Timeout: 2 * time.Second}
		resp, err := client.Get("http://" + ln.Addr().String() + "/slow")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusGatewayTimeout || string(body) != "timeout" {
			t.Fatalf("got %d %q, want 504 timeout", resp.StatusCode, body)
		}
		if err := <-ctxExpired; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("ctx.Err = %v, want context.DeadlineExceeded", err)
		}
	})

	t.Run("default_recover_panic_after_defer_does_not_write_500", func(t *testing.T) {
		strayDone := make(chan struct{})
		releaseStray := make(chan struct{})

		base := uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			if string(r.URI.Path) == "/boom" {
				d, err := uhttp.Defer(w)
				if err != nil {
					t.Errorf("Defer: %v", err)
					return
				}
				go func() {
					defer close(strayDone)
					<-releaseStray
					_, _ = w.WriteString("late")
					d.Complete()
				}()
				panic("default-recover-boom")
			}
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.WriteString("ok")
		})

		wrapped := middleware.Chain(
			base,
			middleware.Logger(func(middleware.LogEntry) {}),
			middleware.CompressWith(middleware.CompressConfig{MinSize: 16}),
			middleware.Recover(),
		)
		srv := uhttp.NewServer(uhttp.Options{Handler: wrapped})
		started := make(chan struct{})
		srv.Events().Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(started) }}
		serveDone := make(chan error, 1)
		go func() { serveDone <- srv.Serve() }()
		<-started
		t.Cleanup(func() {
			_ = srv.Close()
			<-serveDone
		})
		ln, err := srv.Listen("127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}

		c1, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(c1, "GET /boom HTTP/1.1\r\nHost: x\r\n\r\n")
		_ = c1.SetReadDeadline(time.Now().Add(2 * time.Second))
		raw, _ := io.ReadAll(c1)
		_ = c1.Close()
		if len(raw) != 0 {
			t.Fatalf("default Recover wrote response on post-Defer panic: %q", raw)
		}

		resp, err := (&http.Client{Timeout: 2 * time.Second}).Get("http://" + ln.Addr().String() + "/ok")
		if err != nil {
			t.Fatalf("healthy req: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(body) != "ok" {
			t.Fatalf("healthy req = %d %q, want 200 ok", resp.StatusCode, body)
		}

		close(releaseStray)
		<-strayDone
	})

	t.Run("logger_sees_original_path_across_strip_prefix_when_deferred", func(t *testing.T) {
		var mu sync.Mutex
		var loggedPaths []string

		inner := uhttp.StripPrefix("/api", uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			if string(r.URI.Path) == "/sync" {
				_, _ = w.Write(r.URI.Path)
				return
			}
			d, err := uhttp.Defer(w)
			if err != nil {
				t.Errorf("Defer: %v", err)
				return
			}
			go func() {
				defer d.Complete()
				time.Sleep(5 * time.Millisecond)
				_, _ = w.Write(r.URI.Path)
			}()
		}))
		wrapped := middleware.Chain(
			inner,
			middleware.Logger(func(e middleware.LogEntry) {
				mu.Lock()
				loggedPaths = append(loggedPaths, strings.Clone(e.Path))
				mu.Unlock()
			}),
		)

		srv := uhttp.NewServer(uhttp.Options{Handler: wrapped})
		started := make(chan struct{})
		srv.Events().Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(started) }}
		serveDone := make(chan error, 1)
		go func() { serveDone <- srv.Serve() }()
		<-started
		t.Cleanup(func() {
			_ = srv.Close()
			<-serveDone
		})
		ln, err := srv.Listen("127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}

		client := &http.Client{Timeout: 2 * time.Second}
		for _, tc := range []struct{ reqPath, wantBody string }{
			{"/api/sync", "/sync"},
			{"/api/async", "/async"},
		} {
			resp, rerr := client.Get("http://" + ln.Addr().String() + tc.reqPath)
			if rerr != nil {
				t.Fatalf("GET %s: %v", tc.reqPath, rerr)
			}
			got, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK || string(got) != tc.wantBody {
				t.Fatalf("GET %s = %d %q, want 200 %q", tc.reqPath, resp.StatusCode, got, tc.wantBody)
			}
		}

		mu.Lock()
		defer mu.Unlock()
		if len(loggedPaths) != 2 || loggedPaths[0] != "/api/sync" || loggedPaths[1] != "/api/async" {
			t.Fatalf("Logger paths = %v, want [/api/sync /api/async]", loggedPaths)
		}
	})

	t.Run("timeout_and_requestid_restore_prev_context_for_outer_OnDefer", func(t *testing.T) {
		type outerObserved struct {
			ctxErr error
			reqID  string
		}
		var mu sync.Mutex
		var outerSeen []outerObserved
		var loggedIDs []string

		outerMW := func(next uhttp.Handler) uhttp.Handler {
			return uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
				record := func(completed bool) {
					if !completed {
						return
					}
					mu.Lock()
					outerSeen = append(outerSeen, outerObserved{
						ctxErr: r.Context().Err(),
						reqID:  middleware.GetRequestID(r.Context()),
					})
					mu.Unlock()
				}
				defer func() {
					if uhttp.IsDeferred(w) && uhttp.OnDefer(w, record) {
						return
					}
					record(true)
				}()
				next.ServeHTTP(w, r)
			})
		}

		base := uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			if string(r.URI.Path) == "/sync" {
				_, _ = w.WriteString(middleware.GetRequestID(r.Context()))
				return
			}
			d, err := uhttp.Defer(w)
			if err != nil {
				t.Errorf("Defer: %v", err)
				return
			}
			go func() {
				defer d.Complete()
				time.Sleep(5 * time.Millisecond)
				if err := r.Context().Err(); err != nil {
					t.Errorf("deferred handler saw canceled ctx: %v", err)
				}
				_, _ = w.WriteString(middleware.GetRequestID(r.Context()))
			}()
		})

		wrapped := middleware.Chain(
			base,
			outerMW,
			middleware.RequestID(),
			middleware.Logger(func(e middleware.LogEntry) {
				mu.Lock()
				loggedIDs = append(loggedIDs, strings.Clone(e.RequestID))
				mu.Unlock()
			}),
			middleware.Timeout(2*time.Second),
		)

		srv := uhttp.NewServer(uhttp.Options{Handler: wrapped})
		started := make(chan struct{})
		srv.Events().Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(started) }}
		serveDone := make(chan error, 1)
		go func() { serveDone <- srv.Serve() }()
		<-started
		t.Cleanup(func() {
			_ = srv.Close()
			<-serveDone
		})
		ln, err := srv.Listen("127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}

		client := &http.Client{Timeout: 2 * time.Second}
		for _, tc := range []struct{ path, id string }{
			{"/sync", "req-sync-1"},
			{"/async", "req-async-2"},
		} {
			req, _ := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+tc.path, nil)
			req.Header.Set("X-Request-Id", tc.id)
			resp, rerr := client.Do(req)
			if rerr != nil {
				t.Fatalf("GET %s: %v", tc.path, rerr)
			}
			got, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK || string(got) != tc.id {
				t.Fatalf("GET %s = %d %q, want 200 %q", tc.path, resp.StatusCode, got, tc.id)
			}
		}

		mu.Lock()
		defer mu.Unlock()
		if len(loggedIDs) != 2 || loggedIDs[0] != "req-sync-1" || loggedIDs[1] != "req-async-2" {
			t.Fatalf("Logger RequestIDs = %v, want [req-sync-1 req-async-2]", loggedIDs)
		}
		if len(outerSeen) != 2 {
			t.Fatalf("outerSeen len = %d, want 2", len(outerSeen))
		}
		// Both sync and deferred paths must restore prev context before outerMW
		// runs: r.Context() is uncanceled and no longer carries inner RequestID.
		for i, obs := range outerSeen {
			if obs.ctxErr != nil || obs.reqID != "" {
				t.Fatalf("outerSeen[%d] = %+v, want {ctxErr:<nil> reqID:\"\"}", i, obs)
			}
		}
	})
}
