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

import "testing"

func TestStatsSnapshot(t *testing.T) {
	var c counters
	c.activeConns.Store(3)
	c.totalRequests.Store(10)
	c.totalResponses.Store(9)
	c.bytesRead.Store(100)
	c.bytesWritten.Store(200)
	c.protocolErrors.Store(1)
	c.rejected.Store(2)
	c.timeouts.Store(3)
	s := c.snapshot()
	if s.ActiveConns != 3 || s.TotalRequests != 10 || s.TotalResponses != 9 ||
		s.BytesRead != 100 || s.BytesWritten != 200 ||
		s.ProtocolErrors != 1 || s.Rejected != 2 || s.Timeouts != 3 {
		t.Fatalf("snapshot = %+v", s)
	}
}
