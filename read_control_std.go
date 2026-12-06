//go:build windows || stdio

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
	"io"

	"github.com/urpc/uio/internal/readcontrol"
)

// closeDeferredReadEOF ends a plain stream whose end of stream waited for
// its consumer — paused, owed a resume turn, or woken to finish unconsumed
// bytes — once that consumer ran unpaused and asked for nothing more. It runs
// under callbackMu.
func (conn *fdConn) closeDeferredReadEOF() {
	if conn.readEOF.Load() && conn.autoCloseOnEOF() && !conn.currentReadControl().Held() &&
		((conn.inbound.Empty() && len(conn.inboundTail) == 0) || conn.wakesPending.Load() == 0) {
		conn.requestClose(io.EOF)
	}
}

// endedBehind reports the peer's end of the stream, bytes still buffered
// included.
func (conn *fdConn) endedBehind() bool { return conn.readEOF.Load() }

// consumerStarts marks the consumer's callback beginning unpaused, clearing
// any owed resume turn.
func (conn *fdConn) consumerStarts() {
	conn.currentReadControl().ConsumerRuns()
}

func (conn *fdConn) currentReadControl() *readcontrol.Control { return conn.readControl.Load() }

func (conn *fdConn) ensureReadControl() *readcontrol.Control {
	if c := conn.readControl.Load(); c != nil {
		return c
	}
	c := readcontrol.New(conn.checkReadControl, conn.Wake)
	if conn.readControl.CompareAndSwap(nil, c) {
		return c
	}
	return conn.readControl.Load()
}

func (conn *fdConn) signalReadResume() {
	select {
	case conn.readResume <- struct{}{}:
	default:
	}
}
