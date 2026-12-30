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
	_, complete, err := tryParseHead(head, req, lim)
	if err != nil {
		return err
	}
	if !complete {
		return ErrBadRequest
	}
	return nil
}

// tryParseHead parses a request head directly from buf in a single pass
// without pre-scanning for CRLFCRLF. When buf does not yet hold the complete
// head, complete is false and err is nil (unless buf already exceeds
// lim.maxHeaderBytes, in which case ErrHeaderTooLarge is returned).
func tryParseHead(buf []byte, req *Request, lim limits) (consumed int, complete bool, err error) {
	// Request line ends at the first CRLF.
	i := bytes.IndexByte(buf, '\n')
	if i < 0 {
		if len(buf) > lim.maxHeaderBytes {
			return 0, false, ErrHeaderTooLarge
		}
		return 0, false, nil
	}
	if i == 0 || buf[i-1] != '\r' {
		return 0, false, ErrBadRequest
	}
	if i+1 > lim.maxHeaderBytes {
		return 0, false, ErrHeaderTooLarge
	}
	if err := parseRequestLine(buf[:i-1], req, lim); err != nil {
		return 0, false, err
	}
	rest := buf[i+1:]

	req.Header.reset()
	count := 0
	var (
		hostCount  int
		hostEmpty  bool
		teCount    int
		teFirst    []byte
		clCount    int
		clFirst    []byte
		expectCnt  int
		expectVal  []byte
		connCnt    int
		connVal    []byte
		hasUpgrade bool
		upgradeVal []byte
	)
	for {
		// An empty line terminates the head.
		if len(rest) >= 2 && rest[0] == '\r' && rest[1] == '\n' {
			consumed = len(buf) - len(rest) + 2
			if consumed > lim.maxHeaderBytes {
				return 0, false, ErrHeaderTooLarge
			}
			// Fast path for the common bodyless request without Connection,
			// Expect, or Upgrade headers: avoid spilling 13 arguments to
			// resolveFraming.
			if teCount|clCount|expectCnt|connCnt == 0 && !hasUpgrade {
				req.ContentLength = 0
				if req.ProtoMinor == 1 {
					if hostCount != 1 || hostEmpty {
						return 0, false, ErrBadRequest
					}
				} else {
					req.Close = true
				}
				return consumed, true, nil
			}
			if err := resolveFraming(req, hostCount, hostEmpty, teCount, teFirst, clCount, clFirst, expectCnt, expectVal, connCnt, connVal, hasUpgrade, upgradeVal); err != nil {
				return 0, false, err
			}
			return consumed, true, nil
		}
		j := bytes.IndexByte(rest, '\n')
		if j < 0 {
			if len(buf) > lim.maxHeaderBytes {
				return 0, false, ErrHeaderTooLarge
			}
			return 0, false, nil
		}
		if j == 0 || rest[j-1] != '\r' {
			return 0, false, ErrBadRequest
		}
		line := rest[:j-1]
		rest = rest[j+1:]
		if len(buf)-len(rest) > lim.maxHeaderBytes {
			return 0, false, ErrHeaderTooLarge
		}

		// obs-fold (continuation line starting with SP/HTAB) is obsolete and a
		// smuggling vector: reject (RFC 9112 §5.2).
		if len(line) > 0 && (line[0] == ' ' || line[0] == '\t') {
			return 0, false, ErrSmuggling
		}
		colon := bytes.IndexByte(line, ':')
		if colon <= 0 {
			return 0, false, ErrBadRequest
		}
		key := line[:colon]
		// Fast path for canonical title-case header names: already known valid
		// RFC 9110 tokens (no trailing OWS) and require no case-folding.
		var protoKey uint8
		canonical := true
		switch string(key) {
		case "Host":
			protoKey = 1
		case "Content-Length":
			protoKey = 2
		case "Transfer-Encoding":
			protoKey = 3
		case "Connection":
			protoKey = 4
		case "Expect":
			protoKey = 5
		case "Upgrade":
			protoKey = 6
		case "User-Agent", "Accept", "Accept-Encoding", "Content-Type",
			"Accept-Language", "Cache-Control", "Origin", "Referer", "Authorization", "Cookie":
			// Common non-framing headers: valid token, no protocol capture.
		default:
			canonical = false
			// No whitespace allowed between field-name and colon (smuggling).
			if key[len(key)-1] == ' ' || key[len(key)-1] == '\t' {
				return 0, false, ErrSmuggling
			}
			if !validToken(key) {
				return 0, false, ErrBadRequest
			}
		}
		// Typical wire format is "Key: value" (one leading space, no trailing
		// OWS): peel a single leading space inline and only call trimOWS when
		// additional OWS remains.
		value := line[colon+1:]
		if len(value) > 0 && value[0] == ' ' {
			value = value[1:]
		}
		if len(value) > 0 && (value[0] == ' ' || value[0] == '\t' || value[len(value)-1] == ' ' || value[len(value)-1] == '\t') {
			value = trimOWS(value)
		}
		if protoKey != 1 && !validHeaderValue(value) {
			return 0, false, ErrBadRequest
		}
		count++
		if count > lim.maxHeaderCount {
			return 0, false, ErrTooManyHeaders
		}
		req.Header.addParsed(key, value)

		// Capture protocol-significant headers in the same pass so framing and
		// connection checks avoid rescanning req.Header.kv.
		if canonical {
			switch protoKey {
			case 1:
				hostCount++
				hostEmpty = len(value) == 0
				if !validHostHeader(value) {
					return 0, false, ErrBadRequest
				}
			case 2:
				if clCount == 0 {
					clFirst = value
				}
				clCount++
			case 3:
				if teCount == 0 {
					teFirst = value
				}
				teCount++
			case 4:
				if connCnt == 0 {
					connVal = value
				}
				connCnt++
			case 5:
				if expectCnt == 0 {
					expectVal = value
				}
				expectCnt++
			case 6:
				if !hasUpgrade {
					hasUpgrade = true
					upgradeVal = value
				}
			}
		} else {
			switch len(key) {
			case 4:
				if equalFoldLower(key, "host") {
					hostCount++
					hostEmpty = len(value) == 0
					if !validHostHeader(value) {
						return 0, false, ErrBadRequest
					}
				}
			case 6:
				if equalFoldLower(key, "expect") {
					if expectCnt == 0 {
						expectVal = value
					}
					expectCnt++
				}
			case 7:
				if !hasUpgrade && equalFoldLower(key, "upgrade") {
					hasUpgrade = true
					upgradeVal = value
				}
			case 10:
				if equalFoldLower(key, "connection") {
					if connCnt == 0 {
						connVal = value
					}
					connCnt++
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
	}
}

func parseRequestLine(line []byte, req *Request, lim limits) error {
	// METHOD SP TARGET SP VERSION
	var method string
	var rest []byte
	switch {
	case len(line) >= 4 && string(line[:4]) == "GET ":
		method = MethodGet
		rest = line[4:]
	case len(line) >= 5 && string(line[:5]) == "POST ":
		method = MethodPost
		rest = line[5:]
	default:
		sp1 := bytes.IndexByte(line, ' ')
		if sp1 <= 0 {
			return ErrBadRequest
		}
		methodBytes := line[:sp1]
		var standard bool
		method, standard = standardMethod(methodBytes)
		if !standard {
			if !validToken(methodBytes) {
				return ErrBadRequest
			}
			method = string(methodBytes)
		}
		rest = line[sp1+1:]
	}
	// A valid HTTP/1.x request line ends with " HTTP/1.1" or " HTTP/1.0"
	// (9 bytes), preceded by a non-empty target.
	if len(rest) < 10 || rest[len(rest)-9] != ' ' {
		return ErrBadRequest
	}
	target := rest[:len(rest)-9]
	version := rest[len(rest)-8:]
	switch string(version) {
	case "HTTP/1.1":
		req.ProtoMajor, req.ProtoMinor = 1, 1
	case "HTTP/1.0":
		req.ProtoMajor, req.ProtoMinor = 1, 0
	default:
		// Well-formed "HTTP/" DIGIT "." DIGIT with an unsupported version →
		// 505 (RFC 9112 §2.6); syntactically invalid version → 400.
		if string(version[:5]) == "HTTP/" && version[6] == '.' &&
			version[5] >= '0' && version[5] <= '9' &&
			version[7] >= '0' && version[7] <= '9' {
			return ErrHTTPVersionNotSupported
		}
		return ErrBadRequest
	}
	if len(target) > lim.maxURILen {
		return ErrURITooLong
	}
	req.Method = method
	if target[0] == '/' && method != MethodConnect {
		// Origin-form (the common case): validate target and split on '?' in
		// one pass.
		q, hasPct, ok := scanOriginTarget(target)
		if !ok {
			return ErrBadRequest
		}
		req.pathHasPct = hasPct
		if q >= 0 {
			req.URI = URI{Raw: target, Path: target[:q], RawQuery: target[q+1:]}
		} else {
			req.URI = URI{Raw: target, Path: target}
		}
		return nil
	}
	return parseNonOriginTarget(target, method, req)
}

// parseNonOriginTarget validates and splits authority-form (CONNECT),
// asterisk-form (OPTIONS *), and absolute-form (http/https) request-targets,
// rejecting relative paths, fragments, malformed percent-escapes, and empty or
// invalid authorities (RFC 9112 §3.2, RFC 9110 §4.2.1).
//
//go:noinline
func parseNonOriginTarget(target []byte, method string, req *Request) error {
	req.pathHasPct = false
	if method == MethodConnect {
		// RFC 9112 §3.2.3: CONNECT uses authority-form (no path/query/fragment
		// or asterisk). Detailed host:port check runs in handleConnect so an
		// unconfigured server still answers 501 for authority targets.
		if (len(target) == 1 && target[0] == '*') || !validTarget(target) || bytes.IndexAny(target, "/?#") >= 0 {
			return ErrBadRequest
		}
		req.URI = URI{Raw: target, Host: target}
		return nil
	}
	// RFC 9112 §3.2.4: asterisk-form ("*") is only valid for OPTIONS.
	if len(target) == 1 && target[0] == '*' {
		if method != MethodOptions {
			return ErrBadRequest
		}
		req.URI = URI{Raw: target, Path: target}
		return nil
	}
	// RFC 9112 §3.2.2 & RFC 9110 §4.2.1: absolute-form ("http://" or "https://")
	// must carry a non-empty valid authority; relative paths without a leading
	// '/' are invalid HTTP request-targets.
	scheme, rest, ok := splitAbsoluteHTTP(target)
	if !ok {
		return ErrBadRequest
	}
	u := URI{Raw: target, Scheme: scheme}
	q := bytes.IndexByte(rest, '?')
	j := bytes.IndexByte(rest, '/')
	var host []byte
	if j >= 0 && (q < 0 || j < q) {
		host = rest[:j]
		pq := rest[j:]
		qOff, hasPct, valid := scanOriginTarget(pq)
		if !valid {
			return ErrBadRequest
		}
		req.pathHasPct = hasPct
		if qOff >= 0 {
			u.Path, u.RawQuery = pq[:qOff], pq[qOff+1:]
		} else {
			u.Path = pq
		}
	} else if q >= 0 {
		host = rest[:q]
		if !validQuery(rest[q+1:]) {
			return ErrBadRequest
		}
		u.Path = slashPath
		u.RawQuery = rest[q+1:]
	} else {
		host = rest
		u.Path = slashPath
	}
	if len(host) == 0 || !validHostHeader(host) || !validPctTriplets(host) {
		return ErrBadRequest
	}
	u.Host = host
	req.URI = u
	return nil
}

// resolveFraming validates Content-Length / Transfer-Encoding, Host, Expect,
// Connection and Upgrade using the fields captured during parseHead.
func resolveFraming(
	req *Request,
	hostCount int, hostEmpty bool,
	teCount int, teFirst []byte,
	clCount int, clFirst []byte,
	expectCnt int, expectVal []byte,
	connCnt int, connVal []byte,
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
	if req.ProtoMinor == 1 && expectCnt > 0 {
		if expectCnt == 1 {
			if equalFoldLower(expectVal, "100-continue") {
				req.ExpectContinue = true
			} else {
				return ErrExpectationFailed
			}
		} else {
			for i := range req.Header.kv {
				if equalFoldStrLower(req.Header.kv[i].key, "expect") {
					if equalFoldLower(s2b(req.Header.kv[i].value), "100-continue") {
						req.ExpectContinue = true
					} else {
						return ErrExpectationFailed
					}
				}
			}
		}
	}

	if connCnt > 0 {
		var hasClose, hasKeep, hasUp bool
		if connCnt == 1 {
			hasClose = containsToken(connVal, "close")
			if req.ProtoMinor == 0 {
				hasKeep = containsToken(connVal, "keep-alive")
			}
			hasUp = containsToken(connVal, "upgrade")
		} else {
			for i := range req.Header.kv {
				if equalFoldStrLower(req.Header.kv[i].key, "connection") {
					v := s2b(req.Header.kv[i].value)
					if containsToken(v, "close") {
						hasClose = true
					}
					if req.ProtoMinor == 0 && containsToken(v, "keep-alive") {
						hasKeep = true
					}
					if containsToken(v, "upgrade") {
						hasUp = true
					}
				}
			}
		}
		if req.ProtoMinor == 0 {
			req.Close = hasClose || !hasKeep
		} else {
			req.Close = hasClose
		}
		req.Upgrade = hasUp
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

// parsePlainDecimal parses a 1..18 digit ASCII decimal integer without
// allocation. Up to 18 digits never overflows int64 and guarantees every byte
// is a printable ASCII digit.
func parsePlainDecimal(s string) (int64, bool) {
	if len(s) == 0 || len(s) > 18 {
		return 0, false
	}
	var n int64
	for i := 0; i < len(s); i++ {
		d := s[i] - '0'
		if d > 9 {
			return 0, false
		}
		n = n*10 + int64(d)
	}
	return n, true
}

// parseContentLength parses a possibly comma-separated Content-Length whose
// members must all be identical non-negative integers. Zero-allocation.
func parseContentLength(b []byte) (int64, error) {
	if n, ok := parsePlainDecimal(b2s(b)); ok {
		return n, nil
	}
	return parseContentLengthSlow(b)
}

func parseContentLengthSlow(b []byte) (int64, error) {
	b = trimOWS(b)
	if len(b) == 0 || b[len(b)-1] == ',' {
		return 0, ErrBadRequest
	}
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

// invalidToken marks bytes that are NOT RFC 9110 tchar (1 = invalid, 0 = valid).
// Using 0 for valid lets hot loops OR four lookups into a single branch.
var invalidToken = func() (t [256]uint8) {
	for i := range t {
		t[i] = 1
	}
	for c := byte('0'); c <= '9'; c++ {
		t[c] = 0
	}
	for c := byte('A'); c <= 'Z'; c++ {
		t[c] = 0
	}
	for c := byte('a'); c <= 'z'; c++ {
		t[c] = 0
	}
	for _, c := range []byte("!#$%&'*+-.^_`|~") {
		t[c] = 0
	}
	return t
}()

// invalidHostChar marks bytes that cannot appear in an RFC 9110 §7.2 Host
// header reg-name or port (1 = invalid, 0 = valid). Commas are rejected to
// prevent ambiguous multi-host smuggling, and '@'/'/' reject userinfo/path.
var invalidHostChar = func() (t [256]uint8) {
	for i := range t {
		t[i] = 1
	}
	for c := byte('0'); c <= '9'; c++ {
		t[c] = 0
	}
	for c := byte('A'); c <= 'Z'; c++ {
		t[c] = 0
	}
	for c := byte('a'); c <= 'z'; c++ {
		t[c] = 0
	}
	for _, c := range []byte("-._~!$&'()*+;=%:") {
		t[c] = 0
	}
	return t
}()

// validHostHeader reports whether b conforms to RFC 9110 §7.2
// (Host = uri-host [ ":" port ]), rejecting userinfo ('@'), path ('/'),
// comma-separated multi-host values, whitespace, and non-numeric ports.
// Empty values return true so resolveFraming applies HTTP/1.1 vs HTTP/1.0 rules.
func validHostHeader(b []byte) bool {
	if len(b) == 0 {
		return true
	}
	if b[0] == '[' {
		end := bytes.IndexByte(b, ']')
		if end <= 1 {
			return false
		}
		for i := 1; i < end; i++ {
			if invalidHostChar[b[i]] != 0 {
				return false
			}
		}
		rest := b[end+1:]
		if len(rest) == 0 {
			return true
		}
		if rest[0] != ':' {
			return false
		}
		for i := 1; i < len(rest); i++ {
			if rest[i] < '0' || rest[i] > '9' {
				return false
			}
		}
		return true
	}
	for i := 0; i < len(b); i++ {
		c := b[i]
		if invalidHostChar[c] != 0 {
			return false
		}
		if c == ':' {
			if i == 0 {
				return false
			}
			for j := i + 1; j < len(b); j++ {
				if b[j] < '0' || b[j] > '9' {
					return false
				}
			}
			return true
		}
	}
	return true
}

// validToken reports whether b is an RFC 9110 token (no separators/controls).
func validToken(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	i := 0
	for ; i+4 <= len(b); i += 4 {
		if invalidToken[b[i]]|invalidToken[b[i+1]]|invalidToken[b[i+2]]|invalidToken[b[i+3]] != 0 {
			return false
		}
	}
	for ; i < len(b); i++ {
		if invalidToken[b[i]] != 0 {
			return false
		}
	}
	return true
}

func validTokenStr(s string) bool {
	if len(s) == 0 {
		return false
	}
	i := 0
	for ; i+4 <= len(s); i += 4 {
		if invalidToken[s[i]]|invalidToken[s[i+1]]|invalidToken[s[i+2]]|invalidToken[s[i+3]] != 0 {
			return false
		}
	}
	for ; i < len(s); i++ {
		if invalidToken[s[i]] != 0 {
			return false
		}
	}
	return true
}

// unhexTable maps ASCII hex digits to 0..15 and all other bytes to -1.
var unhexTable = func() (t [256]int8) {
	for i := range t {
		t[i] = -1
	}
	for c := byte('0'); c <= '9'; c++ {
		t[c] = int8(c - '0')
	}
	for c := byte('a'); c <= 'f'; c++ {
		t[c] = int8(c - 'a' + 10)
	}
	for c := byte('A'); c <= 'F'; c++ {
		t[c] = int8(c - 'A' + 10)
	}
	return t
}()

// validPctTriplets reports whether every '%' in b is followed by two hex digits.
func validPctTriplets(b []byte) bool {
	for i := 0; i < len(b); i++ {
		if b[i] == '%' {
			if i+2 >= len(b) || unhexTable[b[i+1]] < 0 || unhexTable[b[i+2]] < 0 {
				return false
			}
			i += 2
		}
	}
	return true
}

// decodePercent decodes valid %XX triplets from src into dst (len(dst) >= len(src)),
// leaving any malformed '%' sequence literal as a defensive fallback for
// synthetic Requests. Returns the number of bytes written to dst.
func decodePercent(dst, src []byte) int {
	w := 0
	for i := 0; i < len(src); i++ {
		if src[i] == '%' && i+2 < len(src) {
			hi := unhexTable[src[i+1]]
			lo := unhexTable[src[i+2]]
			if hi >= 0 && lo >= 0 {
				dst[w] = byte(hi<<4 | lo)
				w++
				i += 2
				continue
			}
		}
		dst[w] = src[i]
		w++
	}
	return w
}

// scanOriginTarget validates an origin-form request-target (RFC 9112 §3.2.1 /
// RFC 3986: visible ASCII [0x21, 0x7e], no '#' fragment, valid %XX hex escapes
// in path) and returns the index of the first '?' (or -1) plus whether path
// contains any '%'-escapes, in one pass.
func scanOriginTarget(b []byte) (int, bool, bool) {
	i := 0
	for ; i+8 <= len(b); i += 8 {
		w := uint64(b[i]) | uint64(b[i+1])<<8 | uint64(b[i+2])<<16 | uint64(b[i+3])<<24 |
			uint64(b[i+4])<<32 | uint64(b[i+5])<<40 | uint64(b[i+6])<<48 | uint64(b[i+7])<<56
		xq := w ^ 0x3f3f3f3f3f3f3f3f
		hasQ := (xq - 0x0101010101010101) &^ xq
		// Bytes in [0x26, 0x7e] excluding '?' (0x3f) pass in one word test;
		// bytes <= 0x25 (controls, space, '#', '%', '!', '"', '$') or >= 0x7f
		// drop to the scalar loop.
		if ((w | (w - 0x2626262626262626) | (w + 0x0101010101010101) | hasQ) & 0x8080808080808080) != 0 {
			goto slow
		}
	}
	for ; i < len(b); i++ {
		c := b[i]
		if byte(c-0x26) >= 0x59 || c == '?' {
			goto slow
		}
	}
	return -1, false, true
slow:
	hasPct := false
	for ; i < len(b); i++ {
		c := b[i]
		if c <= 0x20 || c >= 0x7f || c == '#' {
			return -1, false, false
		}
		if c == '%' {
			if i+2 >= len(b) || unhexTable[b[i+1]] < 0 || unhexTable[b[i+2]] < 0 {
				return -1, false, false
			}
			hasPct = true
			i += 2
			continue
		}
		if c == '?' {
			if !validQuery(b[i+1:]) {
				return -1, false, false
			}
			return i, hasPct, true
		}
	}
	return -1, hasPct, true
}

// validQuery validates the query component of a request-target: visible ASCII
// [0x21, 0x7e] excluding '#' (RFC 9112 §3.2 / RFC 3986 §3.4). Malformed '%'
// sequences in query are left to Query / QueryValue (matching net/http).
func validQuery(b []byte) bool {
	i := 0
	for ; i+8 <= len(b); i += 8 {
		w := uint64(b[i]) | uint64(b[i+1])<<8 | uint64(b[i+2])<<16 | uint64(b[i+3])<<24 |
			uint64(b[i+4])<<32 | uint64(b[i+5])<<40 | uint64(b[i+6])<<48 | uint64(b[i+7])<<56
		if ((w | (w - 0x2424242424242424) | (w + 0x0101010101010101)) & 0x8080808080808080) != 0 {
			goto slow
		}
	}
	for ; i < len(b); i++ {
		if byte(b[i]-0x24) >= 0x5b {
			goto slow
		}
	}
	return true
slow:
	for ; i < len(b); i++ {
		c := b[i]
		if c <= 0x20 || c >= 0x7f || c == '#' {
			return false
		}
	}
	return true
}

// validTarget rejects control characters, spaces, and non-ASCII bytes in the
// request-target (RFC 9112 §3.2 / RFC 3986: visible ASCII [0x21, 0x7e]).
func validTarget(b []byte) bool {
	i := 0
	for ; i+8 <= len(b); i += 8 {
		w := uint64(b[i]) | uint64(b[i+1])<<8 | uint64(b[i+2])<<16 | uint64(b[i+3])<<24 |
			uint64(b[i+4])<<32 | uint64(b[i+5])<<40 | uint64(b[i+6])<<48 | uint64(b[i+7])<<56
		// Printable non-space ASCII [0x21, 0x7e]:
		// w < 0x80 per byte, w - 0x21 has bit 7 set iff byte <= 0x20,
		// w + 0x01 has bit 7 set iff byte == 0x7f.
		if ((w | (w - 0x2121212121212121) | (w + 0x0101010101010101)) & 0x8080808080808080) != 0 {
			return false
		}
	}
	for ; i < len(b); i++ {
		if byte(b[i]-0x21) >= 0x5e {
			return false
		}
	}
	return true
}

// isCleanASCIIHeaderVal reports whether every byte of s is printable ASCII
// [0x20, 0x7e]. Uses 8-byte SWAR so common values skip per-byte branching.
func isCleanASCIIHeaderVal(s string) bool {
	i := 0
	for ; i+8 <= len(s); i += 8 {
		w := uint64(s[i]) | uint64(s[i+1])<<8 | uint64(s[i+2])<<16 | uint64(s[i+3])<<24 |
			uint64(s[i+4])<<32 | uint64(s[i+5])<<40 | uint64(s[i+6])<<48 | uint64(s[i+7])<<56
		if ((w | (w - 0x2020202020202020) | (w + 0x0101010101010101)) & 0x8080808080808080) != 0 {
			return false
		}
	}
	for ; i < len(s); i++ {
		if byte(s[i]-0x20) >= 0x5f {
			return false
		}
	}
	return true
}

// validHeaderValue rejects control characters (except HTAB) in a header value.
func validHeaderValue(b []byte) bool {
	if isCleanASCIIHeaderVal(b2s(b)) {
		return true
	}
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
	case MethodPatch:
		return MethodPatch, true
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
