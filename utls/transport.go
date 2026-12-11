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

package utls

import (
	"errors"
	"io"
	"net"
	"time"

	"github.com/urpc/uio"
)

// transport is what crypto/tls reads and writes the connection through. To
// crypto/tls it is a net.Conn: Read serves the ciphertext the connection
// below delivered — the current turn's chunk in place, what earlier turns
// kept copied — at most the rest of the record under way so crypto/tls's own
// buffer stays record-sized. During the handshake a Read that runs out
// suspends the handshake's coroutine and returns when the next round
// resumes it with more; afterwards it never waits, and reports errWouldBlock
// instead, which is how the record path runs without a goroutine. Write
// sends a record on the connection below.
type transport struct {
	c *conn
}

// Read is crypto/tls reading the transport; see the type's comment.
// Runs exclusively on the connection's serialized turn (including the
// handshake coroutine resumed synchronously via iter.Pull).
func (t *transport) Read(p []byte) (int, error) {
	c := t.c
	for {
		if n := t.serve(p); n > 0 {
			return n, nil
		}
		if c.transportClosed.Load() || c.ended.Load() {
			return 0, errClosed
		}
		if c.lowerEnded {
			return 0, io.EOF // the stream below ended: no more bytes come
		}
		if c.yield == nil {
			return 0, errWouldBlock
		}
		// Hand control back to the round that runs us; the next round goes
		// on from here with what it carries, or the stop ends us.
		if !c.yield(struct{}{}) {
			return 0, net.ErrClosed
		}
	}
}

// serve copies into p the ciphertext the connection holds — what earlier turns
// carried in pending, then the chunk the current turn lent — no further than
// the end of the record under way.
func (t *transport) serve(p []byte) int {
	c := t.c
	n := 0
	if c.readAt < len(c.pending) {
		k := c.rec.take(p, c.pending[c.readAt:])
		c.readAt += k
		n += k
		if c.readAt == len(c.pending) {
			c.releasePending()
		}
		if n == len(p) || c.rec.atBoundary() {
			return n
		}
	}
	if c.liveAt < len(c.live) {
		k := c.rec.take(p[n:], c.live[c.liveAt:])
		c.liveAt += k
		n += k
	}
	return n
}

// Write is crypto/tls writing a record; the connection below copies it, as
// crypto/tls reuses its buffer for the next record. A close this end asked
// for still sends its goodbye out; only a connection that is gone refuses.
func (t *transport) Write(p []byte) (int, error) {
	c := t.c
	if c.isGone() {
		return 0, errClosed
	}
	c.outMu.Lock()
	// While multi-record OnWriteDirect/OnWritevDirect is staging records into
	// directBuf, route EVERY transport.Write (including on-turn TLS alerts or
	// KeyUpdate replies) into directBuf under outMu so AEAD sequence order on
	// the wire is never inverted.
	if c.directBuf != nil {
		_, _ = c.directBuf.Write(p)
		c.outMu.Unlock()
		return len(p), nil
	}
	if len(c.outPending) > 0 {
		if err := c.flushOutPendingLocked(); err != nil {
			c.outMu.Unlock()
			if c.ctx != nil {
				_ = c.ctx.Abort(err)
			}
			return 0, err
		}
		if len(c.outPending) > 0 {
			c.outPending = append(c.outPending, p...)
			c.outHeld.Store(int64(len(c.outPending)))
			c.outMu.Unlock()
			return len(p), nil
		}
	}
	var n int
	var err error
	// !c.inOwnTurn() must stay first: on-turn calls (e.g. TLS alerts or
	// KeyUpdate replies from c.tls.Read) run without c.writeMu and must never
	// touch c.directDst or c.directClaimed.
	if !c.inOwnTurn() && c.directDst != nil && !c.directClaimed {
		var written int
		var direct, claimed bool
		n, written, direct, claimed, err = c.directDst.WriteDirectNoReport(p)
		if direct {
			if claimed {
				c.directClaimed = true
				c.directWritten = written
				c.directOverflow = err != nil && errors.Is(err, io.ErrShortWrite)
			}
			if err != nil {
				if errors.Is(err, uio.ErrOutboundOverflow) {
					werr := c.writeLowerOrStageLocked(p[n:])
					c.outMu.Unlock()
					if werr != nil {
						return 0, werr
					}
					return len(p), nil
				}
				c.outMu.Unlock()
				return 0, err
			}
			c.outMu.Unlock()
			return len(p), nil
		}
	}
	err = c.writeLowerOrStageLocked(p)
	c.outMu.Unlock()
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

// Close is crypto/tls abandoning the transport.
func (t *transport) Close() error {
	t.c.transportShutdown()
	return nil
}

func (t *transport) LocalAddr() net.Addr              { return t.c.ctx.Lower().LocalAddr() }
func (t *transport) RemoteAddr() net.Addr             { return t.c.ctx.Lower().RemoteAddr() }
func (t *transport) SetDeadline(time.Time) error      { return nil }
func (t *transport) SetReadDeadline(time.Time) error  { return nil }
func (t *transport) SetWriteDeadline(time.Time) error { return nil }

// recordCursor follows the TLS record framing of the ciphertext stream, so
// that Read can stop at the end of each record: a five-byte header whose
// last two bytes are the length of the body that follows.
type recordCursor struct {
	header [5]byte
	// headerLen is how much of the current record's header has been handed
	// over, and bodyLeft how much of its body has not.
	headerLen int
	bodyLeft  int
}

// take copies into p what src holds of the current record, as much as p has
// room for, and reports how many bytes it copied.
func (r *recordCursor) take(p, src []byte) int {
	if len(src) > len(p) {
		src = src[:len(p)]
	}
	n := 0
	if r.headerLen < len(r.header) {
		k := copy(r.header[r.headerLen:], src)
		r.headerLen += k
		n = k
		if r.headerLen < len(r.header) {
			return copy(p, src[:n])
		}
		r.bodyLeft = int(r.header[3])<<8 | int(r.header[4])
	}
	k := min(r.bodyLeft, len(src)-n)
	r.bodyLeft -= k
	n += k
	if r.bodyLeft == 0 {
		r.headerLen = 0
	}
	return copy(p, src[:n])
}

// atBoundary reports the cursor between records: no header and no body under
// way.
func (r *recordCursor) atBoundary() bool { return r.headerLen == 0 && r.bodyLeft == 0 }
