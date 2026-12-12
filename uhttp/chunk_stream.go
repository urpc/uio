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
	"encoding/binary"

	"github.com/urpc/uio"
)

const (
	chunkStageSize      = 2 << 10
	minChunkOverheadCap = 32 << 10
)

// maxChunkOverhead bounds cumulative chunk-framing wire overhead (chunk-size
// lines, chunk extensions, and per-chunk CRLFs, excluding decoded payload and
// trailers) under MaxBodyBytes: max(MaxBodyBytes/16, 32 KiB). A 32 KiB floor
// covers >6,500 one-byte chunks on tight body limits, while scaling with
// MaxBodyBytes preserves 100k+ 1-byte chunks at the default 8 MiB limit and
// bounds excessive framing overhead on high-chunk-count streams.
func maxChunkOverhead(maxBody int64) int64 {
	return max(maxBody/16, minChunkOverheadCap)
}

// chunkStream decodes a chunked request body on the connection's turn into an
// async handler's window, as the bytes arrive: the handler reads decoded bytes
// through streamBody while the turn walks the framing, so a body of any length
// holds only the window. Malformed framing, an oversize body or an oversize
// trailer section ends the stream with an error the handler's Read reports once
// the bytes already decoded are read.
type chunkStream struct {
	state         chunkState
	left          int64 // bytes left in the current chunk
	total         int64 // decoded bytes so far
	overhead      int64 // framing bytes (size lines + extensions + chunk CRLFs) so far
	max           int64 // MaxBodyBytes
	maxTrail      int   // MaxHeaderBytes: the trailer section's byte bound
	maxTrailCount int   // MaxHeaderCount: the trailer section's field bound (0 = unbounded)
	trailer       *Header
	buf           []byte // owned storage for trailer lines; see feed
	trailN        int    // trailer section bytes seen
	trailCount    int    // trailer fields seen
	done          bool
	err           error
}

// feed decodes what is inbound into body, returning whether it consumed bytes
// and whether the window filled. It stops at the end of the body (done), at a
// fault (err), or when more bytes are needed. It runs on the connection's turn.
func (d *chunkStream) feed(conn uio.Conn, body *streamBody) (progressed, full bool) {
	maxOverhead := maxChunkOverhead(d.max)
	var stage [chunkStageSize]byte
	stageLen := 0
	unnotified := false

	pushStaged := func(wake bool) (notAccepted int, windowFull bool) {
		if stageLen == 0 {
			if wake && unnotified {
				unnotified = false
				body.notifyReaders()
			}
			return 0, false
		}
		want := stageLen
		got, isFull := body.produceWithWake(stage[:want], wake)
		stageLen = 0
		if got > 0 {
			if wake {
				unnotified = false
			} else {
				unnotified = true
			}
		} else if wake && unnotified {
			unnotified = false
			body.notifyReaders()
		}
		return want - got, isFull
	}

	for !d.done && d.err == nil {
		// Contiguous fast pass: while complete small chunks sit inside the
		// current PeekChunk, walk them with a local slice offset, coalesce
		// decoded bytes into stage, and issue one Discard per contiguous span.
		if d.state == chunkSize || (d.state == chunkData && d.left > 0) || d.state == chunkCRLF {
			chunk := conn.PeekChunk()
			if len(chunk) > 0 {
				body.mu.Lock()
				room := streamWindow - body.unread - stageLen
				if room <= 0 && (d.state == chunkData && d.left > 0) {
					body.pausing = true
					body.mu.Unlock()
					_, _ = pushStaged(true)
					full = true
					return
				}
				body.mu.Unlock()

				off := 0
				madeProgress := false
				fastStop := false
				for off < len(chunk) {
					switch d.state {
					case chunkSize:
						if n1 := int(min(int64((len(chunk)-off)/6), int64(room), int64(chunkStageSize-stageLen), (maxOverhead-d.overhead)/5, d.max-d.total)); n1 > 0 {
							const (
								mask1ByteChunk = uint64(0x0000ffff00ffffff)
								want1ByteChunk = uint64('1') | uint64('\r')<<8 | uint64('\n')<<16 | uint64('\r')<<32 | uint64('\n')<<40
							)
							i := 0
							// Check 8-byte windows for "1\r\nX\r\n" in one masked 64-bit load.
							for ; i < n1 && off+i*6+8 <= len(chunk); i++ {
								w := binary.LittleEndian.Uint64(chunk[off+i*6:])
								if w&mask1ByteChunk != want1ByteChunk {
									break
								}
								stage[stageLen+i] = byte(w >> 24)
							}
							for ; i < n1; i++ {
								p := chunk[off+i*6:]
								if p[0] != '1' || p[1] != '\r' || p[2] != '\n' || p[4] != '\r' || p[5] != '\n' {
									break
								}
								stage[stageLen+i] = p[3]
							}
							if i > 0 {
								stageLen += i
								room -= i
								off += i * 6
								d.total += int64(i)
								d.overhead += int64(i) * 5
								madeProgress = true
							}
						}
						for off+6 <= len(chunk) {
							c := chunk[off]
							var sz int
							switch {
							case c >= '1' && c <= '9':
								sz = int(c - '0')
							case c >= 'a' && c <= 'f':
								sz = int(c-'a') + 10
							case c >= 'A' && c <= 'F':
								sz = int(c-'A') + 10
							}
							if sz == 0 || chunk[off+1] != '\r' || chunk[off+2] != '\n' {
								break
							}
							wireLen := 5 + sz
							if off+wireLen > len(chunk) || room < sz || stageLen+sz > chunkStageSize {
								break
							}
							if chunk[off+3+sz] != '\r' || chunk[off+4+sz] != '\n' {
								break
							}
							if d.overhead+5 > maxOverhead || int64(sz) > d.max-d.total {
								break
							}
							if sz == 1 {
								stage[stageLen] = chunk[off+3]
							} else {
								copy(stage[stageLen:], chunk[off+3:off+3+sz])
							}
							stageLen += sz
							room -= sz
							off += wireLen
							d.total += int64(sz)
							d.overhead += 5
							madeProgress = true
						}
						if stageLen+16 > chunkStageSize || off >= len(chunk) {
							fastStop = true
							break
						}
						rem := chunk[off:]
						win := rem[:min(len(rem), maxChunkLine+2)]
						lf := bytes.IndexByte(win, '\n')
						if lf < 0 {
							fastStop = true
							break
						}
						if lf == 0 || win[lf-1] != '\r' {
							d.err = ErrChunked
							fastStop = true
							break
						}
						raw := win[:lf-1]
						name := raw
						extValid := true
						if ext := bytes.IndexByte(name, ';'); ext >= 0 {
							extValid = validChunkExt(raw[ext:])
							name = trimTrailingBWS(name[:ext])
						}
						size, valid := parseHex(name)
						lineWire := lf + 1
						off += lineWire
						madeProgress = true
						if !extValid || !valid {
							d.err = ErrChunked
							fastStop = true
							break
						}
						d.overhead += int64(lineWire)
						if d.overhead > maxOverhead {
							d.err = ErrBodyTooLarge
							fastStop = true
							break
						}
						if size == 0 {
							d.state = chunkTrailer
							fastStop = true
							break
						}
						if size > d.max-d.total {
							d.err = ErrBodyTooLarge
							fastStop = true
							break
						}
						d.left, d.state = size, chunkData

					case chunkData:
						if d.left == 0 {
							d.state = chunkCRLF
							continue
						}
						if room <= 0 {
							fastStop = true
							break
						}
						avail := len(chunk) - off
						take := int(min(int64(avail), d.left, int64(room)))
						if take >= chunkStageSize && stageLen == 0 {
							// Large payload slice: flush current offset and hand
							// directly to streamBody without an extra stage copy.
							fastStop = true
							break
						}
						if take > chunkStageSize-stageLen {
							take = chunkStageSize - stageLen
						}
						copy(stage[stageLen:], chunk[off:off+take])
						stageLen += take
						room -= take
						off += take
						d.left -= int64(take)
						d.total += int64(take)
						madeProgress = true
						if d.left == 0 {
							d.state = chunkCRLF
						}
						if stageLen == chunkStageSize {
							fastStop = true
							break
						}

					case chunkCRLF:
						rem := chunk[off:]
						if len(rem) < 2 {
							fastStop = true
							break
						}
						if rem[0] != '\r' || rem[1] != '\n' {
							d.err = ErrChunked
							fastStop = true
							break
						}
						off += 2
						madeProgress = true
						d.overhead += 2
						if d.overhead > maxOverhead {
							d.err = ErrBodyTooLarge
							fastStop = true
							break
						}
						d.state = chunkSize
					}
					if fastStop {
						break
					}
				}
				if off > 0 {
					_, _ = conn.Discard(off)
					if madeProgress {
						progressed = true
					}
				}
				// Always flush staged payload before inspecting the next chunk or
				// yielding: otherwise stageLen < chunkStageSize remains trapped on
				// the turn's stack when PeekChunk() empties, stalling the handler.
				if stageLen > 0 {
					wakeNow := d.err != nil || conn.InboundBuffered() == 0
					if _, isFull := pushStaged(wakeNow); isFull {
						if !wakeNow && unnotified {
							unnotified = false
							body.notifyReaders()
						}
						full = true
						return
					}
				}
				if d.err != nil {
					if unnotified {
						unnotified = false
						body.notifyReaders()
					}
					return
				}
				if off > 0 {
					continue
				}
			}
		}

		switch d.state {
		case chunkSize:
			if _, isFull := pushStaged(false); isFull {
				if unnotified {
					unnotified = false
					body.notifyReaders()
				}
				full = true
				return
			}
			raw, ok, err := d.line(conn, maxChunkLine, ErrChunked)
			if err != nil {
				d.err = err
				_, _ = pushStaged(true)
				return
			}
			if !ok {
				_, _ = pushStaged(true)
				return
			}
			name := raw
			extValid := true
			if ext := bytes.IndexByte(name, ';'); ext >= 0 {
				extValid = validChunkExt(raw[ext:])
				name = trimTrailingBWS(name[:ext])
			}
			size, valid := parseHex(name)
			lineWire := len(raw) + 2
			_, _ = conn.Discard(lineWire)
			progressed = true
			if !extValid || !valid {
				d.err = ErrChunked
				_, _ = pushStaged(true)
				return
			}
			d.overhead += int64(lineWire)
			if d.overhead > maxOverhead {
				d.err = ErrBodyTooLarge
				_, _ = pushStaged(true)
				return
			}
			if size == 0 {
				d.state = chunkTrailer
				continue
			}
			if size > d.max-d.total {
				d.err = ErrBodyTooLarge
				_, _ = pushStaged(true)
				return
			}
			d.left, d.state = size, chunkData

		case chunkData:
			if _, isFull := pushStaged(false); isFull {
				if unnotified {
					unnotified = false
					body.notifyReaders()
				}
				full = true
				return
			}
			if d.left == 0 {
				d.state = chunkCRLF
				continue
			}
			chunk := conn.PeekChunk()
			if len(chunk) == 0 {
				_, _ = pushStaged(true)
				return
			}
			n := min(int64(len(chunk)), d.left)
			got, isFull := body.produceNoWake(chunk[:n])
			if got > 0 {
				_, _ = conn.Discard(got)
				d.left -= int64(got)
				d.total += int64(got)
				progressed = true
				unnotified = true
			}
			if isFull {
				_, _ = pushStaged(true)
				full = true
				return
			}

		case chunkCRLF:
			chunk := conn.PeekChunk()
			if len(chunk) < 2 {
				if conn.InboundBuffered() < 2 {
					_, _ = pushStaged(true)
					return
				}
				_ = conn.ReserveInbound(2)
				chunk = conn.PeekChunk()
				if len(chunk) < 2 {
					_, _ = pushStaged(true)
					return
				}
			}
			if chunk[0] != '\r' || chunk[1] != '\n' {
				_, _ = pushStaged(true)
				d.err = ErrChunked
				return
			}
			_, _ = conn.Discard(2)
			progressed = true
			d.overhead += 2
			if d.overhead > maxOverhead {
				_, _ = pushStaged(true)
				d.err = ErrBodyTooLarge
				return
			}
			d.state = chunkSize

		case chunkTrailer:
			if _, isFull := pushStaged(false); isFull {
				if unnotified {
					unnotified = false
					body.notifyReaders()
				}
				full = true
				return
			}
			raw, ok, err := d.line(conn, d.maxTrail, ErrHeaderTooLarge)
			if err != nil {
				d.err = err
				_, _ = pushStaged(true)
				return
			}
			if !ok {
				_, _ = pushStaged(true)
				return
			}
			d.trailN += len(raw) + 2
			if d.trailN > d.maxTrail {
				d.err = ErrHeaderTooLarge
				_, _ = pushStaged(true)
				return
			}
			if len(raw) == 0 {
				_, _ = conn.Discard(2)
				progressed = true
				d.done = true
				_, _ = pushStaged(true)
				return
			}
			if err := checkTrailerLine(raw); err != nil {
				d.err = err
				_, _ = pushStaged(true)
				return
			}
			d.trailCount++
			if d.maxTrailCount > 0 && d.trailCount > d.maxTrailCount {
				d.err = ErrTooManyHeaders
				_, _ = pushStaged(true)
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
	_, _ = pushStaged(true)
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
	if len(src) > 64 && bytes.IndexByte(src, '0') < 0 {
		return nil, 0, false
	}
	maxOverhead := maxChunkOverhead(maxBody)
	var overhead int64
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
		overhead += int64(i + 2)
		if overhead > maxOverhead {
			return nil, 0, false
		}
		if size == 0 {
			if off+2 <= len(src) && src[off] == '\r' && src[off+1] == '\n' {
				return out, off + 2, true
			}
			return nil, 0, false
		}
		overhead += 2
		if overhead > maxOverhead || size > maxBody-int64(len(out)) || int64(len(out))+size > streamWindow {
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
