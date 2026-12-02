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

package uhttp

import (
	"bytes"
	"io"

	"github.com/urpc/uio"
)

// parseHex parses a chunk-size token (hex, optional surrounding OWS) without
// allocation. ok is false on empty input, a non-hex digit, or overflow.
func parseHex(b []byte) (int64, bool) {
	b = trimOWS(b)
	if len(b) == 0 {
		return 0, false
	}
	var n int64
	for _, c := range b {
		var d int64
		switch {
		case c >= '0' && c <= '9':
			d = int64(c - '0')
		case c >= 'a' && c <= 'f':
			d = int64(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = int64(c-'A') + 10
		default:
			return 0, false
		}
		if n > (1<<62)/16 {
			return 0, false
		}
		n = n*16 + d
	}
	return n, true
}

type chunkState int

const (
	chunkSize    chunkState = iota // expect a chunk-size line
	chunkData                      // delivering chunk data
	chunkCRLF                      // expect the CRLF after chunk data
	chunkTrailer                   // expect trailers + final CRLF after 0 chunk
)

// bodyReader streams a request body from the connection's inbound buffer to a
// handler on the turn. The body is inbound whole before dispatch (bounded by
// MaxBodyBytes), so reads never block the turn; an async handler reads a
// streamBody instead.
type bodyReader struct {
	conn       uio.Conn
	inline     []byte // zero-copy body slice when head+body arrived in one inbound chunk
	inlineMode bool   // true when reading from inline rather than conn
	remaining  int64  // content-length bytes left
	chunked    bool
	cstate     chunkState
	chunkLeft  int64
	done       bool
	trailer    *Header
	// trailerBuf is the connection's own storage for the trailer fields,
	// reused across requests; see consumeTrailers.
	trailerBuf *[]byte
	total      int64
	maxBody    int64
}

func (b *bodyReader) Read(p []byte) (int, error) {
	if b.done {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	if b.inlineMode {
		if len(b.inline) == 0 {
			b.done = true
			return 0, io.EOF
		}
		n := copy(p, b.inline)
		b.inline = b.inline[n:]
		b.total += int64(n)
		if len(b.inline) == 0 {
			b.done = true
		}
		return n, nil
	}
	if b.chunked {
		return b.readChunked(p)
	}
	return b.readFixed(p)
}

// WriteTo streams the remaining body straight from the connection's inbound
// chunks into dst without an intermediate copy buffer, so io.Copy / SpliceTo /
// ReceiveFile on the sync path avoid allocating or copying through a 32 KiB
// staging slice.
func (b *bodyReader) WriteTo(dst io.Writer) (int64, error) {
	if b.done {
		return 0, nil
	}
	if b.inlineMode {
		if len(b.inline) == 0 {
			b.done = true
			return 0, nil
		}
		nw, err := dst.Write(b.inline)
		if nw > len(b.inline) {
			nw = len(b.inline)
		}
		b.inline = b.inline[nw:]
		b.total += int64(nw)
		if len(b.inline) == 0 {
			b.done = true
		}
		if err != nil {
			return int64(nw), err
		}
		if len(b.inline) > 0 {
			return int64(nw), io.ErrShortWrite
		}
		return int64(nw), nil
	}
	if b.chunked {
		return b.writeToChunked(dst)
	}
	return b.writeToFixed(dst)
}

var _ io.WriterTo = (*bodyReader)(nil)

func (b *bodyReader) writeToFixed(dst io.Writer) (int64, error) {
	var written int64
	for b.remaining > 0 {
		chunk := b.conn.PeekChunk()
		if len(chunk) == 0 {
			return written, nil
		}
		n := len(chunk)
		if int64(n) > b.remaining {
			n = int(b.remaining)
		}
		nw, err := dst.Write(chunk[:n])
		if nw > 0 {
			if nw > n {
				nw = n
			}
			_, _ = b.conn.Discard(nw)
			b.remaining -= int64(nw)
			b.total += int64(nw)
			written += int64(nw)
		}
		if err != nil {
			return written, err
		}
		if nw < n {
			return written, io.ErrShortWrite
		}
	}
	b.done = true
	return written, nil
}

func (b *bodyReader) writeToChunked(dst io.Writer) (int64, error) {
	var written int64
	for {
		switch b.cstate {
		case chunkData:
			if b.chunkLeft == 0 {
				b.cstate = chunkCRLF
				continue
			}
			chunk := b.conn.PeekChunk()
			if len(chunk) == 0 {
				return written, nil
			}
			n := len(chunk)
			if int64(n) > b.chunkLeft {
				n = int(b.chunkLeft)
			}
			if b.total+int64(n) > b.maxBody {
				return written, ErrBodyTooLarge
			}
			nw, err := dst.Write(chunk[:n])
			if nw > 0 {
				if nw > n {
					nw = n
				}
				_, _ = b.conn.Discard(nw)
				b.chunkLeft -= int64(nw)
				b.total += int64(nw)
				written += int64(nw)
			}
			if err != nil {
				return written, err
			}
			if nw < n {
				return written, io.ErrShortWrite
			}

		case chunkCRLF:
			chunk := b.conn.PeekChunk()
			if len(chunk) < 2 {
				return written, nil
			}
			if chunk[0] != '\r' || chunk[1] != '\n' {
				return written, ErrChunked
			}
			_, _ = b.conn.Discard(2)
			b.cstate = chunkSize

		case chunkSize:
			chunk := b.conn.PeekChunk()
			i := bytes.Index(chunk, crlf)
			if i < 0 {
				return written, nil
			}
			line := chunk[:i]
			if ext := bytes.IndexByte(line, ';'); ext >= 0 {
				line = line[:ext]
			}
			size, ok := parseHex(line)
			if !ok {
				return written, ErrChunked
			}
			_, _ = b.conn.Discard(i + 2)
			if size == 0 {
				b.cstate = chunkTrailer
				continue
			}
			b.chunkLeft = size
			b.cstate = chunkData

		case chunkTrailer:
			if err := b.consumeTrailers(); err != nil {
				return written, err
			}
			b.done = true
			return written, nil
		}
	}
}

func (b *bodyReader) readFixed(p []byte) (int, error) {
	if b.remaining == 0 {
		b.done = true
		return 0, io.EOF
	}
	chunk := b.conn.PeekChunk()
	if len(chunk) == 0 {
		return 0, io.EOF // body should be fully inbound (P0)
	}
	n := len(p)
	if int64(n) > b.remaining {
		n = int(b.remaining)
	}
	if n > len(chunk) {
		n = len(chunk)
	}
	copy(p, chunk[:n])
	_, _ = b.conn.Discard(n)
	b.remaining -= int64(n)
	b.total += int64(n)
	if b.remaining == 0 {
		b.done = true
	}
	return n, nil
}

func (b *bodyReader) readChunked(p []byte) (int, error) {
	for {
		switch b.cstate {
		case chunkData:
			if b.chunkLeft == 0 {
				b.cstate = chunkCRLF
				continue
			}
			chunk := b.conn.PeekChunk()
			if len(chunk) == 0 {
				return 0, io.EOF
			}
			n := len(p)
			if int64(n) > b.chunkLeft {
				n = int(b.chunkLeft)
			}
			if n > len(chunk) {
				n = len(chunk)
			}
			copy(p, chunk[:n])
			_, _ = b.conn.Discard(n)
			b.chunkLeft -= int64(n)
			b.total += int64(n)
			if b.total > b.maxBody {
				return 0, ErrBodyTooLarge
			}
			return n, nil

		case chunkCRLF:
			chunk := b.conn.PeekChunk()
			if len(chunk) < 2 {
				return 0, io.EOF
			}
			if chunk[0] != '\r' || chunk[1] != '\n' {
				return 0, ErrChunked
			}
			_, _ = b.conn.Discard(2)
			b.cstate = chunkSize
			continue

		case chunkSize:
			chunk := b.conn.PeekChunk()
			i := bytes.Index(chunk, crlf)
			if i < 0 {
				return 0, io.EOF
			}
			line := chunk[:i]
			if ext := bytes.IndexByte(line, ';'); ext >= 0 {
				line = line[:ext]
			}
			size, ok := parseHex(line)
			if !ok {
				return 0, ErrChunked
			}
			_, _ = b.conn.Discard(i + 2)
			if size == 0 {
				b.cstate = chunkTrailer
				continue
			}
			b.chunkLeft = size
			b.cstate = chunkData
			continue

		case chunkTrailer:
			if err := b.consumeTrailers(); err != nil {
				return 0, err
			}
			b.done = true
			return 0, io.EOF
		}
	}
}

// consumeTrailers reads trailer fields after the 0 chunk until the final CRLF.
// Each field is copied into the connection's own buffer before its bytes are
// consumed: a body that arrived over several reads sits in a pooled block, and
// the last Discard hands that block back to the pool while the handler may still
// read the Trailer. A grown buffer leaves earlier fields on the old array,
// which they keep alive.
func (b *bodyReader) consumeTrailers() error {
	owned := (*b.trailerBuf)[:0]
	defer func() { *b.trailerBuf = owned }()
	for {
		chunk := b.conn.PeekChunk()
		i := bytes.Index(chunk, crlf)
		if i < 0 {
			return ErrChunked
		}
		if i == 0 {
			_, _ = b.conn.Discard(2)
			return nil
		}
		if err := checkTrailerLine(chunk[:i]); err != nil {
			return err
		}
		start := len(owned)
		owned = append(owned, chunk[:i]...)
		_, _ = b.conn.Discard(i + 2)
		line := owned[start:]
		colon := bytes.IndexByte(line, ':')
		if b.trailer != nil {
			b.trailer.addParsed(line[:colon], trimOWS(line[colon+1:]))
		}
	}
}

// checkTrailerLine validates one trailer field with the head parser's smuggling
// defenses (obs-fold, whitespace-before-colon, token name, control-free value)
// and rejects framing/hop-by-hop fields that must never appear in a trailer
// (RFC 9112 §7.1.2, RFC 9110 §6.5.1): a forwarding handler or proxy that trusts
// them would re-frame the message.
func checkTrailerLine(line []byte) error {
	if len(line) > 0 && (line[0] == ' ' || line[0] == '\t') {
		return ErrSmuggling // obs-fold
	}
	colon := bytes.IndexByte(line, ':')
	if colon <= 0 {
		return ErrBadRequest
	}
	key := line[:colon]
	if key[len(key)-1] == ' ' || key[len(key)-1] == '\t' {
		return ErrSmuggling
	}
	if !validToken(key) || forbiddenTrailer(key) {
		return ErrSmuggling
	}
	if !validHeaderValue(trimOWS(line[colon+1:])) {
		return ErrBadRequest
	}
	return nil
}

// forbiddenTrailer reports a field that must not be sent as a trailer.
func forbiddenTrailer(key []byte) bool {
	switch {
	case equalFold(key, "Content-Length"), equalFold(key, "Transfer-Encoding"),
		equalFold(key, "Host"), equalFold(key, "Connection"),
		equalFold(key, "Trailer"), equalFold(key, "TE"),
		equalFold(key, "Upgrade"), equalFold(key, "Expect"),
		equalFold(key, "Keep-Alive"), equalFold(key, "Max-Forwards"),
		equalFold(key, "Authorization"), equalFold(key, "Cookie"),
		equalFold(key, "Set-Cookie"), equalFold(key, "Cache-Control"),
		equalFold(key, "Pragma"), equalFold(key, "Range"),
		equalFold(key, "WWW-Authenticate"), equalFold(key, "Proxy-Authenticate"),
		equalFold(key, "Proxy-Authorization"), equalFold(key, "Date"),
		equalFold(key, "Server"), equalFold(key, "Via"), equalFold(key, "Warning"):
		return true
	}
	return false
}

// validTrailerSection reports whether every field of a complete trailer
// section, through its final empty line, passes checkTrailerLine, so a
// malformed or forbidden trailer is refused with 400 before the handler runs
// rather than mid-body.
func validTrailerSection(sec []byte) bool {
	for {
		j := bytes.Index(sec, crlf)
		if j < 0 {
			return false
		}
		if j == 0 {
			return true
		}
		if checkTrailerLine(sec[:j]) != nil {
			return false
		}
		sec = sec[j+2:]
	}
}

// trySingleChunkNoTrailer checks whether buf starts with a complete, valid
// zero-trailer chunked body consisting of either a lone 0-chunk or a single
// data chunk followed by "0\r\n\r\n", within maxBody bytes. When ok is true,
// payload aliases the unframed data inside buf and consumed is the total framed
// byte length. Anything else (multi-chunk, trailers, incomplete, malformed, or
// oversize) returns ok=false so the caller falls back to the general stateBody
// scanner with identical error/timeout semantics.
func trySingleChunkNoTrailer(buf []byte, maxBody int64) (payload []byte, consumed int, ok bool) {
	i := bytes.IndexByte(buf, '\n')
	if i <= 0 || buf[i-1] != '\r' || i-1 > maxChunkLine {
		return nil, 0, false
	}
	line := buf[:i-1]
	if ext := bytes.IndexByte(line, ';'); ext >= 0 {
		line = line[:ext]
	}
	size, valid := parseHex(line)
	if !valid || size > maxBody {
		return nil, 0, false
	}
	dataStart := i + 1
	if size == 0 {
		if len(buf) >= dataStart+2 && buf[dataStart] == '\r' && buf[dataStart+1] == '\n' {
			return nil, dataStart + 2, true
		}
		return nil, 0, false
	}
	dataEnd := dataStart + int(size)
	if dataEnd+7 > len(buf) {
		return nil, 0, false
	}
	if buf[dataEnd] == '\r' && buf[dataEnd+1] == '\n' &&
		buf[dataEnd+2] == '0' && buf[dataEnd+3] == '\r' && buf[dataEnd+4] == '\n' &&
		buf[dataEnd+5] == '\r' && buf[dataEnd+6] == '\n' {
		return buf[dataStart:dataEnd], dataEnd + 7, true
	}
	return nil, 0, false
}

// maxChunkLine bounds a chunk-size line, extensions included, as net/http's
// chunked reader does: a walk resumes at the start of an incomplete line, so an
// unbounded one would be searched again on every arrival.
const maxChunkLine = 4096

// chunkScan tells when a chunked request body has fully arrived. It walks the
// body as it comes and resumes where the last walk stopped: the buffer only
// grows at its end, so a body of many small chunks is walked once rather than
// once per arrival. Rescanning from the start made 1.3 million one-byte chunks
// — 7.4 MiB, under the default MaxBodyBytes — cost the connection's turn
// half a minute.
type chunkScan struct {
	off      int // first byte not yet walked: a chunk-size line, or a trailer line once trailers is set
	trailers int // start of the trailer section once the last chunk was walked; 0 until then
}

// advance walks buf, the chunked body received so far, from where the last walk
// stopped. done reports the last chunk and the trailer section's final CRLF both
// in, and end the body's length. Malformed framing never completes, so the body
// timeout ends the request as it does a slow body; a line past its bound fails
// at once: ErrChunked for a chunk-size line longer than maxChunkLine,
// ErrHeaderTooLarge for a trailer section longer than maxTrailer.
func (s *chunkScan) advance(buf []byte, maxTrailer int) (end int, done bool, err error) {
	off := s.off
	defer func() { s.off = off }()
	for s.trailers == 0 {
		i := bytes.Index(buf[off:], crlf)
		if i < 0 {
			// The line so far, less a final CR, is already too long.
			if len(buf)-off > maxChunkLine+1 {
				return 0, false, ErrChunked
			}
			return 0, false, nil
		}
		if i > maxChunkLine {
			return 0, false, ErrChunked
		}
		line := buf[off : off+i]
		if ext := bytes.IndexByte(line, ';'); ext >= 0 {
			line = line[:ext]
		}
		size, ok := parseHex(line)
		if !ok {
			return 0, false, nil
		}
		data := off + i + 2
		if size == 0 {
			off = data
			s.trailers = data
			break
		}
		if int64(len(buf)-data) < size+2 {
			return 0, false, nil
		}
		// The chunk data must be followed by CRLF (RFC 9112 §7.1); a malformed
		// terminator is not a complete chunk.
		if buf[data+int(size)] != '\r' || buf[data+int(size)+1] != '\n' {
			return 0, false, nil
		}
		off = data + int(size) + 2
	}
	for {
		j := bytes.Index(buf[off:], crlf)
		if j < 0 {
			if len(buf)-s.trailers > maxTrailer {
				return 0, false, ErrHeaderTooLarge
			}
			return 0, false, nil
		}
		off += j + 2
		if off-s.trailers > maxTrailer {
			return 0, false, ErrHeaderTooLarge
		}
		if j == 0 {
			return off, true, nil
		}
	}
}
