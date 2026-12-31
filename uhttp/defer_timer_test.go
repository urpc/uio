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
	"math"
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

func TestDeferredAfterFuncLongOverflowPromoteAndCancel(t *testing.T) {
	var canceledFired atomic.Int32
	addr := startServer(t, HandlerFunc(func(w ResponseWriter, r *Request) {
		d, err := Defer(w)
		if err != nil {
			w.WriteHeader(StatusInternalError)
			return
		}
		switch string(r.URI.Path) {
		case "/cancel-long":
			// >2.15s delay lands in the shard's overflow min-heap; early Complete
			// must remove it cleanly without ever firing.
			if !d.AfterFunc(4*time.Second, func() {
				canceledFired.Add(1)
				d.Complete()
			}) {
				t.Errorf("AfterFunc(4s) returned false")
			}
			go func() {
				time.Sleep(3 * time.Millisecond)
				_, _ = w.WriteString("canceled-long")
				d.Complete()
			}()
		case "/fire-long":
			t0 := time.Now()
			const wait = 2250 * time.Millisecond // exceeds 4096 * 524.3µs (~2.147s) ring span
			if !d.AfterFunc(wait, func() {
				if elapsed := time.Since(t0); elapsed < wait {
					t.Errorf("overflow timer fired early: %v < %v", elapsed, wait)
				}
				_, _ = w.WriteString("promoted-ok")
				d.Complete()
			}) {
				t.Errorf("AfterFunc(2.25s) returned false")
				d.Complete()
			}
		}
	}), Options{})

	// Cancel multiple overflow-heap entries in different orderings.
	for range 6 {
		c, br := dial(t, addr)
		_, _ = io.WriteString(c, "GET /cancel-long HTTP/1.1\r\nHost: x\r\n\r\n")
		resp := readResp(t, br, "GET")
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		_ = c.Close()
		if string(got) != "canceled-long" {
			t.Fatalf("got %q, want canceled-long", got)
		}
	}

	if !testing.Short() {
		c, br := dial(t, addr)
		defer c.Close()
		_, _ = io.WriteString(c, "GET /fire-long HTTP/1.1\r\nHost: x\r\n\r\n")
		resp := readResp(t, br, "GET")
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(got) != "promoted-ok" {
			t.Fatalf("got %q, want promoted-ok", got)
		}
	}
	if n := canceledFired.Load(); n != 0 {
		t.Fatalf("canceled overflow timer fired %d times", n)
	}
}

func TestDeferTimerShardRingBitmapAndOverflowHeapInvariants(t *testing.T) {
	const tick = int64(1) << deferTimerTickShift
	var drv deferTimerDriver
	var sh deferTimerShard
	sh.driver = &drv
	drv.shards = []*deferTimerShard{&sh}
	// Prevent background loop launch during synthetic-clock unit steps.
	drv.running.Store(true)

	// 1. Empty / uninitialized shard operations are safe no-ops.
	var dummy asyncState
	if sh.cancel(&dummy) {
		t.Fatal("cancel on uninitialized shard must return false")
	}
	if due := sh.advanceInto(100*tick, nil); len(due) != 0 {
		t.Fatalf("advanceInto on uninitialized shard returned %d items", len(due))
	}

	// 2. Same-slot doubly-linked list: arm 4 items into the same tick, re-arm one,
	// cancel middle/head/tail, and test partial-tick expiry keeping >= 2 items.
	base := int64(1000) * tick
	var items [6]asyncState
	sh.arm(&items[0], base, base+2*tick+10)
	// Re-arming an already-armed entry detaches cleanly before relinking; dueNano <= cursor clamps to cursor+1.
	sh.arm(&items[0], base, base-5*tick)
	if !sh.cancel(&items[0]) || sh.cancel(&items[0]) {
		t.Fatal("expected first cancel=true and second cancel=false")
	}
	if sh.detachLocked(sh.ring, &items[0]) {
		t.Fatal("detachLocked on disarmed entry must return false")
	}
	if due := sh.advanceInto(base+tick, nil); len(due) != 0 || sh.hasEntries.Load() {
		t.Fatal("advanceInto on count==0 shard must clear hasEntries and return empty")
	}

	// Arm 5 entries in the exact same slot (base + 4*tick + offset).
	slotTick := base + 4*tick
	for i := range 5 {
		sh.arm(&items[i], base+tick, slotTick+int64(i)*100)
	}
	// Cancel middle (items[2]), head (items[4]), and tail (items[0]) from doubly-linked slot list.
	for _, idx := range []int{2, 4, 0} {
		if !sh.cancel(&items[idx]) {
			t.Fatalf("cancel(items[%d]) returned false", idx)
		}
	}
	// Re-add items[0], items[2], items[4] with staggered intra-tick offsets so
	// drainDueSlotLocked expires 1 item while keeping 4 items (exercising keepTail != nil).
	sh.arm(&items[0], base+tick, slotTick+50)
	sh.arm(&items[2], base+tick, slotTick+250)
	sh.arm(&items[4], base+tick, slotTick+450)
	due := sh.advanceInto(slotTick+120, nil) // expires items[0] (+50) and items[1] (+100), keeps items[2], items[3], items[4]
	if len(due) != 2 || sh.count != 3 {
		t.Fatalf("partial slot drain: len(due)=%d count=%d, want 2 and 3", len(due), sh.count)
	}

	// 3. Full-ring jump (span >= deferTimerBuckets) sweeps summary bitmap across multiple words.
	sh.arm(&items[5], slotTick, slotTick+200*tick)
	due = sh.advanceInto(slotTick+int64(deferTimerBuckets+10)*tick, nil)
	if len(due) != 4 || sh.count != 0 || sh.hasEntries.Load() {
		t.Fatalf("full-ring sweep: len(due)=%d count=%d hasEntries=%v", len(due), sh.count, sh.hasEntries.Load())
	}

	// 4. Overflow min-heap (> 4096 ticks): heapUp, heapDown (left & right children),
	// interior heapRemove (both down-sift and up-sift), promotion to ring, and direct expiry.
	now := sh.cursor * tick
	const far = int64(deferTimerBuckets+500) * tick
	delays := []int64{
		far + 90*tick, far + 30*tick, far + 70*tick, far + 10*tick,
		far + 50*tick, far + 20*tick, far + 80*tick, far + 40*tick,
		far + 60*tick, far + 5*tick, far + 95*tick, far + 15*tick,
	}
	heapItems := make([]asyncState, len(delays))
	for i, d := range delays {
		sh.arm(&heapItems[i], now, now+d)
	}
	if len(sh.overflow) != len(delays) {
		t.Fatalf("overflow len=%d, want %d", len(sh.overflow), len(delays))
	}
	// Corrupted heapIdx guard on detachLocked(deferBucketOverflow).
	var bogus asyncState
	bogus.timerEntry.bucket = deferBucketOverflow
	bogus.timerEntry.heapIdx = 999
	if sh.detachLocked(sh.ring, &bogus) || bogus.timerEntry.bucket != deferBucketNone {
		t.Fatal("expected bogus overflow detachLocked to return false and clear bucket")
	}

	// Remove interior nodes so last element sifts both down (removing near-root) and up.
	// Swap last element to have very small dueNano to force heapUpLocked on interior removal.
	if !sh.cancel(&heapItems[3]) { // near top -> last element sifts down
		t.Fatal("failed to cancel interior heap node 3")
	}
	// Force an interior removal where replacement is smaller than its new parent (sifts up):
	// push a large leaf then a smaller leaf, or cancel a deep large node while last is smaller.
	var extraLarge asyncState
	sh.arm(&extraLarge, now, now+far+500*tick)
	var n1, n2, n3 asyncState
	sh.arm(&n1, now, now+far+600*tick)
	sh.arm(&n2, now, now+far+700*tick)
	sh.arm(&n3, now, now+far+510*tick) // last leaf under another subtree, smaller than n2!
	if !sh.cancel(&n2) {                // replaces n2 (700) with last leaf (510 < parent) -> triggers heapUpLocked!
		t.Fatal("failed to cancel n2")
	}

	// Advance far enough to expire some overflow items directly (dueNano <= nowNano)
	// while promoting the remaining ones into the ring (dueNano > nowNano && within 4096 ticks).
	midAdvance := now + far + 55*tick
	due = sh.advanceInto(midAdvance, nil)
	if len(due) == 0 || sh.count == 0 {
		t.Fatalf("expected partial direct overflow expiry + ring promotion, got due=%d count=%d", len(due), sh.count)
	}
	// Drain everything remaining (12 initial - 1 canceled + extraLarge + n1,n2,n3 - 1 canceled = 14).
	rest := sh.advanceInto(now+far+1000*tick, nil)
	if len(due)+len(rest) != len(delays)+2 || sh.count != 0 {
		t.Fatalf("total drained=%d, want %d (count=%d)", len(due)+len(rest), len(delays)+2, sh.count)
	}
}

type fifoTestExecutor struct {
	ch chan uio.IOTask
}

func newFIFOTestExecutor(t *testing.T) *fifoTestExecutor {
	e := &fifoTestExecutor{ch: make(chan uio.IOTask, 64)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for task := range e.ch {
			task.RunTask()
		}
	}()
	t.Cleanup(func() {
		close(e.ch)
		<-done
	})
	return e
}

func (e *fifoTestExecutor) Submit(task uio.IOTask) bool {
	e.ch <- task
	return true
}

func (e *fifoTestExecutor) SubmitBatch(tasks []uio.IOTask) int {
	for _, task := range tasks {
		e.ch <- task
	}
	return len(tasks)
}

func TestDeferredAfterFuncMultiServerMaxDurationAndLateNonAbortPanic(t *testing.T) {
	// 1. Two independent servers expiring timers simultaneously exercises dispatchDue
	// multi-pool batch flushing (curPool != p), plus math.MaxInt64 duration saturation.
	makeHandler := func(tag string) HandlerFunc {
		return func(w ResponseWriter, r *Request) {
			d, err := Defer(w)
			if err != nil {
				w.WriteHeader(StatusInternalError)
				return
			}
			if string(r.URI.Path) == "/max" {
				// dueNano overflow saturation (nowNano + MaxInt64 wraps negative without guard).
				if !d.AfterFunc(time.Duration(math.MaxInt64), func() {
					t.Errorf("MaxInt64 timer must never fire early")
					d.Complete()
				}) {
					t.Errorf("AfterFunc(MaxInt64) returned false")
				}
				_, _ = w.WriteString("max-ok")
				d.Complete()
				return
			}
			d.AfterFunc(2*time.Millisecond, func() {
				_, _ = w.WriteString(tag)
				d.Complete()
			})
		}
	}
	addr1 := startServer(t, makeHandler("s1"), Options{})
	addr2 := startServer(t, makeHandler("s2"), Options{})

	startGate := make(chan struct{})
	var readyWG sync.WaitGroup
	var wg sync.WaitGroup
	for i := range 16 {
		readyWG.Add(2)
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			c, br := dial(t, addr1)
			defer c.Close()
			path := "/"
			want := "s1"
			if idx == 0 {
				path = "/max"
				want = "max-ok"
			}
			readyWG.Done()
			<-startGate
			_, _ = fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: x\r\n\r\n", path)
			rsp := readResp(t, br, "GET")
			b, _ := io.ReadAll(rsp.Body)
			rsp.Body.Close()
			if string(b) != want {
				t.Errorf("s1 got %q, want %q", b, want)
			}
		}(i)
		go func() {
			defer wg.Done()
			c, br := dial(t, addr2)
			defer c.Close()
			readyWG.Done()
			<-startGate
			_, _ = io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
			rsp := readResp(t, br, "GET")
			b, _ := io.ReadAll(rsp.Body)
			rsp.Body.Close()
			if string(b) != "s2" {
				t.Errorf("s2 got %q, want s2", b)
			}
		}()
	}
	readyWG.Wait()
	close(startGate)
	wg.Wait()

	// 1b. Timer expires into executor queue (timerQueued) while a strict 1-worker
	// FIFO executor is busy, and Complete() cancels it before the worker dequeues it.
	singleExec := newFIFOTestExecutor(t)
	blockerEntered := make(chan struct{})
	releaseBlocker := make(chan struct{})
	var queuedTimerRan atomic.Int32
	addrSingle := startServer(t, HandlerFunc(func(w ResponseWriter, r *Request) {
		if string(r.URI.Path) == "/block" {
			close(blockerEntered)
			<-releaseBlocker
			_, _ = w.WriteString("unblocked")
			return
		}
		d, err := Defer(w)
		if err != nil {
			return
		}
		d.AfterFunc(2*time.Millisecond, func() {
			queuedTimerRan.Add(1)
			d.Complete()
		})
		go func() {
			// Wait until /block occupies the single FIFO worker and the 2ms
			// timer has expired into singleExec.ch, then cancel while queued!
			<-blockerEntered
			time.Sleep(6 * time.Millisecond)
			_, _ = w.WriteString("canceled-while-queued")
			d.Complete()
			close(releaseBlocker)
		}()
	}), Options{Executor: singleExec})

	cq1, brq1 := dial(t, addrSingle)
	cq2, brq2 := dial(t, addrSingle)
	_, _ = io.WriteString(cq1, "GET /queued HTTP/1.1\r\nHost: x\r\n\r\n")
	time.Sleep(500 * time.Microsecond) // let /queued ServeHTTP finish and arm its 2ms timer
	_, _ = io.WriteString(cq2, "GET /block HTTP/1.1\r\nHost: x\r\n\r\n")
	<-blockerEntered
	rq1 := readResp(t, brq1, "GET")
	bq1, _ := io.ReadAll(rq1.Body)
	rq1.Body.Close()
	rq2 := readResp(t, brq2, "GET")
	_, _ = io.ReadAll(rq2.Body)
	rq2.Body.Close()
	if string(bq1) != "canceled-while-queued" || queuedTimerRan.Load() != 0 {
		t.Fatalf("queued cancel got %q ran=%d", bq1, queuedTimerRan.Load())
	}

	// 2. Non-ErrAbortHandler panic inside AfterFunc callback AFTER Complete()
	// logs stack safely without touching recycled asyncState or crashing server.
	cbReady := make(chan struct{})
	unblockPanic := make(chan struct{})
	var once sync.Once
	addr3 := startServer(t, HandlerFunc(func(w ResponseWriter, r *Request) {
		if string(r.URI.Path) == "/health" {
			_, _ = w.WriteString("ok")
			return
		}
		d, err := Defer(w)
		if err != nil {
			return
		}
		d.AfterFunc(time.Millisecond, func() {
			_, _ = w.WriteString("done")
			d.Complete()
			once.Do(func() { close(cbReady) })
			<-unblockPanic
			panic("late-non-abort-boom")
		})
	}), Options{})

	c3, br3 := dial(t, addr3)
	_, _ = io.WriteString(c3, "GET /boom HTTP/1.1\r\nHost: x\r\n\r\n")
	rsp3 := readResp(t, br3, "GET")
	b3, _ := io.ReadAll(rsp3.Body)
	rsp3.Body.Close()
	if string(b3) != "done" {
		t.Fatalf("got %q, want done", b3)
	}
	<-cbReady
	close(unblockPanic)
	time.Sleep(10 * time.Millisecond)

	_, _ = io.WriteString(c3, "GET /health HTTP/1.1\r\nHost: x\r\n\r\n")
	rsp4 := readResp(t, br3, "GET")
	b4, _ := io.ReadAll(rsp4.Body)
	rsp4.Body.Close()
	if string(b4) != "ok" {
		t.Fatalf("health got %q, want ok", b4)
	}
}

func TestDeferredAfterFuncInServeExpiryAndCancelRaces(t *testing.T) {
	// 1. Timer expires while ServeHTTP is STILL running on the worker stack:
	//    (a) normal return runs callback synchronously in leaveServeForTimer;
	//    (b) Complete() inside ServeHTTP after expiry cancels timerReadyInServe cleanly,
	//        and subsequent AfterFunc after Complete returns false;
	//    (c) early expiry while AfterFunc is paused in timerClaiming on the ServeHTTP stack.
	t.Run("armed-expiry-during-serve-and-complete-before-return", func(t *testing.T) {
		var canceledFired atomic.Int32
		addr := startServer(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			d, err := Defer(w)
			if err != nil {
				w.WriteHeader(StatusInternalError)
				return
			}
			switch string(r.URI.Path) {
			case "/expire-in-serve":
				if !d.AfterFunc(time.Millisecond, func() {
					_, _ = w.WriteString("ran-on-leave-serve")
					d.Complete()
				}) {
					t.Errorf("AfterFunc returned false")
				}
				// Hold ServeHTTP past the 1ms timer so onWheelExpire transitions
				// timerArmed|timerInServeBit -> timerReadyInServe|timerInServeBit.
				time.Sleep(5 * time.Millisecond)
			case "/expire-then-complete-in-serve":
				if !d.AfterFunc(time.Millisecond, func() {
					canceledFired.Add(1)
					d.Complete()
				}) {
					t.Errorf("AfterFunc returned false")
				}
				time.Sleep(5 * time.Millisecond)
				_, _ = w.WriteString("completed-in-serve")
				d.Complete()
				// Calling AfterFunc after Complete (same generation, phase==deferDone) must return false.
				if d.AfterFunc(time.Millisecond, func() {}) {
					t.Errorf("AfterFunc after Complete returned true")
				}
			}
		}), Options{})

		c, br := dial(t, addr)
		_, _ = io.WriteString(c, "GET /expire-in-serve HTTP/1.1\r\nHost: x\r\n\r\n")
		r1 := readResp(t, br, "GET")
		b1, _ := io.ReadAll(r1.Body)
		r1.Body.Close()
		if string(b1) != "ran-on-leave-serve" {
			t.Fatalf("got %q, want ran-on-leave-serve", b1)
		}

		_, _ = io.WriteString(c, "GET /expire-then-complete-in-serve HTTP/1.1\r\nHost: x\r\n\r\n")
		r2 := readResp(t, br, "GET")
		b2, _ := io.ReadAll(r2.Body)
		r2.Body.Close()
		if string(b2) != "completed-in-serve" {
			t.Fatalf("got %q, want completed-in-serve", b2)
		}
		time.Sleep(10 * time.Millisecond)
		if canceledFired.Load() != 0 {
			t.Fatalf("canceled timerReadyInServe callback fired")
		}
	})

	t.Run("claiming-expiry-directly-on-serve-stack", func(t *testing.T) {
		var once atomic.Bool
		hookFn := func() {
			if once.CompareAndSwap(false, true) {
				// Sleep inside AfterFunc on the ServeHTTP stack so onWheelExpire
				// transitions timerClaiming -> timerExpiredClaiming while inServe != 0.
				time.Sleep(4 * time.Millisecond)
			}
		}
		testHookAfterWheelArm.Store(&hookFn)
		defer testHookAfterWheelArm.Store(nil)

		addr := startServer(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			d, err := Defer(w)
			if err != nil {
				w.WriteHeader(StatusInternalError)
				return
			}
			if !d.AfterFunc(time.Millisecond, func() {
				_, _ = w.WriteString("expired-claiming-in-serve")
				d.Complete()
			}) {
				t.Errorf("AfterFunc returned false")
			}
		}), Options{})

		c, br := dial(t, addr)
		_, _ = io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		rsp := readResp(t, br, "GET")
		b, _ := io.ReadAll(rsp.Body)
		rsp.Body.Close()
		if string(b) != "expired-claiming-in-serve" {
			t.Fatalf("got %q, want expired-claiming-in-serve", b)
		}
	})

	t.Run("concurrent-complete-vs-afterfunc-claiming-deterministic", func(t *testing.T) {
		// Pin down Complete racing right after AfterFunc claims timerClaiming:
		// (1) Complete runs to completion while G1 is paused at testHookAfterTimerClaim;
		// (2) deferState transitions to deferFinalizing before cancelDeferredTimer runs,
		//     exercising abortClaimingTimer's own CAS -> timerDone path.
		claimedCh := make(chan struct{})
		releaseClaim := make(chan struct{})
		var hookOnce atomic.Bool
		hookFn := func() {
			if hookOnce.CompareAndSwap(false, true) {
				close(claimedCh)
				<-releaseClaim
			}
		}
		testHookAfterTimerClaim.Store(&hookFn)
		defer testHookAfterTimerClaim.Store(nil)

		afRes := make(chan bool, 1)
		addr := startServer(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			d, err := Defer(w)
			if err != nil {
				return
			}
			if string(r.URI.Path) == "/cas-done" {
				// 1. Stale generation check before claiming (line 545).
				if (Deferred{a: d.a, gen: d.gen + 1}).AfterFunc(time.Millisecond, func() {}) {
					t.Errorf("mismatched generation must return false")
				}
				// 2. Non-armed/waiting phase check before claiming (line 548).
				d.a.deferState.Store((d.gen << deferPhaseBits) | deferFinalizing)
				if d.AfterFunc(time.Millisecond, func() {}) {
					t.Errorf("deferFinalizing before claim must return false")
				}
				d.a.deferState.Store((d.gen << deferPhaseBits) | deferArmed)

				// 3. Install hook that flips deferState -> deferFinalizing AFTER claiming
				// timerClaiming (before cancelDeferredTimer touches timerState), exercising
				// abortClaimingTimer's own CAS -> timerDone path deterministically.
				casHook := func() {
					d.a.deferState.Store((d.gen << deferPhaseBits) | deferFinalizing)
				}
				testHookAfterTimerClaim.Store(&casHook)
				ok := d.AfterFunc(time.Millisecond, func() {})
				testHookAfterTimerClaim.Store(nil)

				// Restore clean state so Complete() finalizes the response normally.
				d.a.timerState.Store(d.gen << timerGenShift)
				d.a.deferState.Store((d.gen << deferPhaseBits) | deferArmed)
				if ok {
					t.Errorf("expected AfterFunc to abort when deferState flipped after claim")
				}
				_, _ = w.WriteString("cas-done-ok")
				d.Complete()
				return
			}
			go func() {
				afRes <- d.AfterFunc(time.Millisecond, func() {
					t.Errorf("aborted claiming timer must never fire")
				})
			}()
			<-claimedCh
			_, _ = w.WriteString("completed-during-claim")
			d.Complete()
		}), Options{})

		c, br := dial(t, addr)
		_, _ = io.WriteString(c, "GET /race HTTP/1.1\r\nHost: x\r\n\r\n")
		rsp := readResp(t, br, "GET")
		b, _ := io.ReadAll(rsp.Body)
		rsp.Body.Close()
		close(releaseClaim)
		if string(b) != "completed-during-claim" || <-afRes {
			t.Fatalf("got %q, want completed-during-claim and AfterFunc=false", b)
		}

		c2, br2 := dial(t, addr)
		_, _ = io.WriteString(c2, "GET /cas-done HTTP/1.1\r\nHost: x\r\n\r\n")
		rsp2 := readResp(t, br2, "GET")
		b2, _ := io.ReadAll(rsp2.Body)
		rsp2.Body.Close()
		if string(b2) != "cas-done-ok" {
			t.Fatalf("got %q, want cas-done-ok", b2)
		}
	})
}
