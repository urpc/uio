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
)

// limits bounds the head section to defend against abuse.
type limits struct {
	maxHeaderBytes int // total head size (request line + headers)
	maxHeaderCount int // number of header fields
	maxURILen      int // request-target length
}

// parseHead parses a complete head section (request line + headers, ending in
// CRLFCRLF) into req. Header keys/values and URI alias head. It returns a
// protocol error on malformed or ambiguous input (the connection must close).
func parseHead(head []byte, req *Request, lim limits) error {
	// Request line ends at the first CRLF.
	i := bytes.Index(head, crlf)
	if i < 0 {
		return ErrBadRequest
	}
	if err := parseRequestLine(head[:i], req, lim); err != nil {
		return err
	}
	rest := head[i+2:]

	req.Header.reset()
	count := 0
	for {
		// An empty line terminates the head.
		if len(rest) >= 2 && rest[0] == '\r' && rest[1] == '\n' {
			break
		}
		j := bytes.Index(rest, crlf)
		if j < 0 {
			return ErrBadRequest // head must be complete (ends CRLFCRLF)
		}
		line := rest[:j]
		rest = rest[j+2:]

		// obs-fold (continuation line starting with SP/HTAB) is obsolete and a
		// smuggling vector: reject (RFC 9112 §5.2).
		if len(line) > 0 && (line[0] == ' ' || line[0] == '\t') {
			return ErrSmuggling
		}
		colon := bytes.IndexByte(line, ':')
		if colon <= 0 {
			return ErrBadRequest
		}
		key := line[:colon]
		// No whitespace allowed between field-name and colon (smuggling).
		if key[len(key)-1] == ' ' || key[len(key)-1] == '\t' {
			return ErrSmuggling
		}
		if !validToken(key) {
			return ErrBadRequest
		}
		value := trimOWS(line[colon+1:])
		if !validHeaderValue(value) {
			return ErrBadRequest
		}
		count++
		if count > lim.maxHeaderCount {
			return ErrTooManyHeaders
		}
		req.Header.addParsed(key, value)
	}

	return determineFraming(req)
}

func parseRequestLine(line []byte, req *Request, lim limits) error {
	// METHOD SP TARGET SP VERSION
	sp1 := bytes.IndexByte(line, ' ')
	if sp1 <= 0 {
		return ErrBadRequest
	}
	method := line[:sp1]
	if !validToken(method) {
		return ErrBadRequest
	}
	rest := line[sp1+1:]
	sp2 := bytes.LastIndexByte(rest, ' ')
	if sp2 <= 0 {
		return ErrBadRequest
	}
	target := rest[:sp2]
	version := rest[sp2+1:]
	if len(target) == 0 || len(target) > lim.maxURILen {
		return ErrURITooLong
	}
	if !validTarget(target) {
		return ErrBadRequest
	}
	switch {
	case bytes.Equal(version, []byte("HTTP/1.1")):
		req.ProtoMajor, req.ProtoMinor = 1, 1
	case bytes.Equal(version, []byte("HTTP/1.0")):
		req.ProtoMajor, req.ProtoMinor = 1, 0
	default:
		return ErrBadRequest
	}
	req.Method = canonicalMethod(method)
	req.URI = parseURI(target, req.Method)
	return nil
}

// determineFraming resolves Content-Length / Transfer-Encoding and rejects
// ambiguous framing (request smuggling, RFC 9112 §6.1).
func determineFraming(req *Request) error {
	te, hasTE := req.Header.Lookup("Transfer-Encoding")
	cl, hasCL := req.Header.Lookup("Content-Length")

	if hasTE {
		// CL + TE together is ambiguous: reject rather than guess.
		if hasCL {
			return ErrSmuggling
		}
		// Multiple Transfer-Encoding fields frame ambiguously against a
		// front-end that combines them (RFC 9112 §6.3): reject. A valid request
		// carries a single Transfer-Encoding field.
		teCount := 0
		for i := range req.Header.kv {
			if equalFoldStr(req.Header.kv[i].key, "Transfer-Encoding") {
				teCount++
			}
		}
		if teCount > 1 {
			return ErrSmuggling
		}
		// chunked must be the final coding (RFC 9112 §6.3).
		last := te
		if k := bytes.LastIndexByte(te, ','); k >= 0 {
			last = trimOWS(te[k+1:])
		}
		if !equalFold(last, "chunked") {
			// chunked present but not final → 400 (ambiguous framing);
			// chunked absent → 501 (unsupported transfer coding).
			if containsToken(te, "chunked") {
				return ErrBadRequest
			}
			return ErrUnsupported
		}
		// A coding before chunked we do not understand (e.g. gzip) → 501.
		if bytes.IndexByte(te, ',') >= 0 {
			return ErrUnsupported
		}
		req.Chunked = true
		req.ContentLength = -1
	} else if hasCL {
		// Multiple Content-Length values (comma list or repeated fields) must
		// all agree, else smuggling.
		n, err := parseContentLength(cl)
		if err != nil {
			return err
		}
		for i := range req.Header.kv {
			if equalFoldStr(req.Header.kv[i].key, "Content-Length") {
				m, err := parseContentLength(s2b(req.Header.kv[i].value))
				if err != nil || m != n {
					return ErrSmuggling
				}
			}
		}
		req.ContentLength = n
	} else {
		// A request without framing has no body (RFC 9112 §6.3).
		req.ContentLength = 0
	}

	// Host validation (RFC 9112 §3.2): an HTTP/1.1 request must carry exactly
	// one Host field; missing or repeated Host is a 400 (also a Host-header
	// attack surface).
	if req.ProtoMinor == 1 {
		hostCount := 0
		var hostVal string
		for i := range req.Header.kv {
			if equalFoldStr(req.Header.kv[i].key, "Host") {
				hostCount++
				hostVal = req.Header.kv[i].value
			}
		}
		// Exactly one Host, and a non-empty value (RFC 9112 §3.2).
		if hostCount != 1 || len(trimOWS(s2b(hostVal))) == 0 {
			return ErrBadRequest
		}
	}

	// Expect (RFC 9110 §10.1.1): only 100-continue is understood; any other
	// expectation is refused with 417. HTTP/1.0 MUST ignore the expectation
	// (and must not receive a 1xx), so it is skipped entirely for 1.0.
	if req.ProtoMinor == 1 {
		if v, ok := req.Header.Lookup("Expect"); ok {
			if equalFold(trimOWS(v), "100-continue") {
				req.ExpectContinue = true
			} else {
				return ErrExpectationFailed
			}
		}
	}
	req.Close = connectionClose(req)
	// Upgrade (RFC 9110 §7.8): Connection: upgrade plus an Upgrade protocol.
	if conn, ok := req.Header.Lookup("Connection"); ok {
		req.Upgrade = containsToken(conn, "upgrade")
	}
	if up, ok := req.Header.Lookup("Upgrade"); ok {
		if k := bytes.IndexByte(up, ','); k >= 0 {
			up = up[:k]
		}
		req.UpgradeProtocol = string(trimOWS(up))
	}
	return nil
}

// parseContentLength parses a possibly comma-separated Content-Length whose
// members must all be identical non-negative integers. Zero-allocation.
func parseContentLength(b []byte) (int64, error) {
	b = trimOWS(b)
	var want int64 = -1
	for len(b) > 0 {
		// One comma-separated member.
		member := b
		if k := bytes.IndexByte(b, ','); k >= 0 {
			member = b[:k]
			b = b[k+1:]
		} else {
			b = nil
		}
		member = trimOWS(member)
		if len(member) == 0 {
			return 0, ErrBadRequest
		}
		var n int64
		for _, c := range member {
			if c < '0' || c > '9' {
				return 0, ErrBadRequest
			}
			if n > (1<<62)/10 {
				return 0, ErrBadRequest // overflow guard
			}
			n = n*10 + int64(c-'0')
		}
		if want == -1 {
			want = n
		} else if want != n {
			return 0, ErrSmuggling
		}
	}
	if want < 0 {
		return 0, ErrBadRequest
	}
	return want, nil
}

// connectionClose reports whether the connection should close after the
// response (Connection: close, or HTTP/1.0 without keep-alive).
func connectionClose(req *Request) bool {
	conn, _ := req.Header.Lookup("Connection")
	hasClose := containsToken(conn, "close")
	if req.ProtoMinor == 0 {
		return hasClose || !containsToken(conn, "keep-alive")
	}
	return hasClose
}

// containsToken reports whether the comma-separated header list s contains
// token (case-insensitive). Zero-allocation.
func containsToken(s []byte, token string) bool {
	for len(s) > 0 {
		member := s
		if k := bytes.IndexByte(s, ','); k >= 0 {
			member = s[:k]
			s = s[k+1:]
		} else {
			s = nil
		}
		if equalFold(trimOWS(member), token) {
			return true
		}
	}
	return false
}

var crlf = []byte("\r\n")

func trimOWS(b []byte) []byte {
	for len(b) > 0 && (b[0] == ' ' || b[0] == '\t') {
		b = b[1:]
	}
	for len(b) > 0 && (b[len(b)-1] == ' ' || b[len(b)-1] == '\t') {
		b = b[:len(b)-1]
	}
	return b
}

// validToken reports whether b is an RFC 9110 token (no separators/controls).
func validToken(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	for _, c := range b {
		if !isTokenChar(c) {
			return false
		}
	}
	return true
}

func isTokenChar(c byte) bool {
	switch {
	case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		return true
	}
	switch c {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	}
	return false
}

// validTarget rejects control characters and spaces in the request-target.
func validTarget(b []byte) bool {
	for _, c := range b {
		if c <= 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

// validHeaderValue rejects control characters (except HTAB) in a header value.
func validHeaderValue(b []byte) bool {
	for _, c := range b {
		if (c < 0x20 && c != '\t') || c == 0x7f {
			return false
		}
	}
	return true
}

// canonicalMethod maps a method token to a canonical constant string (no
// allocation for the standard methods).
func canonicalMethod(b []byte) string {
	switch string(b) {
	case MethodGet:
		return MethodGet
	case MethodHead:
		return MethodHead
	case MethodPost:
		return MethodPost
	case MethodPut:
		return MethodPut
	case MethodDelete:
		return MethodDelete
	case MethodConnect:
		return MethodConnect
	case MethodOptions:
		return MethodOptions
	case MethodTrace:
		return MethodTrace
	}
	return string(b) // extension method
}
