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

// writeControlGetter backs the package-private capability promoted by the
// zero-sized writeControlAccess field.
type writeControlGetter struct{}

type writeControlAccess = writecontrol.Access[writeControlGetter]

func (writeControlGetter) GetWriteControl(source any) *writecontrol.Control {
	if boundary, ok := source.(interface{ connWriteControl() *writecontrol.Control }); ok {
		return boundary.connWriteControl()
	}
	return nil
}

func (writeControlGetter) GetDirectSender(source any) writecontrol.DirectSender {
	if boundary, ok := source.(interface{ connDirectSender() writecontrol.DirectSender }); ok {
		return boundary.connDirectSender()
	}
	return nil
}

func (writeControlGetter) GetWriteState(source any) (writecontrol.StateBits, bool) {
	if boundary, ok := source.(interface{ offTurnWriteState() writecontrol.StateBits }); ok {
		return boundary.offTurnWriteState(), true
	}
	return 0, false
}

func (conn *fdConn) connWriteControl() *writecontrol.Control {
	if conn == nil {
		return nil
	}
	return conn.ensureWriteControl()
}

func (conn *fdConn) hasWriteControl() bool {
	return conn.currentWriteControl() != nil
}

func (l *layerNode) connWriteControl() *writecontrol.Control {
	if l == nil {
		return nil
	}
	return l.ensureWriteControl()
}

func (l *layerNode) ensureWriteControl() *writecontrol.Control {
	if c := l.writeControl.Load(); c != nil {
		return c
	}
	// Wire the stack's socket watcher before publishing l.writeControl so a
	// concurrent caller taking the fast path above cannot register a watcher
	// and check OutboundBuffered before the socket watch is live.
	l.stack.enableWriteWatch()
	inexact := l.stack.firstHeld >= 0 && l.stack.firstHeld <= l.index
	limit := l.effectiveOutboundLimit()
	c := writecontrol.NewWithLimit(inexact, limit)
	c.SetStateFunc(l.offTurnWriteState)
	if !l.writeControl.CompareAndSwap(nil, c) {
		c = l.writeControl.Load()
	}
	return c
}

func (l *layerNode) effectiveOutboundLimit() int {
	limit := l.stack.limit
	for i := 0; i <= l.index && i < len(l.stack.layers); i++ {
		node := l.stack.layers[i]
		if lim, ok := node.conn.(interface{ OutboundLimit(LayerContext) int }); ok {
			if b := lim.OutboundLimit(layerCtx{node}); b > 0 && (limit == 0 || b < limit) {
				limit = b
			}
		}
	}
	return limit
}

func (l *layerNode) offTurnWriteState() writecontrol.StateBits {
	var s writecontrol.StateBits
	if l.gate.Load()&gateWriteShut != 0 {
		s |= writecontrol.StateWriteEnded
	}
	switch l.stack.state.Load() & stackPhaseMask {
	case stackDraining, stackAborting, stackEnding:
		s |= writecontrol.StateClosing
	case stackClosed:
		s |= writecontrol.StateClosing | writecontrol.StateClosed
	}
	return s
}

func (s socketLower) connWriteControl() *writecontrol.Control {
	return writecontrol.ControlOf(s.Conn)
}
