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
	"sync/atomic"
	"time"
)

var monoEpoch = time.Now()

// testNTPWallOffsetNano is retained for tests that simulate CLOCK_REALTIME
// steps; monotonic wake deadlines ignore it completely.
var testNTPWallOffsetNano atomic.Int64

// monoNowNano returns positive monotonic nanoseconds since process start.
func monoNowNano() int64 {
	return max(int64(time.Since(monoEpoch))+1, 1)
}

// monoDeadlineNano anchors when into the monotonic monoNowNano domain at arm
// time so subsequent CLOCK_REALTIME steps (e.g. backward NTP jumps) cannot
// extinguish or stall armed wake timers. When when already embeds a monotonic
// reading, it converts in O(1) without calling time.Now().
func monoDeadlineNano(when time.Time) int64 {
	if when.IsZero() {
		return 0
	}
	if when != when.Round(0) {
		return max(int64(when.Sub(monoEpoch))+1, 1)
	}
	now := time.Now()
	return max(int64(now.Sub(monoEpoch))+1+int64(when.Sub(now)), 1)
}

// monoAnchorTime returns when unchanged if it already embeds a monotonic
// reading, or anchors a wall-only time.Time into monoEpoch's monotonic domain.
func monoAnchorTime(when time.Time, dueMono int64) time.Time {
	if when.IsZero() || when != when.Round(0) {
		return when
	}
	return monoEpoch.Add(time.Duration(dueMono - 1))
}
