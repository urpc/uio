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

// Package writecontrol shares outbound-progress notifications between the
// transport and protocol packages without adding public factory methods.
package writecontrol

import "github.com/urpc/uio/internal/bytebuf"

// Getter locates the write control belonging to the original dynamic output
// boundary. Implement it on a private zero-sized type in the boundary's owning
// package.
type Getter interface {
	GetWriteControl(source any) *Control
}

// TurnReserver reserves turn-local contiguous outbound space without public
// methods on uio.Conn or uio.Lower.
//
// BorrowTurnWrite lends the turn's scratch buffer directly for a batch of
// callback writes when nothing else is queued ahead of it. The caller appends
// via AvailableBuffer/CommitWrite and must report the written byte count to
// CommitTurnWrite before the turn returns or before any other write to this
// transport.
type TurnReserver interface {
	ReserveTurnWrite(n int) ([]byte, bool, error)
	BorrowTurnWrite(minCap int) (*bytebuf.Buffer, bool)
	CommitTurnWrite(n int)
}

// DirectSender lets an opt-in sibling package (such as uhttp) send straight to
// a native socket from outside the connection's turn when the outbound queue is
// empty and the write claim is free, avoiding the write-turn scheduler hop.
// When direct is false, nothing was sent or queued and the caller falls back to
// Conn.Write / Writev.
//
// Callers of DirectSender MUST hold no lock that Observer.OnBytesWritten or a
// writecontrol.Watch callback might acquire: OnBytesWritten runs inline under
// the write claim before returning (after any layer accounting has released).
type DirectSender interface {
	WriteDirect(p []byte) (n int, direct bool, err error)
	WritevDirect(vec [][]byte) (n int, direct bool, err error)
	WriteState() StateBits
}

// DirectSocket is the socket-level half of DirectSender handed by a single-layer
// stack to a bottom DirectLayerWriter so the layer can release its internal
// write lock and the stack can release its accounting before FinishDirectReport
// runs OnBytesWritten.
type DirectSocket interface {
	WriteDirectNoReport(p []byte) (n int, written int, direct bool, claimed bool, err error)
	FinishDirectReport(written int, overflow bool)
}

// DirectLayerWriter is an optional capability implemented by a bottom
// LayerHandler (such as utls) to accelerate opt-in DirectSender writes without
// running OnBytesWritten inline on regular Conn.Write / Conn.Writev calls.
// Implementations MUST release all internal locks before returning.
type DirectLayerWriter interface {
	OnWriteDirect(p []byte, dst DirectSocket) (n int, written int, direct bool, claimed bool, overflow bool, err error)
	OnWritevDirect(vec [][]byte, dst DirectSocket) (n int, written int, direct bool, claimed bool, overflow bool, err error)
}

// DirectGetter is optionally implemented by an Access getter to expose
// DirectSender through the existing zero-sized Access boundary without adding
// exported methods to Conn implementations.
type DirectGetter interface {
	GetDirectSender(source any) DirectSender
}

// StateGetter is optionally implemented by an Access getter to report
// off-turn-safe write and lifecycle flags without allocating Control or
// touching turn-owned inbound buffers.
type StateGetter interface {
	GetWriteState(source any) (StateBits, bool)
}

// Access exposes only a package-private capability. Embedding this zero-sized
// value first in a connection preserves its layout and lets sibling packages
// subscribe to outbound progress without adding public methods. The original
// source is passed through so a getter can support promoted access from
// concrete wrappers.
type Access[T Getter] struct{}

func (Access[T]) writeControlBoundary(source any) *Control {
	var getter T
	return getter.GetWriteControl(source)
}

func (Access[T]) directSenderBoundary(source any) DirectSender {
	var getter T
	if dg, ok := any(getter).(DirectGetter); ok {
		return dg.GetDirectSender(source)
	}
	return nil
}

func (Access[T]) writeStateBoundary(source any) (StateBits, bool) {
	var getter T
	if sg, ok := any(getter).(StateGetter); ok {
		return sg.GetWriteState(source)
	}
	return 0, false
}

// ControlOf resolves source's shared write control, or nil if unsupported.
func ControlOf(source any) *Control {
	if access, ok := source.(interface{ writeControlBoundary(any) *Control }); ok {
		return access.writeControlBoundary(source)
	}
	return nil
}

// DirectSenderOf resolves source's opt-in off-turn DirectSender capability, or
// nil when unsupported (e.g. stdio backend or multi-layer stacks).
func DirectSenderOf(source any) DirectSender {
	if access, ok := source.(interface{ directSenderBoundary(any) DirectSender }); ok {
		return access.directSenderBoundary(source)
	}
	return nil
}

// StateOf reports off-turn-safe write/lifecycle flags for source without
// allocating a Control or reading turn-owned inbound buffers.
func StateOf(source any) (StateBits, bool) {
	if access, ok := source.(interface{ writeStateBoundary(any) (StateBits, bool) }); ok {
		return access.writeStateBoundary(source)
	}
	return 0, false
}

// Watch registers fn on source's write control and reports whether source
// supports write-progress notifications.
func Watch(source any, fn func(sent int)) bool {
	c := ControlOf(source)
	if c == nil || fn == nil {
		return false
	}
	c.Watch(fn)
	return true
}
