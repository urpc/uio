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

import "github.com/urpc/uio/internal/writecontrol"

func (conn *fdConn) currentWriteControl() *writecontrol.Control {
	return conn.writeControl.Load()
}

func (conn *fdConn) ensureWriteControl() *writecontrol.Control {
	if c := conn.writeControl.Load(); c != nil {
		return c
	}
	c := writecontrol.NewWithLimit(false, conn.payloadLimit())
	c.SetStateFunc(conn.offTurnWriteState)
	if conn.writeControl.CompareAndSwap(nil, c) {
		return c
	}
	return conn.writeControl.Load()
}

func (conn *fdConn) offTurnWriteState() writecontrol.StateBits {
	var s writecontrol.StateBits
	conn.mux.Lock()
	if conn.writeShut {
		s |= writecontrol.StateWriteEnded
	}
	conn.mux.Unlock()
	if conn.isClosing() || conn.draining.Load() {
		s |= writecontrol.StateClosing
	}
	if conn.IsClosed() {
		s |= writecontrol.StateClosed
	}
	return s
}

func (conn *fdConn) writeSideClosed() bool {
	if conn.isClosing() || conn.draining.Load() {
		return true
	}
	conn.mux.Lock()
	shut := conn.writeShut
	conn.mux.Unlock()
	return shut
}

func (conn *fdConn) closingOrDraining() bool {
	return conn.isClosing() || conn.draining.Load()
}

// notifyWriteSpace reports write progress to the connection's write-progress
// watchers (writecontrol), used by backpressure.
func (conn *fdConn) notifyWriteSpace() {
	if ctrl := conn.writeControl.Load(); ctrl != nil {
		ctrl.Notify(0)
	}
}

func (conn *fdConn) connDirectSender() writecontrol.DirectSender { return nil }

func directSocketOf(Conn) writecontrol.DirectSocket { return nil }
