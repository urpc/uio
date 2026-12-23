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
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urpc/uio"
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

	t.Run("strip-prefix-preserves-path-until-complete", func(t *testing.T) {
		h := StripPrefix("/api", HandlerFunc(func(w ResponseWriter, r *Request) {
			d, err := Defer(w)
			if err != nil {
				w.WriteHeader(StatusInternalError)
				return
			}
			go func() {
				time.Sleep(10 * time.Millisecond)
				got := string(r.URI.Path)
				w.Header().Set("Content-Length", fmt.Sprintf("%d", len(got)))
				_, _ = w.WriteString(got)
				d.Complete()
			}()
		}))
		addr := startServer(t, h, Options{})
		c, br := dial(t, addr)
		for range 5 {
			_, _ = io.WriteString(c, "GET /api/items HTTP/1.1\r\nHost: x\r\n\r\n")
			resp := readResp(t, br, "GET")
			got, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 || string(got) != "/items" {
				t.Fatalf("StripPrefix deferred = %d %q, want 200 /items", resp.StatusCode, got)
			}
		}
	})

	t.Run("panic-after-defer-with-spawned-goroutine-retires-asyncstate", func(t *testing.T) {
		// Regression: if a handler calls Defer(w), spawns a goroutine that still
		// reads r / writes w, and then panics inside ServeHTTP, abortRun must
		// retire asyncState to GC (not recycle it into asyncPool) so subsequent
		// requests on new connections never race with the stray goroutine.
		strayDone := make(chan struct{})
		releaseStray := make(chan struct{})
		var reqNum atomic.Int32
		srv, addr := startServerOf(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			if reqNum.Add(1) == 1 {
				d, err := Defer(w)
				if err != nil {
					t.Errorf("Defer: %v", err)
					return
				}
				go func() {
					defer close(strayDone)
					<-releaseStray
					// Touch r and w after the server closed conn #1 and served
					// conn #2 — under -race this catches any premature recycle.
					_ = string(r.URI.Path)
					_ = r.Header.Get("X-Tag")
					_, _ = w.WriteString("late")
					d.Complete()
				}()
				panic(ErrAbortHandler)
			}
			w.Header().Set("Content-Length", "2")
			_, _ = w.WriteString("ok")
		}), Options{})

		// Connection 1 triggers streaming body + Defer + panic.
		c1, _ := dial(t, addr)
		_, _ = io.WriteString(c1, "POST /panic-stream HTTP/1.1\r\nHost: x\r\nX-Tag: c1\r\nTransfer-Encoding: chunked\r\n\r\n1\r\na\r\n")
		var b [1]byte
		_, _ = c1.Read(b[:])
		waitConns(t, srv, 0)

		// Serve several subsequent requests on fresh connections to exercise
		// asyncPool reuse while the stray goroutine from conn 1 is still alive.
		c2, br2 := dial(t, addr)
		for range 8 {
			_, _ = io.WriteString(c2, "GET /fresh HTTP/1.1\r\nHost: x\r\nX-Tag: c2\r\n\r\n")
			resp := readResp(t, br2, "GET")
			got, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 || string(got) != "ok" {
				t.Fatalf("subsequent req = %d %q, want 200 ok", resp.StatusCode, got)
			}
		}

		close(releaseStray)
		<-strayDone
	})

	t.Run("custom-middleware-OnDefer-public-api", func(t *testing.T) {
		var order []string
		var mu sync.Mutex
		record := func(s string) {
			mu.Lock()
			order = append(order, s)
			mu.Unlock()
		}
		customMW := func(name string, next Handler) Handler {
			return HandlerFunc(func(w ResponseWriter, r *Request) {
				ww := wrappedRW{w}
				completed := false
				defer func() {
					if IsDeferred(ww) && OnDefer(ww, func(done bool) {
						record(fmt.Sprintf("%s:%v", name, done))
					}) {
						return
					}
					record(fmt.Sprintf("%s:sync:%v", name, completed))
				}()
				next.ServeHTTP(ww, r)
				completed = true
			})
		}

		release := make(chan struct{})
		base := HandlerFunc(func(w ResponseWriter, r *Request) {
			if IsDeferred(w) {
				t.Errorf("IsDeferred true before Defer")
			}
			d, err := Defer(w)
			if err != nil {
				t.Errorf("Defer: %v", err)
				return
			}
			if !IsDeferred(w) {
				t.Errorf("IsDeferred false after Defer")
			}
			go func() {
				<-release
				w.Header().Set("Content-Length", "2")
				_, _ = w.WriteString("ok")
				d.Complete()
			}()
		})
		h := customMW("outer", customMW("inner", base))
		addr := startServer(t, h, Options{})

		c, br := dial(t, addr)
		_, _ = io.WriteString(c, "GET /custom HTTP/1.1\r\nHost: x\r\n\r\n")
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		earlyLen := len(order)
		mu.Unlock()
		if earlyLen != 0 {
			t.Fatalf("custom OnDefer hooks ran before Complete: %v", order)
		}
		close(release)
		resp := readResp(t, br, "GET")
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || string(got) != "ok" {
			t.Fatalf("got %d %q, want 200 ok", resp.StatusCode, got)
		}
		mu.Lock()
		gotOrder := strings.Join(order, ",")
		mu.Unlock()
		if gotOrder != "inner:true,outer:true" {
			t.Fatalf("hook order = %q, want inner:true,outer:true", gotOrder)
		}
	})

	t.Run("OnDefer-boundary-guards", func(t *testing.T) {
		var (
			nilFnResult     bool
			notDeferredRes  bool
			afterReturnRes  bool
			isDeferredAsync bool
			lateCheckDone   = make(chan struct{})
			allowComplete   = make(chan struct{})
			nonDeferChecked = make(chan struct{})
			deferDispatched = make(chan struct{})
		)
		h := HandlerFunc(func(w ResponseWriter, r *Request) {
			switch string(r.URI.Path) {
			case "/sync":
				notDeferredRes = OnDefer(w, func(bool) {})
				close(nonDeferChecked)
				w.Header().Set("Content-Length", "2")
				_, _ = w.WriteString("ok")
			case "/defer":
				d, err := Defer(w)
				if err != nil {
					t.Errorf("Defer: %v", err)
					return
				}
				nilFnResult = OnDefer(w, nil)
				close(deferDispatched)
				go func() {
					<-allowComplete
					// After ServeHTTP returned (deferWaiting), IsDeferred stays
					// true (atomic) while OnDefer rejects late registration.
					isDeferredAsync = IsDeferred(w)
					afterReturnRes = OnDefer(w, func(bool) {
						t.Errorf("late OnDefer hook must not run")
					})
					close(lateCheckDone)
					w.Header().Set("Content-Length", "2")
					_, _ = w.WriteString("ok")
					d.Complete()
				}()
			}
		})
		// Wrap task execution so we know deterministically when a.run() has
		// returned (after CAS deferArmed -> deferWaiting) with zero sleeps.
		var deferTaskReturned atomic.Bool
		deferRunDone := make(chan struct{})
		exec := &observeTaskExecutor{
			afterTask: func() {
				select {
				case <-deferDispatched:
					if deferTaskReturned.CompareAndSwap(false, true) {
						close(deferRunDone)
					}
				default:
				}
			},
		}
		addr := startServer(t, h, Options{Executor: exec})

		// Non-deferred request: OnDefer returns false.
		c, br := dial(t, addr)
		_, _ = io.WriteString(c, "GET /sync HTTP/1.1\r\nHost: x\r\n\r\n")
		resp := readResp(t, br, "GET")
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		<-nonDeferChecked
		if notDeferredRes {
			t.Fatal("OnDefer on non-deferred request = true, want false")
		}

		// Deferred request: nil fn and post-return registration both return false.
		_, _ = io.WriteString(c, "GET /defer HTTP/1.1\r\nHost: x\r\n\r\n")
		<-deferRunDone
		close(allowComplete)
		resp = readResp(t, br, "GET")
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		<-lateCheckDone
		if nilFnResult {
			t.Fatal("OnDefer(w, nil) = true, want false")
		}
		if !isDeferredAsync {
			t.Fatal("IsDeferred(w) in async deferWaiting = false, want true")
		}
		if afterReturnRes {
			t.Fatal("OnDefer after ServeHTTP returned = true, want false")
		}
		if IsDeferred(nil) || OnDefer(nil, func(bool) {}) {
			t.Fatal("IsDeferred/OnDefer(nil) must return false")
		}
	})

	t.Run("custom-middleware-OnDefer-sync-fast-path-and-panic", func(t *testing.T) {
		var mu sync.Mutex
		var events []string
		record := func(s string) {
			mu.Lock()
			events = append(events, s)
			mu.Unlock()
		}
		mw := func(name string, next Handler) Handler {
			return HandlerFunc(func(w ResponseWriter, r *Request) {
				ww := wrappedRW{w}
				completed := false
				defer func() {
					if IsDeferred(ww) && OnDefer(ww, func(done bool) {
						record(fmt.Sprintf("%s:%v", name, done))
					}) {
						return
					}
					record(fmt.Sprintf("%s:sync:%v", name, completed))
				}()
				next.ServeHTTP(ww, r)
				completed = true
			})
		}

		base := HandlerFunc(func(w ResponseWriter, r *Request) {
			switch string(r.URI.Path) {
			case "/fast":
				d, err := Defer(w)
				if err != nil {
					t.Errorf("Defer: %v", err)
					return
				}
				// Synchronous Complete() before ServeHTTP returns (deferArmed -> deferCalled).
				w.Header().Set("Content-Length", "4")
				_, _ = w.WriteString("fast")
				d.Complete()
			case "/panic":
				_, err := Defer(w)
				if err != nil {
					t.Errorf("Defer: %v", err)
					return
				}
				panic(ErrAbortHandler)
			}
		})
		srv, addr := startServerOf(t, mw("outer", mw("inner", base)), Options{})

		c, br := dial(t, addr)
		_, _ = io.WriteString(c, "GET /fast HTTP/1.1\r\nHost: x\r\n\r\n")
		resp := readResp(t, br, "GET")
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || string(got) != "fast" {
			t.Fatalf("/fast = %d %q, want 200 fast", resp.StatusCode, got)
		}
		mu.Lock()
		gotFast := strings.Join(events, ",")
		events = nil
		mu.Unlock()
		if gotFast != "inner:true,outer:true" {
			t.Fatalf("/fast hooks = %q, want inner:true,outer:true", gotFast)
		}

		// Panic after Defer must invoke registered OnDefer hooks with completed=false.
		_, _ = io.WriteString(c, "GET /panic HTTP/1.1\r\nHost: x\r\n\r\n")
		var buf [1]byte
		_, _ = c.Read(buf[:])
		waitConns(t, srv, 0)
		mu.Lock()
		gotPanic := strings.Join(events, ",")
		mu.Unlock()
		if gotPanic != "inner:false,outer:false" {
			t.Fatalf("/panic hooks = %q, want inner:false,outer:false", gotPanic)
		}
	})

	t.Run("OnDefer-hook-panic-isolation-normal-and-abort", func(t *testing.T) {
		var mu sync.Mutex
		var events []string
		record := func(s string) {
			mu.Lock()
			events = append(events, s)
			mu.Unlock()
		}

		outerMW := func(next Handler) Handler {
			return HandlerFunc(func(w ResponseWriter, r *Request) {
				defer func() {
					if IsDeferred(w) && OnDefer(w, func(done bool) {
						record(fmt.Sprintf("outer:%v", done))
					}) {
						return
					}
					record("outer:sync")
				}()
				next.ServeHTTP(w, r)
			})
		}
		panickingInnerMW := func(next Handler) Handler {
			return HandlerFunc(func(w ResponseWriter, r *Request) {
				defer func() {
					if IsDeferred(w) && OnDefer(w, func(done bool) {
						record(fmt.Sprintf("inner:%v", done))
						panic("hook-boom")
					}) {
						return
					}
					record("inner:sync")
				}()
				next.ServeHTTP(w, r)
			})
		}

		base := HandlerFunc(func(w ResponseWriter, r *Request) {
			switch string(r.URI.Path) {
			case "/complete-hook-panic":
				d, err := Defer(w)
				if err != nil {
					t.Errorf("Defer: %v", err)
					return
				}
				go func() {
					w.Header().Set("Content-Length", "2")
					_, _ = w.WriteString("ok")
					d.Complete()
				}()
			case "/abort-hook-panic":
				d, err := Defer(w)
				if err != nil {
					t.Errorf("Defer: %v", err)
					return
				}
				_ = d
				panic(ErrAbortHandler)
			case "/ok":
				w.Header().Set("Content-Length", "2")
				_, _ = w.WriteString("ok")
			}
		})
		srv, addr := startServerOf(t, outerMW(panickingInnerMW(base)), Options{})

		// 1. Inner OnDefer hook panics during normal Deferred.Complete(): outer
		//    hook must still run (with completed=false) and connection closes
		//    cleanly without crashing or leaking workerActive.
		c1, _ := dial(t, addr)
		_, _ = io.WriteString(c1, "GET /complete-hook-panic HTTP/1.1\r\nHost: x\r\n\r\n")
		var b [1]byte
		_, _ = c1.Read(b[:])
		_ = c1.Close()

		mu.Lock()
		gotComplete := strings.Join(events, ",")
		events = nil
		mu.Unlock()
		if gotComplete != "inner:true,outer:false" {
			t.Fatalf("complete-hook-panic events = %q, want inner:true,outer:false", gotComplete)
		}

		// 2. ServeHTTP panics after Defer AND inner OnDefer hook panics during
		//    abortRun (completed=false): must NOT crash the process; outer hook
		//    must still run with completed=false.
		c2, _ := dial(t, addr)
		_, _ = io.WriteString(c2, "GET /abort-hook-panic HTTP/1.1\r\nHost: x\r\n\r\n")
		_, _ = c2.Read(b[:])
		_ = c2.Close()

		mu.Lock()
		gotAbort := strings.Join(events, ",")
		mu.Unlock()
		if gotAbort != "inner:false,outer:false" {
			t.Fatalf("abort-hook-panic events = %q, want inner:false,outer:false", gotAbort)
		}

		// Server must remain healthy and shut down cleanly without hanging.
		c3, br3 := dial(t, addr)
		_, _ = io.WriteString(c3, "GET /ok HTTP/1.1\r\nHost: x\r\n\r\n")
		resp := readResp(t, br3, "GET")
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		_ = c3.Close()
		if resp.StatusCode != 200 || string(got) != "ok" {
			t.Fatalf("healthy req after hook panics = %d %q", resp.StatusCode, got)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Fatalf("Shutdown hung after OnDefer hook panics: %v", err)
		}
	})

	t.Run("panic-after-defer-races-async-hijack-and-switch-protocols", func(t *testing.T) {
		var wg sync.WaitGroup
		h := HandlerFunc(func(w ResponseWriter, r *Request) {
			d, err := Defer(w)
			if err != nil {
				t.Errorf("Defer: %v", err)
				return
			}
			useSwitch := string(r.URI.Path) == "/switch"
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer d.Complete()
				var (
					conn uio.Conn
					herr error
				)
				if useSwitch {
					conn, herr = w.SwitchProtocols("demo")
				} else {
					conn, herr = w.Hijack()
				}
				if herr == nil {
					// If handoff won hc.retained CAS before abortRun, write and
					// close cleanly; abortRun must not race-close conn.
					if useSwitch {
						_, _ = conn.Write([]byte("upgraded"))
					} else {
						_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 3\r\n\r\nhij"))
					}
					_ = conn.Close()
				}
			}()
			panic(ErrAbortHandler)
		})
		srv, addr := startServerOf(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			defer func() {
				if IsDeferred(w) && OnDefer(w, func(bool) {
					if _, derr := Defer(w); !errors.Is(derr, ErrUnsupported) {
						t.Errorf("reentrant Defer in abort OnDefer hook = %v, want ErrUnsupported", derr)
					}
				}) {
					return
				}
			}()
			h.ServeHTTP(w, r)
		}), Options{})

		for i := range 24 {
			c, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatalf("dial %d: %v", i, err)
			}
			if i%2 == 0 {
				_, _ = io.WriteString(c, "GET /hijack HTTP/1.1\r\nHost: x\r\n\r\n")
			} else {
				_, _ = io.WriteString(c, "GET /switch HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: demo\r\n\r\n")
			}
			_ = c.SetReadDeadline(time.Now().Add(time.Second))
			_, _ = io.ReadAll(c)
			_ = c.Close()
		}
		wg.Wait()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Fatalf("Shutdown hung after panic-vs-Hijack race: %v", err)
		}
	})

	t.Run("switch-protocols-write-failure-after-defer-panic-does-not-hang-shutdown", func(t *testing.T) {
		switchDone := make(chan error, 1)
		switchAttempted := make(chan struct{})
		h := HandlerFunc(func(w ResponseWriter, _ *Request) {
			d, err := Defer(w)
			if err != nil {
				t.Errorf("Defer: %v", err)
				return
			}
			go func() {
				defer d.Complete()
				_, herr := w.SwitchProtocols("demo")
				switchDone <- herr
				close(switchAttempted)
			}()
			// Wait until SwitchProtocols has failed AFTER claimHandoff(), then
			// panic so abortRun sees hc.retained == true.
			<-switchAttempted
			panic(ErrAbortHandler)
		})
		// MaxOutboundBuffered=1 forces the 101 Switching Protocols write to fail
		// with ErrOutboundOverflow right after claimHandoff() succeeds.
		srv, addr := startServerOf(t, h, Options{MaxOutboundBuffered: 1})

		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer c.Close()
		_, _ = io.WriteString(c, "GET /switch-fail HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: demo\r\n\r\n")
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		// Server must close the connection on its own (EOF, not read timeout),
		// even before the client closes c.
		if _, rerr := io.ReadAll(c); rerr != nil {
			t.Fatalf("expected server close after SwitchProtocols write failure, got %v", rerr)
		}

		herr := <-switchDone
		if herr == nil {
			t.Fatal("SwitchProtocols unexpectedly succeeded with MaxOutboundBuffered=1")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Fatalf("Shutdown hung after SwitchProtocols write failure + post-Defer panic: %v", err)
		}
	})

	t.Run("OnDefer-reentrant-Defer-refused-and-pool-uncorrupted", func(t *testing.T) {
		var (
			mu                  sync.Mutex
			reentrantDeferErrs  []error
			reentrantOnDeferRes []bool
			isDeferredInHook    []bool
		)
		mw := func(next Handler) Handler {
			return HandlerFunc(func(w ResponseWriter, r *Request) {
				defer func() {
					if IsDeferred(w) && OnDefer(w, func(bool) {
						_, derr := Defer(w)
						odRes := OnDefer(w, func(bool) {
							t.Errorf("nested OnDefer hook must not run")
						})
						isDef := IsDeferred(w)
						mu.Lock()
						reentrantDeferErrs = append(reentrantDeferErrs, derr)
						reentrantOnDeferRes = append(reentrantOnDeferRes, odRes)
						isDeferredInHook = append(isDeferredInHook, isDef)
						mu.Unlock()
					}) {
						return
					}
				}()
				next.ServeHTTP(w, r)
			})
		}

		base := HandlerFunc(func(w ResponseWriter, r *Request) {
			switch string(r.URI.Path) {
			case "/defer-ok":
				d, err := Defer(w)
				if err != nil {
					t.Errorf("Defer: %v", err)
					return
				}
				go func() {
					w.Header().Set("Content-Length", "2")
					_, _ = w.WriteString("ok")
					d.Complete()
				}()
			case "/defer-panic":
				_, err := Defer(w)
				if err != nil {
					t.Errorf("Defer: %v", err)
					return
				}
				panic(ErrAbortHandler)
			default:
				w.Header().Set("Content-Length", "4")
				_, _ = w.WriteString("sync")
			}
		})
		srv, addr := startServerOf(t, mw(base), Options{})

		// 1. Trigger reentrant Defer(w) inside normal OnDefer hook, then reuse
		//    the same keep-alive connection (cached asyncState) for plain sync
		//    requests — none may stall in deferWaiting.
		c1, br1 := dial(t, addr)
		_, _ = io.WriteString(c1, "GET /defer-ok HTTP/1.1\r\nHost: x\r\n\r\n")
		resp := readResp(t, br1, "GET")
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || string(got) != "ok" {
			t.Fatalf("/defer-ok = %d %q, want 200 ok", resp.StatusCode, got)
		}

		for i := range 3 {
			_, _ = io.WriteString(c1, "GET /sync HTTP/1.1\r\nHost: x\r\n\r\n")
			r2 := readResp(t, br1, "GET")
			g2, _ := io.ReadAll(r2.Body)
			r2.Body.Close()
			if r2.StatusCode != 200 || string(g2) != "sync" {
				t.Fatalf("keep-alive /sync #%d = %d %q, want 200 sync", i, r2.StatusCode, g2)
			}
		}
		_ = c1.Close()

		// 2. Trigger reentrant Defer(w) inside abortRun's OnDefer(false) hook,
		//    then issue plain sync requests on a fresh connection.
		c2, _ := dial(t, addr)
		_, _ = io.WriteString(c2, "GET /defer-panic HTTP/1.1\r\nHost: x\r\n\r\n")
		_ = c2.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, _ = io.ReadAll(c2)
		_ = c2.Close()

		c3, br3 := dial(t, addr)
		_, _ = io.WriteString(c3, "GET /sync HTTP/1.1\r\nHost: x\r\n\r\n")
		r3 := readResp(t, br3, "GET")
		g3, _ := io.ReadAll(r3.Body)
		r3.Body.Close()
		_ = c3.Close()
		if r3.StatusCode != 200 || string(g3) != "sync" {
			t.Fatalf("fresh /sync = %d %q, want 200 sync", r3.StatusCode, g3)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(reentrantDeferErrs) != 2 {
			t.Fatalf("hook count = %d, want 2", len(reentrantDeferErrs))
		}
		for i := range 2 {
			if !errors.Is(reentrantDeferErrs[i], ErrUnsupported) {
				t.Fatalf("hook[%d] Defer(w) err = %v, want ErrUnsupported", i, reentrantDeferErrs[i])
			}
			if reentrantOnDeferRes[i] {
				t.Fatalf("hook[%d] OnDefer(w) = true, want false", i)
			}
			if isDeferredInHook[i] {
				t.Fatalf("hook[%d] IsDeferred(w) = true, want false", i)
			}
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Fatalf("Shutdown hung after reentrant Defer attempts: %v", err)
		}
	})

	t.Run("Defer-refused-after-failed-switch-protocols", func(t *testing.T) {
		deferErrCh := make(chan error, 1)
		h := HandlerFunc(func(w ResponseWriter, _ *Request) {
			if _, err := w.SwitchProtocols("demo"); err == nil {
				t.Errorf("SwitchProtocols unexpectedly succeeded with MaxOutboundBuffered=1")
				return
			}
			_, derr := Defer(w)
			deferErrCh <- derr
		})
		srv, addr := startServerOf(t, h, Options{MaxOutboundBuffered: 1})

		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer c.Close()
		_, _ = io.WriteString(c, "GET /sw-then-defer HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: demo\r\n\r\n")
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, rerr := io.ReadAll(c); rerr != nil {
			t.Fatalf("expected server close after failed SwitchProtocols, got %v", rerr)
		}

		if derr := <-deferErrCh; !errors.Is(derr, ErrUnsupported) {
			t.Fatalf("Defer after failed SwitchProtocols = %v, want ErrUnsupported", derr)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Fatalf("Shutdown hung after failed SwitchProtocols + Defer: %v", err)
		}
	})

	t.Run("After-helper-sync-async-fastpath-and-panic", func(t *testing.T) {
		// Nil fn and nil writer must be safe no-ops / immediate sync fallback.
		After(nil, nil)
		nilWriterRan := false
		After(nil, func(completed bool) { nilWriterRan = completed })
		if !nilWriterRan {
			t.Fatal("After(nil, fn) did not run fn(true) synchronously")
		}

		var mu sync.Mutex
		var events []string
		record := func(s string) {
			mu.Lock()
			events = append(events, s)
			mu.Unlock()
		}

		// Outer middleware simulates defer uhttp.After (e.g. tracing span cleanup).
		tracingMW := func(next Handler) Handler {
			return HandlerFunc(func(w ResponseWriter, r *Request) {
				defer After(w, func(completed bool) {
					if completed {
						record(fmt.Sprintf("trace:ok:%d", w.Status()))
					} else {
						record("trace:abort")
					}
				})
				next.ServeHTTP(w, r)
			})
		}
		// Inner middleware simulates post-ServeHTTP uhttp.After (e.g. access log).
		accessLogMW := func(next Handler) Handler {
			return HandlerFunc(func(w ResponseWriter, r *Request) {
				next.ServeHTTP(w, r)
				After(w, func(completed bool) {
					if completed {
						record(fmt.Sprintf("log:ok:%d", w.Status()))
					} else {
						record("log:abort")
					}
				})
			})
		}

		releaseAsync := make(chan struct{})
		base := HandlerFunc(func(w ResponseWriter, r *Request) {
			switch string(r.URI.Path) {
			case "/sync":
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.WriteString("sync")
			case "/async":
				d, err := Defer(w)
				if err != nil {
					t.Errorf("Defer: %v", err)
					return
				}
				go func() {
					<-releaseAsync
					w.WriteHeader(http.StatusCreated)
					_, _ = w.WriteString("async")
					d.Complete()
				}()
			case "/fast":
				d, err := Defer(w)
				if err != nil {
					t.Errorf("Defer: %v", err)
					return
				}
				w.WriteHeader(StatusNoContent)
				d.Complete()
			case "/defer-panic":
				_, err := Defer(w)
				if err != nil {
					t.Errorf("Defer: %v", err)
					return
				}
				panic(ErrAbortHandler)
			}
		})

		srv, addr := startServerOf(t, tracingMW(accessLogMW(base)), Options{})
		c, br := dial(t, addr)

		// 1. Plain sync request: inner accessLog runs first, then outer defer trace.
		_, _ = io.WriteString(c, "GET /sync HTTP/1.1\r\nHost: x\r\n\r\n")
		resp := readResp(t, br, "GET")
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		mu.Lock()
		gotSync := strings.Join(events, ",")
		events = nil
		mu.Unlock()
		if gotSync != "log:ok:202,trace:ok:202" {
			t.Fatalf("/sync events = %q, want log:ok:202,trace:ok:202", gotSync)
		}

		// 2. Async deferred request: neither hook runs before Complete().
		_, _ = io.WriteString(c, "GET /async HTTP/1.1\r\nHost: x\r\n\r\n")
		time.Sleep(15 * time.Millisecond)
		mu.Lock()
		earlyLen := len(events)
		mu.Unlock()
		if earlyLen != 0 {
			t.Fatalf("/async hooks fired before Complete: %v", events)
		}
		close(releaseAsync)
		resp = readResp(t, br, "GET")
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		mu.Lock()
		gotAsync := strings.Join(events, ",")
		events = nil
		mu.Unlock()
		if gotAsync != "log:ok:201,trace:ok:201" {
			t.Fatalf("/async events = %q, want log:ok:201,trace:ok:201", gotAsync)
		}

		// 3. Sync fast-path Complete() before ServeHTTP returns.
		_, _ = io.WriteString(c, "GET /fast HTTP/1.1\r\nHost: x\r\n\r\n")
		resp = readResp(t, br, "GET")
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		mu.Lock()
		gotFast := strings.Join(events, ",")
		events = nil
		mu.Unlock()
		if gotFast != "log:ok:204,trace:ok:204" {
			t.Fatalf("/fast events = %q, want log:ok:204,trace:ok:204", gotFast)
		}
		_ = c.Close()

		// 4. Panic after Defer: post-ServeHTTP accessLog skips, defer tracing
		//    still runs with completed=false.
		c2, _ := dial(t, addr)
		_, _ = io.WriteString(c2, "GET /defer-panic HTTP/1.1\r\nHost: x\r\n\r\n")
		_ = c2.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, _ = io.ReadAll(c2)
		_ = c2.Close()
		mu.Lock()
		gotPanic := strings.Join(events, ",")
		mu.Unlock()
		if gotPanic != "trace:abort" {
			t.Fatalf("/defer-panic events = %q, want trace:abort", gotPanic)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Fatalf("Shutdown hung: %v", err)
		}
	})
}

type observeTaskExecutor struct {
	afterTask func()
}

func (e *observeTaskExecutor) Submit(task uio.IOTask) bool {
	go func() {
		defer e.afterTask()
		task.RunTask()
	}()
	return true
}

func (e *observeTaskExecutor) SubmitBatch(tasks []uio.IOTask) int {
	for _, task := range tasks {
		e.Submit(task)
	}
	return len(tasks)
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
