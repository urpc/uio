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

package uio

import (
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type recoveringExec struct {
	wg sync.WaitGroup
}

func (e *recoveringExec) Submit(task IOTask) bool {
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		defer func() { _ = recover() }()
		task.RunTask()
	}()
	return true
}

func (e *recoveringExec) SubmitBatch(tasks []IOTask) int {
	for _, t := range tasks {
		e.Submit(t)
	}
	return len(tasks)
}

// TestWakeDeadlineSurvivesWallClockBackwardStep reproduces M2: an NTP backward
// step in CLOCK_REALTIME after SetWakeDeadline is armed must not extinguish a
// one-shot wake timer on plain or layered connections.
func TestWakeDeadlineSurvivesWallClockBackwardStep(t *testing.T) {
	defer testNTPWallOffsetNano.Store(0)

	for _, layered := range []bool{false, true} {
		name := "plain"
		if layered {
			name = "layered"
		}
		t.Run(name, func(t *testing.T) {
			testNTPWallOffsetNano.Store(0)
			fired := make(chan struct{}, 1)
			ev := &Events{
				Handler: FuncHandler{
					Open: func(c Conn) {
						_ = c.SetWakeDeadline(time.Now().Add(30 * time.Millisecond))
						// Simulate NTP stepping CLOCK_REALTIME backward by 10 seconds
						// right after SetWakeDeadline was armed!
						testNTPWallOffsetNano.Store(-int64(10 * time.Second))
					},
					Timer: func(Conn) error {
						select {
						case fired <- struct{}{}:
						default:
						}
						return nil
					},
				},
			}
			started := make(chan struct{})
			ev.Hooks = FuncHandler{Start: func(*Events) { close(started) }}
			serveDone := make(chan error, 1)
			go func() { serveDone <- ev.Serve() }()
			<-started
			t.Cleanup(func() {
				testNTPWallOffsetNano.Store(0)
				_ = ev.Close(nil)
				<-serveDone
			})

			var (
				ln  Listener
				err error
			)
			if layered {
				ln, err = ev.Listen("127.0.0.1:0", WithLayers(expandingBottomLayer{}))
			} else {
				ln, err = ev.Listen("127.0.0.1:0")
			}
			if err != nil {
				t.Fatal(err)
			}
			cli, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()

			select {
			case <-fired:
			case <-time.After(400 * time.Millisecond):
				t.Fatalf("%s one-shot wake timer extinguished by backward wall-clock step", name)
			}
		})
	}
}

// TestOnBytesWrittenPanicInCloseFlushDuringEventsCloseDeliversOnClose reproduces
// L1: if Observer.OnBytesWritten panics during close-time flush while
// Events.Close() stops the loop before finishIOTask runs, OnClose must still be
// delivered once before Serve returns.
func TestOnBytesWrittenPanicInCloseFlushDuringEventsCloseDeliversOnClose(t *testing.T) {
	exec := &recoveringExec{}
	var onCloseCalls atomic.Int32
	var closingNow atomic.Bool

	var ev *Events
	ev = &Events{
		Pollers:                1,
		WriteBufferedThreshold: 4096, // force small writes to queue until close flush!
		Executor:               exec,
		Handler: FuncHandler{
			Open: func(c Conn) {
				_, _ = c.Write([]byte("queued-for-close-flush"))
				closingNow.Store(true)
				_ = c.Abort(nil)
			},
			Close: func(Conn, error) {
				onCloseCalls.Add(1)
			},
		},
		Observer: FuncHandler{
			BytesWritten: func(Conn, int) {
				if closingNow.Load() {
					// Trigger Events.Close synchronously so loop.stopping/ioStopped
					// becomes true while this turn panics out of teardown's flushWrite!
					_ = ev.Close(nil)
					// Let shutdownLoops reach loop.stopIO() before finishIOTask runs.
					time.Sleep(15 * time.Millisecond)
					panic("boom-in-close-flush")
				}
			},
		},
	}

	started := make(chan struct{})
	ev.Hooks = FuncHandler{Start: func(*Events) { close(started) }}
	serveDone := make(chan error, 1)
	go func() { serveDone <- ev.Serve() }()
	<-started

	ln, err := ev.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cli, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	select {
	case <-serveDone:
	case <-time.After(3 * time.Second):
		_ = ev.Close(nil)
		<-serveDone
	}
	exec.wg.Wait()

	if got := onCloseCalls.Load(); got != 1 {
		t.Fatalf("OnClose calls = %d, want 1", got)
	}
}

// TestWallOnlyWakeDeadlineAndFarFutureClamp verifies that wall-only deadlines
// (such as time.Unix(0, due) stripped of Go's monotonic reading) are anchored
// into the same monotonic domain across both the wheel/runtime timer and
// fireWakeTimer without corrupting wakeCoarseNow or overflowing on far-future
// dates (e.g. year 2500).
func TestWallOnlyWakeDeadlineAndFarFutureClamp(t *testing.T) {
	farFuture := time.Date(2500, 1, 1, 0, 0, 0, 0, time.UTC)
	if got := monoDeadlineNano(farFuture); got <= monoNowNano() {
		t.Fatalf("far-future monoDeadlineNano(%v) overflowed to %d (now=%d)", farFuture, got, monoNowNano())
	}

	for _, layered := range []bool{false, true} {
		name := "plain"
		if layered {
			name = "layered"
		}
		t.Run(name, func(t *testing.T) {
			fired := make(chan struct{}, 4)
			var serverConn atomic.Value
			ev := &Events{
				Pollers: 1,
				Handler: FuncHandler{
					Open: func(c Conn) {
						serverConn.Store(c)
						// First arm a year-2500 wall-only deadline: must not overflow to past.
						_ = c.SetWakeDeadline(farFuture)
					},
					Read: func(c Conn) error {
						_, _ = c.Discard(-1)
						// Re-arm a short wall-only deadline (no monotonic clock reading).
						dueWall := time.Now().Add(25 * time.Millisecond).UnixNano()
						_ = c.SetWakeDeadline(time.Unix(0, dueWall))
						return nil
					},
					Timer: func(Conn) error {
						select {
						case fired <- struct{}{}:
						default:
						}
						return nil
					},
				},
			}
			started := make(chan struct{})
			ev.Hooks = FuncHandler{Start: func(*Events) { close(started) }}
			serveDone := make(chan error, 1)
			go func() { serveDone <- ev.Serve() }()
			<-started
			t.Cleanup(func() {
				_ = ev.Close(nil)
				<-serveDone
			})

			var (
				ln  Listener
				err error
			)
			if layered {
				ln, err = ev.Listen("127.0.0.1:0", WithLayers(expandingBottomLayer{}))
			} else {
				ln, err = ev.Listen("127.0.0.1:0")
			}
			if err != nil {
				t.Fatal(err)
			}
			cli, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()

			// Year-2500 deadline must NOT fire prematurely.
			select {
			case <-fired:
				t.Fatalf("%s year-2500 wake deadline fired prematurely", name)
			case <-time.After(30 * time.Millisecond):
			}

			// Trigger Read -> arm 25ms wall-only time.Unix(0, dueWall) deadline.
			if _, err := cli.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
			select {
			case <-fired:
			case <-time.After(500 * time.Millisecond):
				t.Fatalf("%s wall-only SetWakeDeadline(time.Unix(0, due)) did not fire", name)
			}
		})
	}
}
