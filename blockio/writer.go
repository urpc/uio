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
// window is full. Calling Write from the connection's own turn returns
// [ErrOnTurn].
func (w *Writer) Write(p []byte) (int, error) {
	return w.gate.write(p)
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
