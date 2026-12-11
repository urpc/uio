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
	"sync"
	"sync/atomic"
	"time"
)

const coarseClockTick = 100 * time.Millisecond

type coarseSnapshot struct {
	nano     int64
	sec      int64
	date     string
	dateLine string // "Date: <date>\r\n"
	okDate   string // "HTTP/1.1 200 OK\r\nDate: <date>\r\n"
}

var (
	coarseState atomic.Pointer[coarseSnapshot]
	coarseMu    sync.Mutex
	coarseRefs  int
	coarseStop  chan struct{}
	coarseDone  chan struct{}
)

func makeCoarseSnapshot(now time.Time, prev *coarseSnapshot) *coarseSnapshot {
	sec := now.Unix()
	var date, dateLine, okDate string
	if prev != nil && prev.sec == sec {
		date = prev.date
		dateLine = prev.dateLine
		okDate = prev.okDate
	} else {
		date = now.UTC().Format("Mon, 02 Jan 2006 15:04:05 GMT")
		dateLine = "Date: " + date + "\r\n"
		okDate = "HTTP/1.1 200 OK\r\n" + dateLine
	}
	return &coarseSnapshot{
		nano:     max(int64(now.Sub(rescueEpoch))+1, 1),
		sec:      sec,
		date:     date,
		dateLine: dateLine,
		okDate:   okDate,
	}
}

// acquireCoarseClock starts the shared 100ms clock updater while at least one
// Server is serving, avoiding per-request time.Now() calls on hot HTTP paths.
// The returned release function stops the updater once the last server exits.
func acquireCoarseClock() func() {
	coarseMu.Lock()
	if coarseRefs == 0 {
		snap := makeCoarseSnapshot(time.Now(), nil)
		coarseState.Store(snap)
		stop := make(chan struct{})
		done := make(chan struct{})
		coarseStop = stop
		coarseDone = done
		go runCoarseClock(snap, stop, done)
	}
	coarseRefs++
	coarseMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			coarseMu.Lock()
			coarseRefs--
			var stop, done chan struct{}
			if coarseRefs == 0 {
				stop, done = coarseStop, coarseDone
				coarseStop, coarseDone = nil, nil
			}
			coarseMu.Unlock()
			if stop != nil {
				close(stop)
				<-done
				coarseMu.Lock()
				if coarseRefs == 0 {
					coarseState.Store(nil)
				}
				coarseMu.Unlock()
			}
		})
	}
}

func runCoarseClock(prev *coarseSnapshot, stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(coarseClockTick)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case now := <-ticker.C:
			prev = makeCoarseSnapshot(now, prev)
			coarseState.Store(prev)
		}
	}
}

// monoNowNano returns positive monotonic nanoseconds since rescueEpoch.
func monoNowNano() int64 {
	return max(int64(time.Since(rescueEpoch))+1, 1)
}

// monoDeadlineTime reconstructs a time.Time in rescueEpoch's monotonic domain
// so uio.Conn.SetWakeDeadline takes its zero-syscall monotonic fast path and
// deadlines remain immune to CLOCK_REALTIME jumps or slews.
func monoDeadlineTime(dueNano int64) time.Time {
	return rescueEpoch.Add(time.Duration(dueNano - 1))
}

// coarseNowNano returns the cached monotonic timestamp in nanoseconds while a
// server is serving, falling back to monoNowNano() otherwise.
func coarseNowNano() int64 {
	if s := coarseState.Load(); s != nil {
		return s.nano
	}
	return monoNowNano()
}

// nowNanoFor returns the cached coarse monotonic timestamp when timeout d is at
// least one second, or a fresh monotonic timestamp for sub-second timeouts.
func nowNanoFor(d time.Duration) int64 {
	if d >= time.Second {
		return coarseNowNano()
	}
	return monoNowNano()
}
