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

import "bytes"

// parseHex parses a chunk-size token (1*HEXDIG with optional trailing BWS
// before chunk-ext, RFC 9112 §7.1) without allocation. Leading whitespace is
// rejected; ok is false on empty input, a non-hex digit, or overflow.
func parseHex(b []byte) (int64, bool) {
	for len(b) > 0 && (b[len(b)-1] == ' ' || b[len(b)-1] == '\t') {
		b = b[:len(b)-1]
	}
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

// maxChunkLine bounds a chunk-size line, extensions included, as net/http's
// chunked reader does.
const maxChunkLine = 4096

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

// forbiddenTrailer reports a field that must not be sent as a trailer
// (RFC 9110 §6.5.1, RFC 9112 §7.1.2, matching net/http ValidTrailerHeader).
func forbiddenTrailer(key []byte) bool {
	if len(key) >= 3 && (key[0] == 'I' || key[0] == 'i') && (key[1] == 'f' || key[1] == 'F') && key[2] == '-' {
		return true
	}
	switch {
	case equalFold(key, "Content-Length"), equalFold(key, "Transfer-Encoding"),
		equalFold(key, "Content-Encoding"), equalFold(key, "Content-Range"),
		equalFold(key, "Content-Type"), equalFold(key, "Proxy-Connection"),
		equalFold(key, "Realm"),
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
