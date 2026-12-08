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
			raw, ok, err := d.line(conn, maxChunkLine, ErrChunked)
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
				extValid = validChunkExt(raw[ext:])
				name = trimTrailingBWS(name[:ext])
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
			raw, ok, err := d.line(conn, d.maxTrail, ErrHeaderTooLarge)
			if err != nil {
				d.err = err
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

func trimTrailingBWS(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == ' ' || b[len(b)-1] == '\t') {
		b = b[:len(b)-1]
	}
	return b
}

// validChunkExt validates chunk-ext per RFC 9112 §7.1.1:
//
//	chunk-ext      = *( BWS ";" BWS chunk-ext-name [ BWS "=" BWS chunk-ext-val ] )
//	chunk-ext-name = token
//	chunk-ext-val  = token / quoted-string
//
// ext begins at the first ';'. Rejecting bare semicolons, non-token names,
// unterminated quotes, and control characters closes chunk-extension smuggling
// differentials.
func validChunkExt(ext []byte) bool {
	i := 0
	for i < len(ext) {
		for i < len(ext) && (ext[i] == ' ' || ext[i] == '\t') {
			i++
		}
		if i >= len(ext) {
			return false // trailing BWS without another ';'
		}
		if ext[i] != ';' {
			return false
		}
		i++
		for i < len(ext) && (ext[i] == ' ' || ext[i] == '\t') {
			i++
		}
		nameStart := i
		for i < len(ext) && invalidToken[ext[i]] == 0 {
			i++
		}
		if i == nameStart {
			return false // bare ';' or invalid chunk-ext-name
		}
		wsStart := i
		for i < len(ext) && (ext[i] == ' ' || ext[i] == '\t') {
			i++
		}
		if i >= len(ext) {
			return i == wsStart // no trailing BWS after final chunk-ext-name
		}
		if ext[i] == ';' {
			continue
		}
		if ext[i] != '=' {
			return false
		}
		i++
		for i < len(ext) && (ext[i] == ' ' || ext[i] == '\t') {
			i++
		}
		if i >= len(ext) {
			return false
		}
		if ext[i] == '"' {
			i++
			closed := false
			for i < len(ext) {
				c := ext[i]
				if c == '\\' {
					i++
					if i >= len(ext) {
						return false
					}
					q := ext[i]
					if q != '\t' && (q < 0x20 || q == 0x7f) {
						return false
					}
					i++
					continue
				}
				if c == '"' {
					i++
					closed = true
					break
				}
				if c != '\t' && (c < 0x20 || c == 0x7f) {
					return false
				}
				i++
			}
			if !closed {
				return false
			}
		} else {
			valStart := i
			for i < len(ext) && invalidToken[ext[i]] == 0 {
				i++
			}
			if i == valStart {
				return false
			}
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
			if !validChunkExt(raw[ext:]) {
				return nil, 0, false
			}
			name = trimTrailingBWS(name[:ext])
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
// false when more bytes are needed; a bare LF is rejected immediately with
// ErrChunked, and a line longer than limit returns tooLongErr.
// The search is bounded to limit+2 bytes: the first block may be a short
// fragment of the line with the body's data behind it in later blocks, so the
// total inbound length says nothing about the line's length.
func (d *chunkStream) line(conn uio.Conn, limit int, tooLongErr error) ([]byte, bool, error) {
	chunk := conn.PeekChunk()
	win := chunk[:min(len(chunk), limit+2)]
	if lf := bytes.IndexByte(win, '\n'); lf >= 0 {
		if lf == 0 || win[lf-1] != '\r' {
			return nil, false, ErrChunked
		}
		return win[:lf-1], true, nil
	}
	if len(chunk) >= limit+2 {
		return nil, false, tooLongErr
	}
	if n := conn.InboundBuffered(); n > len(chunk) {
		_ = conn.ReserveInbound(min(n, limit+2))
		chunk = conn.PeekChunk()
		win = chunk[:min(len(chunk), limit+2)]
		if lf := bytes.IndexByte(win, '\n'); lf >= 0 {
			if lf == 0 || win[lf-1] != '\r' {
				return nil, false, ErrChunked
			}
			return win[:lf-1], true, nil
		}
		if len(chunk) >= limit+2 {
			return nil, false, tooLongErr
		}
	}
	return nil, false, nil
}
