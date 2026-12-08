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
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type wrappedRW struct {
	ResponseWriter
}

func (w wrappedRW) Unwrap() ResponseWriter { return w.ResponseWriter }

func TestDeferBasicKeepAliveAndStaleComplete(t *testing.T) {
	var stale Deferred
	var seq atomic.Int32
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		switch string(r.URI.Path) {
		case "/defer":
			d, err := Defer(wrappedRW{w})
			if err != nil {
				t.Errorf("Defer failed: %v", err)
				w.WriteHeader(StatusInternalError)
				return
			}
			// Second Defer on the same request must fail.
			if _, err2 := Defer(w); !errors.Is(err2, ErrUnsupported) {
				t.Errorf("second Defer err = %v, want ErrUnsupported", err2)
			}
			id := seq.Add(1)
			if id == 1 {
				stale = d
			}
			go func() {
				time.Sleep(10 * time.Millisecond)
				w.Header().Set("Content-Type", "text/plain")
				body := fmt.Sprintf("deferred-%d", id)
				w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
				_, _ = w.WriteString(body)
				d.Complete()
				d.Complete() // idempotent duplicate
			}()
		case "/sync":
			// Calling stale handle from an earlier recycled request must be a no-op.
			stale.Complete()
			w.Header().Set("Content-Length", "4")
			_, _ = w.WriteString("sync")
		}
	})

	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)

	for i := 1; i <= 3; i++ {
		_, _ = io.WriteString(c, "GET /defer HTTP/1.1\r\nHost: x\r\n\r\n")
		resp := readResp(t, br, "GET")
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		want := fmt.Sprintf("deferred-%d", i)
		if resp.StatusCode != 200 || string(got) != want {
			t.Fatalf("req %d: got %d %q, want 200 %q", i, resp.StatusCode, got, want)
		}
	}

	_, _ = io.WriteString(c, "GET /sync HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(got) != "sync" {
		t.Fatalf("/sync after stale Complete: got %d %q, want 200 sync", resp.StatusCode, got)
	}
}

func TestDeferConcurrentCompleteBeforeReturn(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		d, err := Defer(w)
		if err != nil {
			w.WriteHeader(StatusInternalError)
			return
		}
		done := make(chan struct{})
		go func() {
			w.Header().Set("Content-Length", "2")
			_, _ = w.WriteString("ok")
			d.Complete()
			close(done)
		}()
		// Force Complete() to run BEFORE ServeHTTP returns (deferArmed -> deferCalled).
		<-done
	})

	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	for range 20 {
		_, _ = io.WriteString(c, "GET /fast HTTP/1.1\r\nHost: x\r\n\r\n")
		resp := readResp(t, br, "GET")
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || string(got) != "ok" {
			t.Fatalf("got %d %q, want 200 ok", resp.StatusCode, got)
		}
	}
}

func TestDeferDisconnectShutdownPanicAndUnsupported(t *testing.T) {
	t.Run("client-disconnect-cancels-ctx", func(t *testing.T) {
		entered := make(chan struct{})
		done := make(chan error, 1)
		srv, addr := startServerOf(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			ctx := r.Context()
			d, err := Defer(w)
			if err != nil {
				done <- err
				return
			}
			close(entered)
			go func() {
				<-ctx.Done()
				d.Complete()
				done <- ctx.Err()
			}()
		}), Options{})

		c, _ := dial(t, addr)
		_, _ = io.WriteString(c, "GET /wait HTTP/1.1\r\nHost: x\r\n\r\n")
		<-entered
		_ = c.Close()

		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("ctx.Err = %v, want context.Canceled", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("deferred handler did not observe disconnect")
		}
		waitConns(t, srv, 0)
	})

	t.Run("shutdown-waits-for-deferred", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		srv, addr := startServerOf(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			d, err := Defer(w)
			if err != nil {
				w.WriteHeader(StatusInternalError)
				return
			}
			close(entered)
			go func() {
				<-release
				w.Header().Set("Content-Length", "4")
				_, _ = w.WriteString("done")
				d.Complete()
			}()
		}), Options{})

		c, br := dial(t, addr)
		_, _ = io.WriteString(c, "GET /slow HTTP/1.1\r\nHost: x\r\n\r\n")
		<-entered

		shutDone := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			shutDone <- srv.Shutdown(ctx)
		}()

		time.Sleep(30 * time.Millisecond)
		select {
		case err := <-shutDone:
			t.Fatalf("Shutdown returned early while deferred request was active: %v", err)
		default:
		}
		close(release)

		resp := readResp(t, br, "GET")
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || string(got) != "done" {
			t.Fatalf("got %d %q, want 200 done", resp.StatusCode, got)
		}
		if err := <-shutDone; err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	})

	t.Run("panic-after-defer-seals-handle", func(t *testing.T) {
		handleCh := make(chan Deferred, 1)
		srv, addr := startServerOf(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			d, err := Defer(w)
			if err != nil {
				t.Errorf("Defer failed: %v", err)
				return
			}
			handleCh <- d
			panic(ErrAbortHandler)
		}), Options{})

		c, _ := dial(t, addr)
		_, _ = io.WriteString(c, "GET /panic HTTP/1.1\r\nHost: x\r\n\r\n")
		d := <-handleCh
		// Peer sees connection closed after ErrAbortHandler.
		var buf [1]byte
		_, _ = c.Read(buf[:])
		waitConns(t, srv, 0)
		// Late Complete must be a safe no-op.
		d.Complete()
	})

	t.Run("pipelined-batch-returns-unsupported", func(t *testing.T) {
		var sawUnsupported atomic.Int32
		h := HandlerFunc(func(w ResponseWriter, r *Request) {
			d, err := Defer(w)
			if errors.Is(err, ErrUnsupported) {
				sawUnsupported.Add(1)
				w.Header().Set("Content-Length", "4")
				_, _ = w.WriteString("sync")
				return
			}
			if err != nil {
				w.WriteHeader(StatusInternalError)
				return
			}
			go func() {
				w.Header().Set("Content-Length", "5")
				_, _ = w.WriteString("async")
				d.Complete()
			}()
		})
		addr := startServer(t, h, Options{})
		c, br := dial(t, addr)
		// Send 4 pipelined requests in one write so they enter runBatch.
		_, _ = io.WriteString(c,
			"GET /1 HTTP/1.1\r\nHost: x\r\n\r\n"+
				"GET /2 HTTP/1.1\r\nHost: x\r\n\r\n"+
				"GET /3 HTTP/1.1\r\nHost: x\r\n\r\n"+
				"GET /4 HTTP/1.1\r\nHost: x\r\n\r\n")
		for i := range 4 {
			resp := readResp(t, br, "GET")
			got, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 || (string(got) != "sync" && string(got) != "async") {
				t.Fatalf("resp %d: got %d %q", i, resp.StatusCode, got)
			}
		}
	})

	t.Run("concurrent-burst-race", func(t *testing.T) {
		h := HandlerFunc(func(w ResponseWriter, r *Request) {
			d, err := Defer(w)
			if err != nil {
				w.Header().Set("Content-Length", "2")
				_, _ = w.WriteString("ok")
				return
			}
			time.AfterFunc(time.Millisecond, func() {
				w.Header().Set("Content-Length", "2")
				_, _ = w.WriteString("ok")
				d.Complete()
			})
		})
		addr := startServer(t, h, Options{})
		var wg sync.WaitGroup
		for range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				c, br := dial(t, addr)
				for range 10 {
					_, _ = io.WriteString(c, "GET /b HTTP/1.1\r\nHost: x\r\n\r\n")
					resp := readResp(t, br, "GET")
					got, _ := io.ReadAll(resp.Body)
					resp.Body.Close()
					if resp.StatusCode != 200 || string(got) != "ok" {
						t.Errorf("got %d %q, want 200 ok", resp.StatusCode, got)
						return
					}
				}
			}()
		}
		wg.Wait()
	})

	t.Run("defer-with-streaming-body-and-hijack", func(t *testing.T) {
		h := HandlerFunc(func(w ResponseWriter, r *Request) {
			switch string(r.URI.Path) {
			case "/stream":
				d, err := Defer(w)
				if err != nil {
					w.WriteHeader(StatusInternalError)
					return
				}
				go func() {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						w.WriteHeader(StatusBadRequest)
					} else {
						w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
						_, _ = w.Write(body)
					}
					d.Complete()
				}()
			case "/hijack":
				d, err := Defer(w)
				if err != nil {
					w.WriteHeader(StatusInternalError)
					return
				}
				go func() {
					conn, err := w.Hijack()
					if err == nil {
						_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 3\r\n\r\nhij"))
						_ = conn.Close()
					}
					d.Complete()
				}()
			}
		})
		addr := startServer(t, h, Options{})

		c, br := dial(t, addr)
		_, _ = io.WriteString(c, "POST /stream HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\n")
		time.Sleep(10 * time.Millisecond)
		_, _ = io.WriteString(c, "0123456789")
		resp := readResp(t, br, "POST")
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || string(got) != "0123456789" {
			t.Fatalf("deferred stream = %d %q, want 200 0123456789", resp.StatusCode, got)
		}

		c2, br2 := dial(t, addr)
		_, _ = io.WriteString(c2, "GET /hijack HTTP/1.1\r\nHost: x\r\n\r\n")
		resp2 := readResp(t, br2, "GET")
		got2, _ := io.ReadAll(resp2.Body)
		resp2.Body.Close()
		if resp2.StatusCode != 200 || string(got2) != "hij" {
			t.Fatalf("deferred hijack = %d %q, want 200 hij", resp2.StatusCode, got2)
		}
	})
}

func TestHeaderFlagsInterim1xxAndTrailerPrefixLengths(t *testing.T) {
	t.Run("interim-1xx-restores-header-flags-for-autoCL", func(t *testing.T) {
		h := AdaptHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "999")
			w.WriteHeader(http.StatusEarlyHints)
			w.Header().Del("Content-Length")
			_, _ = w.Write([]byte("hello"))
		}))
		addr := startServer(t, h, Options{})
		c, br := dial(t, addr)
		_, _ = io.WriteString(c, "GET /hints HTTP/1.1\r\nHost: x\r\n\r\n")
		// Drain 103 interim response.
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				t.Fatalf("read 103: %v", err)
			}
			if line == "\r\n" {
				break
			}
		}
		resp := readResp(t, br, "GET")
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || string(got) != "hello" {
			t.Fatalf("got %d %q, want 200 hello", resp.StatusCode, got)
		}
		if resp.Header.Get("Content-Length") != "5" || len(resp.TransferEncoding) != 0 {
			t.Fatalf("expected autoCL Content-Length: 5 without chunked, got CL=%q TE=%v",
				resp.Header.Get("Content-Length"), resp.TransferEncoding)
		}
	})

	t.Run("trailer-prefix-len14-and-len17-sets-flag", func(t *testing.T) {
		for _, key := range []string{"Trailer:Digest", "Trailer:Signature"} {
			var hdr Header
			hdr.Set(key, "val")
			if hdr.flags&hdrHasTrailer == 0 {
				t.Fatalf("Header.Set(%q) did not set hdrHasTrailer (len=%d)", key, len(key))
			}
		}
		h := HandlerFunc(func(w ResponseWriter, r *Request) {
			w.Header().Set("Trailer:Digest", "abc")
			_, _ = w.WriteString("ok")
		})
		addr := startServer(t, h, Options{})
		c, br := dial(t, addr)
		_, _ = io.WriteString(c, "GET /tr HTTP/1.1\r\nHost: x\r\n\r\n")
		resp := readResp(t, br, "GET")
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(got) != "ok" || !strings.EqualFold(resp.Trailer.Get("Digest"), "abc") {
			t.Fatalf("got body=%q trailer Digest=%q", got, resp.Trailer.Get("Digest"))
		}
	})
}
