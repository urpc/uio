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

import "sync/atomic"

// Stats is a point-in-time, zero-allocation snapshot of a Server.
type Stats struct {
	ActiveConns    int64
	TotalRequests  uint64
	TotalResponses uint64
	BytesRead      uint64
	BytesWritten   uint64
	ProtocolErrors uint64
	Rejected       uint64
	Timeouts       uint64
}

type counters struct {
	activeConns    atomic.Int64
	totalRequests  atomic.Uint64
	totalResponses atomic.Uint64
	bytesRead      atomic.Uint64
	bytesWritten   atomic.Uint64
	protocolErrors atomic.Uint64
	rejected       atomic.Uint64
	timeouts       atomic.Uint64
}

func (c *counters) snapshot() Stats {
	return Stats{
		ActiveConns:    c.activeConns.Load(),
		TotalRequests:  c.totalRequests.Load(),
		TotalResponses: c.totalResponses.Load(),
		BytesRead:      c.bytesRead.Load(),
		BytesWritten:   c.bytesWritten.Load(),
		ProtocolErrors: c.protocolErrors.Load(),
		Rejected:       c.rejected.Load(),
		Timeouts:       c.timeouts.Load(),
	}
}
