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
	"sync/atomic"

	"github.com/urpc/uio/internal/goid"
)

// Stats is a point-in-time, zero-allocation snapshot of a Server.
type Stats struct {
	// ActiveConns is the current number of open connections on the server,
	// including hijacked connections and CONNECT tunnel legs.
	ActiveConns int64
	// TotalRequests is the cumulative number of parsed HTTP requests.
	TotalRequests uint64
	// TotalResponses is the cumulative number of dispatched responses.
	TotalResponses uint64
	// BytesRead is the cumulative transport bytes read across all connections.
	BytesRead uint64
	// BytesWritten is the cumulative transport bytes written across all connections.
	BytesWritten uint64
	// ProtocolErrors is the cumulative number of malformed/smuggled requests rejected.
	ProtocolErrors uint64
	// Rejected is the cumulative number of connections/requests refused for limits
	// (MaxConns, MaxHeaderBytes/431, MaxBodyBytes/413).
	Rejected uint64
	// Timeouts is the cumulative number of header, body, write, or idle timeouts.
	Timeouts uint64
}

// statsStripes sizes the counter table for wide hosts (up to 128 threads):
// each goroutine updates one cache-line-isolated stripe selected by its id, so
// steady-state workers keep their own stripe warm in L1 without bouncing lines
// across CPUs.
const statsStripes = 128

// statsStripe keeps one shard's counters on its own 64-byte cache line
// (8 x 8 bytes), avoiding cross-core cache-line bouncing on hot request paths.
type statsStripe struct {
	activeConns    atomic.Int64
	totalRequests  atomic.Uint64
	totalResponses atomic.Uint64
	bytesRead      atomic.Uint64
	bytesWritten   atomic.Uint64
	protocolErrors atomic.Uint64
	rejected       atomic.Uint64
	timeouts       atomic.Uint64
}

type counters struct {
	stripes [statsStripes]statsStripe
}

func (c *counters) stripe(key uint32) *statsStripe {
	return &c.stripes[key&(statsStripes-1)]
}

func (c *counters) local() *statsStripe {
	return c.stripe(uint32(goid.Get()))
}

func (c *counters) activeCount() int64 {
	var total int64
	for i := range c.stripes {
		total += c.stripes[i].activeConns.Load()
	}
	return total
}

func (c *counters) snapshot() Stats {
	var st Stats
	for i := range c.stripes {
		s := &c.stripes[i]
		st.ActiveConns += s.activeConns.Load()
		st.TotalRequests += s.totalRequests.Load()
		st.TotalResponses += s.totalResponses.Load()
		st.BytesRead += s.bytesRead.Load()
		st.BytesWritten += s.bytesWritten.Load()
		st.ProtocolErrors += s.protocolErrors.Load()
		st.Rejected += s.rejected.Load()
		st.Timeouts += s.timeouts.Load()
	}
	if st.ActiveConns < 0 {
		st.ActiveConns = 0
	}
	return st
}
