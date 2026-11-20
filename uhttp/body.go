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

// bodyReader streams a request body from the connection's inbound buffer. The
// P0 server waits until the whole body is inbound (bounded by MaxBodyBytes)
// before dispatch, so reads never block the turn; unbounded streaming via
// splice/async is a later phase.
type bodyReader struct {
	conn      uio.Conn
	remaining int64 // content-length bytes left
	chunked   bool
	cstate    chunkState
	chunkLeft int64
	done      bool
	trailer   *Header
	total     int64
	maxBody   int64
}

func (b *bodyReader) Read(p []byte) (int, error) {
	if b.done {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	if b.chunked {
		return b.readChunked(p)
	}
	return b.readFixed(p)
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
func (b *bodyReader) consumeTrailers() error {
	for {
		chunk := b.conn.PeekChunk()
		i := bytes.Index(chunk, crlf)
		if i < 0 {
			return ErrChunked
		}
		line := chunk[:i]
		_, _ = b.conn.Discard(i + 2)
		if len(line) == 0 {
			return nil
		}
		if err := checkTrailerLine(line); err != nil {
			return err
		}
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

// validChunkedTrailers reports whether the trailer section of a complete chunked
// body (buf) passes checkTrailerLine, so a malformed or forbidden trailer is
// refused with 400 before the handler runs rather than mid-body.
func validChunkedTrailers(buf []byte) bool {
	off := 0
	for {
		i := bytes.Index(buf[off:], crlf)
		if i < 0 {
			return false
		}
		line := buf[off : off+i]
		if ext := bytes.IndexByte(line, ';'); ext >= 0 {
			line = line[:ext]
		}
		size, ok := parseHex(line)
		if !ok {
			return false
		}
		off += i + 2
		if size == 0 {
			break
		}
		if int64(len(buf)-off) < size+2 {
			return false
		}
		off += int(size) + 2
	}
	for {
		j := bytes.Index(buf[off:], crlf)
		if j < 0 {
			return false
		}
		line := buf[off : off+j]
		off += j + 2
		if len(line) == 0 {
			return true
		}
		if checkTrailerLine(line) != nil {
			return false
		}
	}
}

// chunkedComplete scans buf (the inbound chunked body) for the terminating
// 0-chunk + trailers + final CRLF, returning the total encoded byte length.
// ok is false while the body is incomplete. It does not mutate buf.
func chunkedComplete(buf []byte) (int, bool) {
	off := 0
	for {
		i := bytes.Index(buf[off:], crlf)
		if i < 0 {
			return 0, false
		}
		line := buf[off : off+i]
		if ext := bytes.IndexByte(line, ';'); ext >= 0 {
			line = line[:ext]
		}
		size, ok := parseHex(line)
		if !ok {
			return 0, false
		}
		off += i + 2
		if size == 0 {
			for {
				j := bytes.Index(buf[off:], crlf)
				if j < 0 {
					return 0, false
				}
				off += j + 2
				if j == 0 {
					return off, true
				}
			}
		}
		if int64(len(buf)-off) < size+2 {
			return 0, false
		}
		// The chunk data must be followed by CRLF (RFC 9112 §7.1); a malformed
		// terminator is not a complete chunk.
		if buf[off+int(size)] != '\r' || buf[off+int(size)+1] != '\n' {
			return 0, false
		}
		off += int(size) + 2
	}
}
