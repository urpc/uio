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
	"fmt"
	"io"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urpc/uio"
)

func TestDeferredAfterFuncBasicChainedAndZeroDelay(t *testing.T) {
	var stale Deferred
	var hookOrder atomic.Int32
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		switch string(r.URI.Path) {
		case "/delay":
			ms, _ := strconv.Atoi(r.QueryValue("ms"))
			d, err := Defer(w)
			if err != nil {
				w.WriteHeader(StatusInternalError)
				return
			}
			// Nil callback must be rejected without consuming the timer slot.
			if d.AfterFunc(time.Millisecond, nil) {
				t.Errorf("expected nil fn to return false")
			}
			var hookRegistered atomic.Bool
			defer func() {
				OnDefer(w, func(done bool) {
					if done {
						hookOrder.Add(1)
					}
				})
				hookRegistered.Store(true)
			}()
			t0 := time.Now()
			if !d.AfterFunc(time.Duration(ms)*time.Millisecond, func() {
				// Must never execute before ServeHTTP's defer block finished!
				if !hookRegistered.Load() {
					t.Errorf("AfterFunc ran before ServeHTTP returned")
				}
				// Second AfterFunc inside callback (chained delay) when ms == -1.
				if ms == -1 {
					if !d.AfterFunc(5*time.Millisecond, func() {
						w.Header().Set("Content-Type", "text/plain")
						_, _ = w.WriteString("chained")
						d.Complete()
					}) {
						t.Errorf("chained AfterFunc returned false")
						d.Complete()
					}
					return
				}
				if ms > 0 && time.Since(t0) < time.Duration(ms)*time.Millisecond {
					t.Errorf("fired early: got %v, want >= %dms", time.Since(t0), ms)
				}
				stale = d
				w.Header().Set("Content-Type", "text/plain")
				_, _ = w.WriteString(strconv.Itoa(ms))
				d.Complete()
			}) {
				t.Errorf("AfterFunc returned false")
				d.Complete()
				return
			}
			// Duplicate AfterFunc while one is pending must be rejected.
			if d.AfterFunc(time.Millisecond, func() {}) {
				t.Errorf("duplicate AfterFunc while pending must return false")
			}
		case "/stale":
			if stale.AfterFunc(time.Millisecond, func() {}) {
				t.Errorf("stale Deferred.AfterFunc must return false")
			}
			if (Deferred{}).AfterFunc(time.Millisecond, func() {}) {
				t.Errorf("zero Deferred.AfterFunc must return false")
			}
			_, _ = w.WriteString("ok")
		}
	})

	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)

	for _, tc := range []struct {
		query string
		want  string
	}{
		{"ms=0", "0"},
		{"ms=8", "8"},
		{"ms=-1", "chained"},
		{"ms=12", "12"},
	} {
		_, _ = fmt.Fprintf(c, "GET /delay?%s HTTP/1.1\r\nHost: x\r\n\r\n", tc.query)
		resp := readResp(t, br, "GET")
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || string(got) != tc.want {
			t.Fatalf("%s: got %d %q, want 200 %q", tc.query, resp.StatusCode, got, tc.want)
		}
	}

	_, _ = io.WriteString(c, "GET /stale HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(got) != "ok" {
		t.Fatalf("/stale: got %d %q, want 200 ok", resp.StatusCode, got)
	}
	if hookOrder.Load() != 4 {
		t.Fatalf("OnDefer hooks ran %d times, want 4", hookOrder.Load())
	}
}

func TestDeferredAfterFuncEarlyCancelPanicAndCustomExecutor(t *testing.T) {
	t.Run("early-complete-cancels-timer", func(t *testing.T) {
		var timerFired atomic.Int32
		addr := startServer(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			d, err := Defer(w)
			if err != nil {
				w.WriteHeader(StatusInternalError)
				return
			}
			d.AfterFunc(40*time.Millisecond, func() {
				timerFired.Add(1)
				d.Complete()
			})
			go func() {
				time.Sleep(3 * time.Millisecond)
				_, _ = w.WriteString("early")
				d.Complete()
			}()
		}), Options{})

		c, br := dial(t, addr)
		for range 5 {
			_, _ = io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
			resp := readResp(t, br, "GET")
			got, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if string(got) != "early" {
				t.Fatalf("got %q, want early", got)
			}
		}
		time.Sleep(60 * time.Millisecond)
		if n := timerFired.Load(); n != 0 {
			t.Fatalf("canceled timer fired %d times, want 0", n)
		}
	})

	t.Run("panic-after-arm-cancels-timer", func(t *testing.T) {
		var timerFired atomic.Int32
		var abortHooks atomic.Int32
		addr := startServer(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			d, err := Defer(w)
			if err != nil {
				return
			}
			OnDefer(w, func(done bool) {
				if !done {
					abortHooks.Add(1)
				}
			})
			d.AfterFunc(15*time.Millisecond, func() {
				timerFired.Add(1)
				d.Complete()
			})
			panic(ErrAbortHandler)
		}), Options{})

		c, _ := dial(t, addr)
		_, _ = io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		buf := make([]byte, 64)
		_, _ = c.Read(buf) // connection closes on panic
		_ = c.Close()
		time.Sleep(35 * time.Millisecond)
		if timerFired.Load() != 0 {
			t.Fatalf("timer fired after handler panic")
		}
		if abortHooks.Load() != 1 {
			t.Fatalf("abortHooks = %d, want 1", abortHooks.Load())
		}
	})

	t.Run("panic-inside-timer-callback-closes-conn", func(t *testing.T) {
		var abortHooks atomic.Int32
		addr := startServer(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			d, err := Defer(w)
			if err != nil {
				return
			}
			OnDefer(w, func(done bool) {
				if !done {
					abortHooks.Add(1)
				}
			})
			d.AfterFunc(3*time.Millisecond, func() {
				panic(ErrAbortHandler)
			})
		}), Options{Executor: testExec})

		c, _ := dial(t, addr)
		_, _ = io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		_ = c.SetReadDeadline(time.Now().Add(time.Second))
		_, err := io.ReadAll(c)
		if err != nil {
			t.Fatalf("expected EOF on aborted timer callback, got %v", err)
		}
		if abortHooks.Load() != 1 {
			t.Fatalf("abortHooks = %d, want 1", abortHooks.Load())
		}
	})

	t.Run("concurrent-complete-race-stress", func(t *testing.T) {
		addr := startServer(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			d, err := Defer(w)
			if err != nil {
				return
			}
			var winner atomic.Bool
			d.AfterFunc(time.Millisecond, func() {
				if winner.CompareAndSwap(false, true) {
					_, _ = w.WriteString("timer")
					d.Complete()
				}
			})
			go func() {
				time.Sleep(900 * time.Microsecond)
				if winner.CompareAndSwap(false, true) {
					_, _ = w.WriteString("cancel")
					d.Complete()
				}
			}()
		}), Options{})

		var wg sync.WaitGroup
		for range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				c, br := dial(t, addr)
				defer c.Close()
				for range 30 {
					_, _ = io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
					resp := readResp(t, br, "GET")
					got, _ := io.ReadAll(resp.Body)
					resp.Body.Close()
					if s := string(got); s != "timer" && s != "cancel" {
						t.Errorf("unexpected body %q", s)
						return
					}
				}
			}()
		}
		wg.Wait()
	})
}

type selectiveRejectExecutor struct {
	base        uio.Executor
	rejectAfter atomic.Bool
}

func (e *selectiveRejectExecutor) Submit(task uio.IOTask) bool {
	if e.rejectAfter.Load() {
		return false
	}
	return e.base.Submit(task)
}

func (e *selectiveRejectExecutor) SubmitBatch(tasks []uio.IOTask) int {
	if e.rejectAfter.Load() {
		return 0
	}
	return e.base.SubmitBatch(tasks)
}

func TestDeferredAfterFuncClaimingEarlyExpiryAndAbortRaces(t *testing.T) {
	t.Run("claiming-early-expiry-after-serve-returns", func(t *testing.T) {
		var armed atomic.Bool
		serveRelease := make(chan struct{})
		claimRelease := make(chan struct{})
		hookFn := func() {
			if armed.CompareAndSwap(false, true) {
				close(serveRelease)
				<-claimRelease
			}
		}
		testHookAfterWheelArm.Store(&hookFn)
		defer testHookAfterWheelArm.Store(nil)

		errCh := make(chan string, 1)
		addr := startServer(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			d, err := Defer(w)
			if err != nil {
				w.WriteHeader(StatusInternalError)
				return
			}
			go func() {
				ok := d.AfterFunc(time.Millisecond, func() {
					_, _ = w.WriteString("expired-during-claim")
					d.Complete()
				})
				if !ok {
					errCh <- "expected AfterFunc to return true after early wheel expiry"
				} else {
					errCh <- ""
				}
			}()
			// Keep ServeHTTP on stack until sh.arm has been called so timerInServeBit
			// is set when G1 enters sh.arm, then return while G1 is still parked.
			<-serveRelease
			time.Sleep(4 * time.Millisecond) // allow wheel tick to pop entry during timerClaiming
		}), Options{})

		go func() {
			<-serveRelease
			time.Sleep(8 * time.Millisecond)
			close(claimRelease)
		}()

		c, br := dial(t, addr)
		_, _ = io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		resp := readResp(t, br, "GET")
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(got) != "expired-during-claim" {
			t.Fatalf("got %q, want expired-during-claim", got)
		}
		if msg := <-errCh; msg != "" {
			t.Fatal(msg)
		}
	})

	t.Run("claiming-early-expiry-concurrent-complete-and-reuse", func(t *testing.T) {
		var hooked atomic.Bool
		armedCh := make(chan struct{})
		releaseG1 := make(chan struct{})
		hookFn := func() {
			if hooked.CompareAndSwap(false, true) {
				close(armedCh)
				<-releaseG1
			}
		}
		testHookAfterWheelArm.Store(&hookFn)
		defer testHookAfterWheelArm.Store(nil)

		var timerFired atomic.Int32
		g1Result := make(chan bool, 1)

		addr := startServer(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			d, err := Defer(w)
			if err != nil {
				w.WriteHeader(StatusInternalError)
				return
			}
			if string(r.URI.Path) == "/race" {
				go func() {
					ok := d.AfterFunc(time.Millisecond, func() {
						timerFired.Add(1)
						d.Complete()
					})
					g1Result <- ok
				}()
				<-armedCh
				time.Sleep(4 * time.Millisecond) // let wheel expire entry while G1 is paused
				go func() {
					time.Sleep(2 * time.Millisecond)
					_, _ = w.WriteString("early-complete")
					d.Complete()
				}()
				return
			}
			d.AfterFunc(2*time.Millisecond, func() {
				_, _ = w.WriteString("reused")
				d.Complete()
			})
		}), Options{})

		c1, br1 := dial(t, addr)
		_, _ = io.WriteString(c1, "GET /race HTTP/1.1\r\nHost: x\r\n\r\n")
		resp1 := readResp(t, br1, "GET")
		got1, _ := io.ReadAll(resp1.Body)
		resp1.Body.Close()
		if string(got1) != "early-complete" {
			t.Fatalf("got %q, want early-complete", got1)
		}

		// Exercise other requests/connections before unblocking G1.
		for range 4 {
			c2, br2 := dial(t, addr)
			_, _ = io.WriteString(c2, "GET /other HTTP/1.1\r\nHost: x\r\n\r\n")
			resp2 := readResp(t, br2, "GET")
			got2, _ := io.ReadAll(resp2.Body)
			resp2.Body.Close()
			_ = c2.Close()
			if string(got2) != "reused" {
				t.Fatalf("other request got %q, want reused", got2)
			}
		}

		close(releaseG1)
		if ok := <-g1Result; ok {
			t.Fatalf("AfterFunc returned true after Complete already finalized the request")
		}
		time.Sleep(10 * time.Millisecond)
		if n := timerFired.Load(); n != 0 {
			t.Fatalf("canceled timer fired %d times", n)
		}
	})

	t.Run("post-complete-callback-panic-does-not-corrupt-recycled-state", func(t *testing.T) {
		cbEntered := make(chan struct{})
		allowPanic := make(chan struct{})
		var once sync.Once

		addr := startServer(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			if string(r.URI.Path) == "/plain" {
				_, _ = w.WriteString("alive")
				return
			}
			d, err := Defer(w)
			if err != nil {
				return
			}
			var claimed atomic.Bool
			d.AfterFunc(time.Millisecond, func() {
				once.Do(func() { close(cbEntered) })
				<-allowPanic
				if claimed.CompareAndSwap(false, true) {
					d.Complete()
				}
				panic(ErrAbortHandler)
			})
			go func() {
				<-cbEntered
				if claimed.CompareAndSwap(false, true) {
					_, _ = w.WriteString("completed-first")
					d.Complete()
				}
			}()
		}), Options{})

		c, br := dial(t, addr)
		_, _ = io.WriteString(c, "GET /panic-after-complete HTTP/1.1\r\nHost: x\r\n\r\n")
		resp := readResp(t, br, "GET")
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(got) != "completed-first" {
			t.Fatalf("got %q, want completed-first", got)
		}
		// Reuse the same keep-alive connection and asyncState, then trigger the
		// late callback panic and verify the connection remains healthy.
		close(allowPanic)
		time.Sleep(10 * time.Millisecond)
		_, _ = io.WriteString(c, "GET /plain HTTP/1.1\r\nHost: x\r\n\r\n")
		resp2 := readResp(t, br, "GET")
		got2, _ := io.ReadAll(resp2.Body)
		resp2.Body.Close()
		if string(got2) != "alive" {
			t.Fatalf("keep-alive follow-up got %q, want alive", got2)
		}
	})

	t.Run("custom-executor-rejection-aborts-cleanly-and-returns-false-sync", func(t *testing.T) {
		exec := &selectiveRejectExecutor{base: uio.NewExecutor(2)}
		var abortHooks atomic.Int32
		syncRes := make(chan bool, 1)

		addr := startServer(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			d, err := Defer(w)
			if err != nil {
				return
			}
			OnDefer(w, func(done bool) {
				if !done {
					abortHooks.Add(1)
				}
			})
			if string(r.URI.Path) == "/sync" {
				go func() {
					time.Sleep(3 * time.Millisecond) // wait for ServeHTTP to exit
					exec.rejectAfter.Store(true)
					syncRes <- d.AfterFunc(0, func() { d.Complete() })
				}()
				return
			}
			d.AfterFunc(4*time.Millisecond, func() { d.Complete() })
			exec.rejectAfter.Store(true)
		}), Options{Executor: exec})

		// 1. Synchronous off-ServeHTTP delay<=0 rejection must return false and close conn.
		c1, _ := dial(t, addr)
		_, _ = io.WriteString(c1, "GET /sync HTTP/1.1\r\nHost: x\r\n\r\n")
		if ok := <-syncRes; ok {
			t.Fatalf("expected synchronous AfterFunc(0) to return false when custom Executor rejects")
		}
		_ = c1.SetReadDeadline(time.Now().Add(time.Second))
		_, _ = io.ReadAll(c1)
		_ = c1.Close()

		// 2. Asynchronous wheel-expiry rejection must abort and close conn without hanging.
		exec.rejectAfter.Store(false)
		c2, _ := dial(t, addr)
		_, _ = io.WriteString(c2, "GET /wheel HTTP/1.1\r\nHost: x\r\n\r\n")
		_ = c2.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := io.ReadAll(c2); err != nil {
			t.Fatalf("expected clean connection close on rejected timer task, got %v", err)
		}
		_ = c2.Close()
		if got := abortHooks.Load(); got != 2 {
			t.Fatalf("abortHooks = %d, want 2", got)
		}
	})
}
