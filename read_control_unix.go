//go:build (linux || darwin || netbsd || freebsd || openbsd || dragonfly) && !stdio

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
// bytes — once that consumer ran unpaused and asked for nothing more.
func (conn *fdConn) closeDeferredReadEOF() {
	if conn.readEOF() && conn.autoCloseOnEOF() && !conn.currentReadControl().Held() &&
		(conn.readEnded() || conn.taskState.Load()&ioEventWake == 0) {
		conn.requestClose(io.EOF)
	}
}

// endedBehind reports the peer's end of the stream, bytes still buffered
// included.
func (conn *fdConn) endedBehind() bool { return conn.readEOF() }

// consumerStarts is the stdio backend's resume-turn bookkeeping; a native
// turn clears it in consumerMayRunControlled.
func (*fdConn) consumerStarts() {}

//go:noinline
func (conn *fdConn) consumerMayRunControlled() bool {
	if !conn.entry.directConsumer {
		return true
	}
	c := conn.currentReadControl()
	if c.ReadPaused() {
		return false
	}
	c.ConsumerRuns()
	return true
}

func (conn *fdConn) currentReadControl() *readcontrol.Control {
	if w := conn.wake.Load(); w != nil {
		return w.readControl.Load()
	}
	return nil
}

func (conn *fdConn) ensureReadControl() *readcontrol.Control {
	w := conn.wakeState()
	if c := w.readControl.Load(); c != nil {
		return c
	}
	c := readcontrol.New(conn.checkReadControl, func() error {
		if err := conn.checkReadControl(); err != nil {
			return err
		}
		// Edges were dropped while paused: the resume turn hands over what
		// was retained, then reads the socket.
		conn.scheduleIO(ioEventResume)
		return nil
	})
	if w.readControl.CompareAndSwap(nil, c) {
		return c
	}
	return w.readControl.Load()
}
