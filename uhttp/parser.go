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
	i := bytes.IndexByte(head, '\n')
	if i <= 0 || head[i-1] != '\r' {
		return ErrBadRequest
	}
	if err := parseRequestLine(head[:i-1], req, lim); err != nil {
		return err
	}
	rest := head[i+1:]

	req.Header.reset()
	count := 0
	var (
		hostCount  int
		hostEmpty  bool
		teCount    int
		teFirst    []byte
		clCount    int
		clFirst    []byte
		hasExpect  bool
		expectVal  []byte
		hasConn    bool
		connVal    []byte
		hasUpgrade bool
		upgradeVal []byte
	)
	for {
		// An empty line terminates the head.
		if len(rest) >= 2 && rest[0] == '\r' && rest[1] == '\n' {
			break
		}
		j := bytes.IndexByte(rest, '\n')
		if j <= 0 || rest[j-1] != '\r' {
			return ErrBadRequest // head must be complete (ends CRLFCRLF)
		}
		line := rest[:j-1]
		rest = rest[j+1:]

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

		// Capture protocol-significant headers in the same pass so framing and
		// connection checks avoid rescanning req.Header.kv.
		switch len(key) {
		case 4:
			if equalFoldLower(key, "host") {
				hostCount++
				hostEmpty = len(value) == 0
			}
		case 6:
			if !hasExpect && equalFoldLower(key, "expect") {
				hasExpect = true
				expectVal = value
			}
		case 7:
			if !hasUpgrade && equalFoldLower(key, "upgrade") {
				hasUpgrade = true
				upgradeVal = value
			}
		case 10:
			if !hasConn && equalFoldLower(key, "connection") {
				hasConn = true
				connVal = value
			}
		case 14:
			if equalFoldLower(key, "content-length") {
				if clCount == 0 {
					clFirst = value
				}
				clCount++
			}
		case 17:
			if equalFoldLower(key, "transfer-encoding") {
				if teCount == 0 {
					teFirst = value
				}
				teCount++
			}
		}
	}

	return resolveFraming(req, hostCount, hostEmpty, teCount, teFirst, clCount, clFirst, hasExpect, expectVal, hasConn, connVal, hasUpgrade, upgradeVal)
}

func parseRequestLine(line []byte, req *Request, lim limits) error {
	// METHOD SP TARGET SP VERSION
	sp1 := bytes.IndexByte(line, ' ')
	if sp1 <= 0 {
		return ErrBadRequest
	}
	methodBytes := line[:sp1]
	method, standard := standardMethod(methodBytes)
	if !standard {
		if !validToken(methodBytes) {
			return ErrBadRequest
		}
		method = string(methodBytes)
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
	if len(version) != 8 {
		return ErrBadRequest
	}
	switch string(version) {
	case "HTTP/1.1":
		req.ProtoMajor, req.ProtoMinor = 1, 1
	case "HTTP/1.0":
		req.ProtoMajor, req.ProtoMinor = 1, 0
	default:
		return ErrBadRequest
	}
	req.Method = method
	req.URI = parseURI(target, method)
	return nil
}

// resolveFraming validates Content-Length / Transfer-Encoding, Host, Expect,
// Connection and Upgrade using the fields captured during parseHead.
func resolveFraming(
	req *Request,
	hostCount int, hostEmpty bool,
	teCount int, teFirst []byte,
	clCount int, clFirst []byte,
	hasExpect bool, expectVal []byte,
	hasConn bool, connVal []byte,
	hasUpgrade bool, upgradeVal []byte,
) error {
	if teCount > 0 {
		// CL + TE together is ambiguous: reject rather than guess.
		if clCount > 0 {
			return ErrSmuggling
		}
		// Multiple Transfer-Encoding fields frame ambiguously against a
		// front-end that combines them (RFC 9112 §6.3): reject. A valid request
		// carries a single Transfer-Encoding field.
		if teCount > 1 {
			return ErrSmuggling
		}
		// chunked must be the final coding (RFC 9112 §6.3).
		last := teFirst
		if k := bytes.LastIndexByte(teFirst, ','); k >= 0 {
			last = trimOWS(teFirst[k+1:])
		}
		if !equalFoldLower(last, "chunked") {
			// chunked present but not final → 400 (ambiguous framing);
			// chunked absent → 501 (unsupported transfer coding).
			if containsToken(teFirst, "chunked") {
				return ErrBadRequest
			}
			return ErrUnsupported
		}
		// A coding before chunked we do not understand (e.g. gzip) → 501.
		if bytes.IndexByte(teFirst, ',') >= 0 {
			return ErrUnsupported
		}
		req.Chunked = true
		req.ContentLength = -1
	} else if clCount > 0 {
		// Multiple Content-Length values (comma list or repeated fields) must
		// all agree, else smuggling.
		n, err := parseContentLength(clFirst)
		if err != nil {
			return err
		}
		if clCount > 1 {
			for i := range req.Header.kv {
				if equalFoldStr(req.Header.kv[i].key, "Content-Length") {
					m, err := parseContentLength(s2b(req.Header.kv[i].value))
					if err != nil || m != n {
						return ErrSmuggling
					}
				}
			}
		}
		req.ContentLength = n
	} else {
		// A request without framing has no body (RFC 9112 §6.3).
		req.ContentLength = 0
	}

	// Host validation (RFC 9112 §3.2): an HTTP/1.1 request must carry exactly
	// one non-empty Host field; missing or repeated Host is a 400.
	if req.ProtoMinor == 1 && (hostCount != 1 || hostEmpty) {
		return ErrBadRequest
	}

	// Expect (RFC 9110 §10.1.1): only 100-continue is understood; any other
	// expectation is refused with 417. HTTP/1.0 MUST ignore the expectation.
	if req.ProtoMinor == 1 && hasExpect {
		if equalFoldLower(expectVal, "100-continue") {
			req.ExpectContinue = true
		} else {
			return ErrExpectationFailed
		}
	}

	if hasConn {
		hasClose := containsToken(connVal, "close")
		if req.ProtoMinor == 0 {
			req.Close = hasClose || !containsToken(connVal, "keep-alive")
		} else {
			req.Close = hasClose
		}
		req.Upgrade = containsToken(connVal, "upgrade")
	} else if req.ProtoMinor == 0 {
		req.Close = true
	}

	if hasUpgrade {
		up := upgradeVal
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

// tokenTable marks RFC 9110 tchar bytes (no separators or controls).
var tokenTable = [256]bool{
	'!': true, '#': true, '$': true, '%': true, '&': true, '\'': true,
	'*': true, '+': true, '-': true, '.': true, '^': true, '_': true,
	'`': true, '|': true, '~': true,
	'0': true, '1': true, '2': true, '3': true, '4': true,
	'5': true, '6': true, '7': true, '8': true, '9': true,
	'A': true, 'B': true, 'C': true, 'D': true, 'E': true, 'F': true, 'G': true,
	'H': true, 'I': true, 'J': true, 'K': true, 'L': true, 'M': true, 'N': true,
	'O': true, 'P': true, 'Q': true, 'R': true, 'S': true, 'T': true, 'U': true,
	'V': true, 'W': true, 'X': true, 'Y': true, 'Z': true,
	'a': true, 'b': true, 'c': true, 'd': true, 'e': true, 'f': true, 'g': true,
	'h': true, 'i': true, 'j': true, 'k': true, 'l': true, 'm': true, 'n': true,
	'o': true, 'p': true, 'q': true, 'r': true, 's': true, 't': true, 'u': true,
	'v': true, 'w': true, 'x': true, 'y': true, 'z': true,
}

// validToken reports whether b is an RFC 9110 token (no separators/controls).
func validToken(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	for _, c := range b {
		if !tokenTable[c] {
			return false
		}
	}
	return true
}

func isTokenChar(c byte) bool { return tokenTable[c] }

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

// standardMethod matches standard HTTP method tokens without allocating or
// scanning them through validToken.
func standardMethod(b []byte) (string, bool) {
	switch string(b) {
	case MethodGet:
		return MethodGet, true
	case MethodPost:
		return MethodPost, true
	case MethodHead:
		return MethodHead, true
	case MethodPut:
		return MethodPut, true
	case MethodDelete:
		return MethodDelete, true
	case MethodConnect:
		return MethodConnect, true
	case MethodOptions:
		return MethodOptions, true
	case MethodTrace:
		return MethodTrace, true
	}
	return "", false
}
