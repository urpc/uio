/*
 * Copyright 2024 the urpc project
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *      http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package uhttp

import (
	"bytes"

	"github.com/urpc/uio"
)

// chunkStream decodes a chunked request body on the connection's turn into an
// async handler's window, as the bytes arrive: the handler reads decoded bytes
// through streamBody while the turn walks the framing, so a body of any length
// holds only the window. Malformed framing, an oversize body or an oversize
// trailer section ends the stream with an error the handler's Read reports once
// the bytes already decoded are read.
type chunkStream struct {
	state    chunkState
	left     int64 // bytes left in the current chunk
	total    int64 // decoded bytes so far
	max      int64 // MaxBodyBytes
	maxTrail int   // MaxHeaderBytes: the trailer section's bound
	trailer  *Header
	buf      []byte // owned storage for trailer lines; see feed
	trailN   int    // trailer section bytes seen
	done     bool
	err      error
}

// feed decodes what is inbound into body, returning whether it consumed bytes
// and whether the window filled. It stops at the end of the body (done), at a
// fault (err), or when more bytes are needed. It runs on the connection's turn.
func (d *chunkStream) feed(conn uio.Conn, body *streamBody) (progressed, full bool) {
	for !d.done && d.err == nil {
		switch d.state {
		case chunkSize:
			raw, ok, err := d.line(conn, maxChunkLine)
			if err != nil {
				d.err = err
				return
			}
			if !ok {
				return
			}
			name := raw
			extValid := true
			if ext := bytes.IndexByte(name, ';'); ext >= 0 {
				extValid = validChunkExt(raw[ext+1:])
				name = name[:ext]
			}
			size, valid := parseHex(name)
			_, _ = conn.Discard(len(raw) + 2)
			progressed = true
			if !extValid || !valid {
				d.err = ErrChunked
				return
			}
			if size == 0 {
				d.state = chunkTrailer
				continue
			}
			if size > d.max-d.total {
				d.err = ErrBodyTooLarge
				return
			}
			d.left, d.state = size, chunkData

		case chunkData:
			if d.left == 0 {
				d.state = chunkCRLF
				continue
			}
			chunk := conn.PeekChunk()
			if len(chunk) == 0 {
				return
			}
			n := min(int64(len(chunk)), d.left)
			got, isFull := body.produce(chunk[:n])
			if got > 0 {
				_, _ = conn.Discard(got)
				d.left -= int64(got)
				d.total += int64(got)
				progressed = true
			}
			if isFull {
				full = true
				return
			}

		case chunkCRLF:
			chunk := conn.PeekChunk()
			if len(chunk) < 2 {
				if conn.InboundBuffered() < 2 {
					return
				}
				_ = conn.ReserveInbound(2)
				chunk = conn.PeekChunk()
				if len(chunk) < 2 {
					return
				}
			}
			if chunk[0] != '\r' || chunk[1] != '\n' {
				d.err = ErrChunked
				return
			}
			_, _ = conn.Discard(2)
			progressed = true
			d.state = chunkSize

		case chunkTrailer:
			raw, ok, err := d.line(conn, d.maxTrail)
			if err != nil {
				if err == ErrChunked {
					d.err = ErrHeaderTooLarge
				} else {
					d.err = err
				}
				return
			}
			if !ok {
				return
			}
			d.trailN += len(raw) + 2
			if d.trailN > d.maxTrail {
				d.err = ErrHeaderTooLarge
				return
			}
			if len(raw) == 0 {
				_, _ = conn.Discard(2)
				progressed = true
				d.done = true
				return
			}
			if err := checkTrailerLine(raw); err != nil {
				d.err = err
				return
			}
			// Copy the field into the decoder's own buffer before consuming it:
			// the bytes may sit in a pooled block that the last Discard returns
			// to the pool while the handler still reads the Trailer.
			start := len(d.buf)
			d.buf = append(d.buf, raw...)
			_, _ = conn.Discard(len(raw) + 2)
			line := d.buf[start:]
			colon := bytes.IndexByte(line, ':')
			if d.trailer != nil {
				d.trailer.addParsed(line[:colon], trimOWS(line[colon+1:]))
			}
			progressed = true
		}
	}
	return
}

// validChunkExt rejects bare CR/LF and control characters in chunk extensions
// (RFC 9112 §7.1.1) to prevent request smuggling via proxies that split chunk
// lines on bare LF.
func validChunkExt(ext []byte) bool {
	for _, b := range ext {
		if (b < 0x20 && b != '\t') || b == 0x7f {
			return false
		}
	}
	return true
}

// tryDecodeInlineChunked decodes a complete, trailer-free chunked body already
// buffered in src into dst[:0] without allocating a chunkStream or streamBody.
// Any incomplete framing, trailer section, oversize body, or syntax error
// returns ok=false so the caller falls back to chunkStream with identical
// streaming and error semantics.
func tryDecodeInlineChunked(src, dst []byte, maxBody int64) (out []byte, consumed int, ok bool) {
	out = dst[:0]
	off := 0
	for {
		rem := src[off:]
		scanLen := min(len(rem), maxChunkLine+2)
		i := bytes.Index(rem[:scanLen], crlf)
		if i < 0 {
			return nil, 0, false
		}
		raw := rem[:i]
		name := raw
		if ext := bytes.IndexByte(name, ';'); ext >= 0 {
			if !validChunkExt(raw[ext+1:]) {
				return nil, 0, false
			}
			name = name[:ext]
		}
		size, valid := parseHex(name)
		if !valid {
			return nil, 0, false
		}
		off += i + 2
		if size == 0 {
			if off+2 <= len(src) && src[off] == '\r' && src[off+1] == '\n' {
				return out, off + 2, true
			}
			return nil, 0, false
		}
		if size > maxBody-int64(len(out)) || int64(len(out))+size > streamWindow {
			return nil, 0, false
		}
		need := int(size)
		if need+2 > len(src)-off {
			return nil, 0, false
		}
		if src[off+need] != '\r' || src[off+need+1] != '\n' {
			return nil, 0, false
		}
		out = append(out, src[off:off+need]...)
		off += need + 2
	}
}

// line returns the next CRLF-terminated line without its terminator, gathering
// across inbound blocks when the first block does not hold it whole. ok is
// false when more bytes are needed; a line longer than limit is ErrChunked.
// The search is bounded to limit+2 bytes: the first block may be a short
// fragment of the line with the body's data behind it in later blocks, so the
// total inbound length says nothing about the line's length.
func (d *chunkStream) line(conn uio.Conn, limit int) ([]byte, bool, error) {
	chunk := conn.PeekChunk()
	if i := bytes.Index(chunk[:min(len(chunk), limit+2)], crlf); i >= 0 {
		return chunk[:i], true, nil
	}
	if len(chunk) >= limit+2 {
		return nil, false, ErrChunked
	}
	if n := conn.InboundBuffered(); n > len(chunk) {
		_ = conn.ReserveInbound(min(n, limit+2))
		chunk = conn.PeekChunk()
		if i := bytes.Index(chunk[:min(len(chunk), limit+2)], crlf); i >= 0 {
			return chunk[:i], true, nil
		}
		if len(chunk) >= limit+2 {
			return nil, false, ErrChunked
		}
	}
	return nil, false, nil
}
