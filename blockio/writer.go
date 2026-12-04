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

package blockio

import (
	"context"
	"io"
	"net"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/internal/readcontrol"
)

// Writer adapts only the write side of a stream [uio.Conn] to a blocking
// [io.Writer] while input remains callback-driven on the connection's turn.
//
// Write waits when the outbound window is full instead of failing with
// [uio.ErrOutboundOverflow]. Writer does not touch the connection's input or
// userdata; the callback owner must call [Writer.Release] from OnClose so
// pending and future writes unblock when the connection ends.
type Writer struct {
	gate writeGate
}

// NewWriter creates a blocking Writer for raw. Connections without stream
// flow-control / write-progress support (such as datagram sockets) return
// [uio.ErrUnsupported].
func NewWriter(raw uio.Conn) (*Writer, error) {
	if raw == nil || readcontrol.ControlOf(raw) == nil {
		return nil, uio.ErrUnsupported
	}
	w := &Writer{}
	w.gate.init()
	if !w.gate.bind(raw) {
		return nil, uio.ErrUnsupported
	}
	if raw.State()&uio.StateClosed != 0 {
		w.gate.close(net.ErrClosed)
	}
	return w, nil
}

// Write writes p to the underlying connection, blocking when the outbound
// window is full. Concurrent Write calls are serialized so each call's chunks
// stay contiguous, but multi-chunk Write must not be mixed concurrently with
// [Writer.WriteOwnedContext] when frame boundaries must remain intact. Calling
// Write from the connection's own turn returns [ErrOnTurn].
func (w *Writer) Write(p []byte) (int, error) {
	return w.gate.write(p)
}

// WriteOwnedContext submits buf atomically without copying, blocking when
// outbound backpressure applies until space opens, ctx ends, the write
// deadline expires, or the connection closes.
//
// Unlike Write, WriteOwnedContext never splits a frame across multiple chunks
// and does not acquire Write's serialization mutex, so concurrent callers on a
// multiplexed connection each honor their own ctx independently without
// corrupting framing on cancellation or timeout (zero bytes are sent when ctx
// ends before submission). Do not mix concurrent multi-chunk Write calls with
// WriteOwnedContext on the same Writer when message boundaries must stay
// contiguous.
//
// Ownership: WriteOwnedContext always consumes buf on every return path
// (releasing it on any error before submission). Callers must not access or
// release buf after calling WriteOwnedContext. When the underlying transport
// enforces a static outbound ceiling (such as Events.MaxOutboundBuffered or
// umux's configured WindowSize) smaller than buf.Len(), WriteOwnedContext
// releases buf and returns [uio.ErrOutboundOverflow] immediately instead of
// blocking forever. On dynamic flow-controlled transports (such as umux with a
// smaller peer-advertised window or ukcp), always supply a bounded ctx. Calling
// WriteOwnedContext from the connection's own turn returns [ErrOnTurn].
func (w *Writer) WriteOwnedContext(ctx context.Context, buf *uio.Buffer) (int, error) {
	return w.gate.writeOwnedContext(ctx, buf)
}

// SetWriteDeadline sets the deadline for pending and future Write calls
// without closing the connection. A zero time clears the deadline.
func (w *Writer) SetWriteDeadline(t time.Time) error {
	w.gate.mu.Lock()
	closed := w.gate.cause != nil
	w.gate.mu.Unlock()
	if closed {
		return net.ErrClosed
	}
	w.gate.setWriteDeadline(t)
	return nil
}

// Release ends all pending and future Write calls with err (or [net.ErrClosed]
// when err is nil). Call Release from the connection's OnClose callback.
func (w *Writer) Release(err error) {
	w.gate.close(err)
}

var _ io.Writer = (*Writer)(nil)
