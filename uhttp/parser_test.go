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
	"errors"
	"testing"
)

func defaultLimits() limits {
	return limits{maxHeaderBytes: 64 << 10, maxHeaderCount: 100, maxURILen: 8 << 10}
}

func TestParseHeadBasic(t *testing.T) {
	head := []byte("GET /path?q=1 HTTP/1.1\r\nHost: example.com\r\nX-Foo: bar\r\n\r\n")
	var req Request
	if err := parseHead(head, &req, defaultLimits()); err != nil {
		t.Fatal(err)
	}
	if req.Method != MethodGet || string(req.URI.Path) != "/path" || string(req.URI.RawQuery) != "q=1" {
		t.Fatalf("method/uri = %s %s ?%s", req.Method, req.URI.Path, req.URI.RawQuery)
	}
	if req.Header.Get("Host") != "example.com" || req.Header.Get("X-Foo") != "bar" {
		t.Fatalf("headers = %v", req.Header)
	}
	if req.ContentLength != 0 || req.Chunked {
		t.Fatalf("framing: CL=%d chunked=%v", req.ContentLength, req.Chunked)
	}
}

func TestParseHeadFraming(t *testing.T) {
	cases := []struct {
		name    string
		head    string
		wantErr error
		cl      int64
		chunked bool
	}{
		{"content-length", "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 42\r\n\r\n", nil, 42, false},
		{"chunked", "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n", nil, -1, true},
		{"cl-te-conflict", "POST / HTTP/1.1\r\nContent-Length: 5\r\nTransfer-Encoding: chunked\r\n\r\n", ErrSmuggling, 0, false},
		{"te-cl-conflict", "POST / HTTP/1.1\r\nTransfer-Encoding: chunked\r\nContent-Length: 5\r\n\r\n", ErrSmuggling, 0, false},
		{"cl-mismatch", "POST / HTTP/1.1\r\nContent-Length: 5\r\nContent-Length: 6\r\n\r\n", ErrSmuggling, 0, false},
		{"cl-comma-mismatch", "POST / HTTP/1.1\r\nContent-Length: 5, 6\r\n\r\n", ErrSmuggling, 0, false},
		{"cl-comma-same", "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 5, 5\r\n\r\n", nil, 5, false},
		{"te-not-chunked", "POST / HTTP/1.1\r\nTransfer-Encoding: gzip\r\n\r\n", ErrUnsupported, 0, false},
		{"te-chunked-not-last", "POST / HTTP/1.1\r\nTransfer-Encoding: chunked, gzip\r\n\r\n", ErrBadRequest, 0, false},
		{"te-multi-before-chunked", "POST / HTTP/1.1\r\nTransfer-Encoding: gzip, chunked\r\n\r\n", ErrUnsupported, 0, false},
		{"obs-fold", "GET / HTTP/1.1\r\nX-Foo: bar\r\n baz\r\n\r\n", ErrSmuggling, 0, false},
		{"space-before-colon", "GET / HTTP/1.1\r\nX-Foo : bar\r\n\r\n", ErrSmuggling, 0, false},
		{"control-in-value", "GET / HTTP/1.1\r\nX-Foo: a\x01b\r\n\r\n", ErrBadRequest, 0, false},
		{"unsupported-version", "GET / HTTP/2.0\r\n\r\n", ErrHTTPVersionNotSupported, 0, false},
		{"malformed-version", "GET / JUNK/1.1\r\n\r\n", ErrBadRequest, 0, false},
		{"negative-cl", "POST / HTTP/1.1\r\nContent-Length: -1\r\n\r\n", ErrBadRequest, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var req Request
			err := parseHead([]byte(tc.head), &req, defaultLimits())
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr == nil {
				if req.ContentLength != tc.cl || req.Chunked != tc.chunked {
					t.Fatalf("CL=%d chunked=%v, want CL=%d chunked=%v", req.ContentLength, req.Chunked, tc.cl, tc.chunked)
				}
			}
		})
	}
}

// Host is mandatory and singular on HTTP/1.1 (RFC 9112 §3.2); HTTP/1.0 may omit it.
func TestHostValidation(t *testing.T) {
	cases := []struct {
		name    string
		head    string
		wantErr error
	}{
		{"one-host", "GET / HTTP/1.1\r\nHost: x\r\n\r\n", nil},
		{"host-port", "GET / HTTP/1.1\r\nHost: example.com:8080\r\n\r\n", nil},
		{"host-ipv6", "GET / HTTP/1.1\r\nHost: [::1]:8080\r\n\r\n", nil},
		{"host-ipv6-zone", "GET / HTTP/1.1\r\nHost: [fe80::1%25eth0]:8080\r\n\r\n", nil},
		{"missing-host", "GET / HTTP/1.1\r\n\r\n", ErrBadRequest},
		{"two-hosts", "GET / HTTP/1.1\r\nHost: x\r\nHost: y\r\n\r\n", ErrBadRequest},
		{"empty-host", "GET / HTTP/1.1\r\nHost:\r\n\r\n", ErrBadRequest},
		{"host-userinfo", "GET / HTTP/1.1\r\nHost: user@example.com\r\n\r\n", ErrBadRequest},
		{"host-path", "GET / HTTP/1.1\r\nHost: example.com/path\r\n\r\n", ErrBadRequest},
		{"host-comma", "GET / HTTP/1.1\r\nHost: a.com, b.com\r\n\r\n", ErrBadRequest},
		{"host-bad-port", "GET / HTTP/1.1\r\nHost: example.com:abc\r\n\r\n", ErrBadRequest},
		{"host-empty-before-port", "GET / HTTP/1.1\r\nHost: :8080\r\n\r\n", ErrBadRequest},
		{"host-unclosed-ipv6", "GET / HTTP/1.1\r\nHost: [::1\r\n\r\n", ErrBadRequest},
		{"host-lowercase-userinfo", "GET / HTTP/1.1\r\nhost: user@example.com\r\n\r\n", ErrBadRequest},
		{"options-asterisk", "OPTIONS * HTTP/1.1\r\nHost: x\r\n\r\n", nil},
		{"get-asterisk", "GET * HTTP/1.1\r\nHost: x\r\n\r\n", ErrBadRequest},
		{"post-asterisk", "POST * HTTP/1.1\r\nHost: x\r\n\r\n", ErrBadRequest},
		{"http10-no-host", "GET / HTTP/1.0\r\n\r\n", nil},
		{"http10-one-host", "GET / HTTP/1.0\r\nHost: x\r\n\r\n", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var req Request
			err := parseHead([]byte(tc.head), &req, defaultLimits())
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

// Expect: only 100-continue is understood; any other expectation is 417
// (RFC 9110 §10.1.1).
func TestExpectFraming(t *testing.T) {
	cases := []struct {
		name    string
		head    string
		wantErr error
		cont    bool
	}{
		{"100-continue", "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 4\r\nExpect: 100-continue\r\n\r\n", nil, true},
		{"case-insensitive", "POST / HTTP/1.1\r\nHost: x\r\nExpect: 100-Continue\r\n\r\n", nil, true},
		{"unknown", "POST / HTTP/1.1\r\nHost: x\r\nExpect: something-else\r\n\r\n", ErrExpectationFailed, false},
		{"comma-list", "POST / HTTP/1.1\r\nHost: x\r\nExpect: 100-continue, 100-continue\r\n\r\n", ErrExpectationFailed, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var req Request
			err := parseHead([]byte(tc.head), &req, defaultLimits())
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr == nil && req.ExpectContinue != tc.cont {
				t.Fatalf("ExpectContinue = %v, want %v", req.ExpectContinue, tc.cont)
			}
		})
	}
}

// Upgrade detection: the Connection upgrade token plus the first Upgrade
// protocol (RFC 9110 §7.8).
func TestUpgradeParsing(t *testing.T) {
	var req Request
	head := "GET / HTTP/1.1\r\nHost: x\r\nConnection: keep-alive, Upgrade\r\nUpgrade: WebSocket\r\n\r\n"
	if err := parseHead([]byte(head), &req, defaultLimits()); err != nil {
		t.Fatal(err)
	}
	if !req.Upgrade || req.UpgradeProtocol != "WebSocket" {
		t.Fatalf("Upgrade=%v proto=%q", req.Upgrade, req.UpgradeProtocol)
	}
	req = Request{}
	head = "GET / HTTP/1.1\r\nHost: x\r\nConnection: upgrade\r\nUpgrade: h2c, websocket\r\n\r\n"
	if err := parseHead([]byte(head), &req, defaultLimits()); err != nil {
		t.Fatal(err)
	}
	if req.UpgradeProtocol != "h2c" {
		t.Fatalf("proto = %q, want h2c", req.UpgradeProtocol)
	}
	req = Request{}
	if err := parseHead([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"), &req, defaultLimits()); err != nil {
		t.Fatal(err)
	}
	if req.Upgrade || req.UpgradeProtocol != "" {
		t.Fatalf("Upgrade=%v proto=%q", req.Upgrade, req.UpgradeProtocol)
	}
}

// Duplicate Transfer-Encoding fields are rejected (a combining front-end would
// frame differently → smuggling).
func TestDuplicateTERejected(t *testing.T) {
	var req Request
	head := "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\nTransfer-Encoding: identity\r\n\r\n"
	if err := parseHead([]byte(head), &req, defaultLimits()); !errors.Is(err, ErrSmuggling) {
		t.Fatalf("err = %v, want ErrSmuggling (duplicate TE)", err)
	}
}

// HTTP/1.0 MUST ignore a 100-continue expectation (and never receive a 1xx).
func TestExpectHTTP10Ignored(t *testing.T) {
	var req Request
	head := "POST / HTTP/1.0\r\nHost: x\r\nContent-Length: 4\r\nExpect: 100-continue\r\n\r\n"
	if err := parseHead([]byte(head), &req, defaultLimits()); err != nil {
		t.Fatal(err)
	}
	if req.ExpectContinue {
		t.Fatal("100-continue must be ignored on HTTP/1.0")
	}
}

func TestParseHeadLimits(t *testing.T) {
	lim := limits{maxHeaderBytes: 64 << 10, maxHeaderCount: 2, maxURILen: 8}
	var req Request
	head := []byte("GET / HTTP/1.1\r\nA: 1\r\nB: 2\r\nC: 3\r\n\r\n")
	if err := parseHead(head, &req, lim); !errors.Is(err, ErrTooManyHeaders) {
		t.Fatalf("err = %v, want ErrTooManyHeaders", err)
	}
	var req2 Request
	if err := parseHead([]byte("GET /verylongtarget HTTP/1.1\r\n\r\n"), &req2, lim); !errors.Is(err, ErrURITooLong) {
		t.Fatalf("err = %v, want ErrURITooLong", err)
	}
}

func TestConnectionCloseHTTP10(t *testing.T) {
	var req Request
	parseHead([]byte("GET / HTTP/1.0\r\n\r\n"), &req, defaultLimits())
	if !req.Close {
		t.Fatal("HTTP/1.0 without keep-alive should close")
	}
	var req2 Request
	parseHead([]byte("GET / HTTP/1.0\r\nConnection: keep-alive\r\n\r\n"), &req2, defaultLimits())
	if req2.Close {
		t.Fatal("HTTP/1.0 with keep-alive should not close")
	}
}

func TestRepeatedConnectionAndExpectHeaders(t *testing.T) {
	var req Request
	head := "GET / HTTP/1.1\r\nHost: x\r\nConnection: keep-alive\r\nConnection: close\r\n\r\n"
	if err := parseHead([]byte(head), &req, defaultLimits()); err != nil {
		t.Fatal(err)
	}
	if !req.Close {
		t.Fatal("second Connection: close header was ignored")
	}

	var reqUp Request
	headUp := "GET /ws HTTP/1.1\r\nHost: x\r\nConnection: keep-alive\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"
	if err := parseHead([]byte(headUp), &reqUp, defaultLimits()); err != nil {
		t.Fatal(err)
	}
	if !reqUp.Upgrade || reqUp.UpgradeProtocol != "websocket" {
		t.Fatalf("second Connection: Upgrade ignored: upgrade=%v proto=%q", reqUp.Upgrade, reqUp.UpgradeProtocol)
	}

	var req10 Request
	head10 := "GET / HTTP/1.0\r\nConnection: foo\r\nConnection: keep-alive\r\n\r\n"
	if err := parseHead([]byte(head10), &req10, defaultLimits()); err != nil {
		t.Fatal(err)
	}
	if req10.Close {
		t.Fatal("HTTP/1.0 second Connection: keep-alive was ignored")
	}

	var reqExp Request
	headExp := "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 1\r\nExpect: 100-continue\r\nExpect: unknown\r\n\r\n"
	if err := parseHead([]byte(headExp), &reqExp, defaultLimits()); !errors.Is(err, ErrExpectationFailed) {
		t.Fatalf("repeated invalid Expect err = %v, want ErrExpectationFailed", err)
	}
}

func TestParseHeadMalformed(t *testing.T) {
	lim := defaultLimits()
	cases := []struct {
		name string
		head string
		err  error
	}{
		{"no-crlf", "GET / HTTP/1.1", ErrBadRequest},
		{"no-method-space", "GET\r\n\r\n", ErrBadRequest},
		{"no-target", "GET  HTTP/1.1\r\n\r\n", ErrBadRequest},
		{"no-version", "GET /\r\n\r\n", ErrBadRequest},
		{"unsupported-version", "GET / HTTP/9.9\r\n\r\n", ErrHTTPVersionNotSupported},
		{"malformed-version", "GET / HTTP/x.y\r\n\r\n", ErrBadRequest},
		{"control-in-target", "GET /a\x01b HTTP/1.1\r\n\r\n", ErrBadRequest},
		{"space-in-target", "GET /a b HTTP/1.1\r\n\r\n", ErrBadRequest},
		{"invalid-method", "GE T / HTTP/1.1\r\n\r\n", ErrBadRequest},
		{"invalid-method-char", "GE(T / HTTP/1.1\r\n\r\n", ErrBadRequest},
		{"empty-header-key", "GET / HTTP/1.1\r\n: v\r\n\r\n", ErrBadRequest},
		{"invalid-header-key", "GET / HTTP/1.1\r\nX Y: v\r\n\r\n", ErrBadRequest},
		{"no-colon", "GET / HTTP/1.1\r\nBadHeader\r\n\r\n", ErrBadRequest},
		{"incomplete-head", "GET / HTTP/1.1\r\nHost: x\r\n", ErrBadRequest},
		{"bad-pct-hex-path", "POST /api/v1/json/%ZZ HTTP/1.1\r\nHost: x\r\n\r\n", ErrBadRequest},
		{"truncated-pct-1", "GET /api/% HTTP/1.1\r\nHost: x\r\n\r\n", ErrBadRequest},
		{"truncated-pct-2", "GET /api/%2 HTTP/1.1\r\nHost: x\r\n\r\n", ErrBadRequest},
		{"truncated-pct-before-query", "GET /api/%2?a=1 HTTP/1.1\r\nHost: x\r\n\r\n", ErrBadRequest},
		{"fragment-in-path", "GET /api#frag HTTP/1.1\r\nHost: x\r\n\r\n", ErrBadRequest},
		{"fragment-in-query", "GET /api?a=1#frag HTTP/1.1\r\nHost: x\r\n\r\n", ErrBadRequest},
		{"relative-target", "GET foo/bar HTTP/1.1\r\nHost: x\r\n\r\n", ErrBadRequest},
		{"asterisk-with-query", "OPTIONS *?a=1 HTTP/1.1\r\nHost: x\r\n\r\n", ErrBadRequest},
		{"connect-origin-path", "CONNECT /tunnel HTTP/1.1\r\nHost: x\r\n\r\n", ErrBadRequest},
		{"abs-empty-host", "GET http:///path HTTP/1.1\r\nHost: x\r\n\r\n", ErrBadRequest},
		{"abs-empty-host-query", "GET http://?a=1 HTTP/1.1\r\nHost: x\r\n\r\n", ErrBadRequest},
		{"abs-userinfo", "GET http://user@example.com/a HTTP/1.1\r\nHost: example.com\r\n\r\n", ErrBadRequest},
		{"abs-bad-pct-path", "GET http://example.com/%ZZ HTTP/1.1\r\nHost: example.com\r\n\r\n", ErrBadRequest},
		{"abs-bad-pct-host", "GET http://exam%ZZple.com/a HTTP/1.1\r\nHost: example.com\r\n\r\n", ErrBadRequest},
		{"abs-fragment", "GET http://example.com/a#f HTTP/1.1\r\nHost: example.com\r\n\r\n", ErrBadRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var req Request
			if err := parseHead([]byte(c.head), &req, lim); !errors.Is(err, c.err) {
				t.Fatalf("err = %v, want %v", err, c.err)
			}
		})
	}

	// Valid absolute-form with uppercase scheme, percent-encoded path, and noisy query.
	var absReq Request
	if err := parseHead([]byte("GET HTTP://example.com:8080/a%20b?bad=%ZZ&ok=1! HTTP/1.1\r\nHost: example.com:8080\r\n\r\n"), &absReq, lim); err != nil {
		t.Fatalf("uppercase absolute-form err = %v", err)
	}
	if string(absReq.URI.Scheme) != "http" || string(absReq.URI.Host) != "example.com:8080" ||
		string(absReq.URI.Path) != "/a%20b" || !absReq.pathHasPct {
		t.Fatalf("parsed absReq = %+v pathHasPct=%v", absReq.URI, absReq.pathHasPct)
	}
}

func TestParseContentLengthEdges(t *testing.T) {
	cases := []struct {
		in   string
		want int64
		err  error
	}{
		{"0", 0, nil},
		{"  42  ", 42, nil},
		{"7, 7", 7, nil},
		{"7,8", 0, ErrSmuggling},
		{"", 0, ErrBadRequest},
		{"5,", 0, ErrBadRequest},
		{"5, ", 0, ErrBadRequest},
		{",5", 0, ErrBadRequest},
		{"5,,6", 0, ErrBadRequest},
		{"-5", 0, ErrBadRequest},
		{"abc", 0, ErrBadRequest},
		{"99999999999999999999999999", 0, ErrBadRequest}, // overflow
	}
	for _, c := range cases {
		n, err := parseContentLength([]byte(c.in))
		if !errors.Is(err, c.err) || (c.err == nil && n != c.want) {
			t.Errorf("parseContentLength(%q) = %d,%v want %d,%v", c.in, n, err, c.want, c.err)
		}
	}
}

func TestTokenAndOWS(t *testing.T) {
	// All RFC 9110 token special characters are valid in a header key.
	var req Request
	head := "GET / HTTP/1.1\r\nHost: x\r\nX!#$%&'*+-.^_`|~: v\r\n\r\n"
	if err := parseHead([]byte(head), &req, defaultLimits()); err != nil {
		t.Fatalf("token chars rejected: %v", err)
	}
	if req.Header.Get("X!#$%&'*+-.^_`|~") != "v" {
		t.Fatal("token-char header not parsed")
	}
	// OWS (spaces/tabs) around a value is trimmed.
	var req2 Request
	parseHead([]byte("GET / HTTP/1.1\r\nHost: x\r\nX: \t value \t\r\n\r\n"), &req2, defaultLimits())
	if req2.Header.Get("X") != "value" {
		t.Fatalf("OWS trim = %q", req2.Header.Get("X"))
	}
	// Connection with multiple tokens.
	var req3 Request
	parseHead([]byte("GET / HTTP/1.1\r\nHost: x\r\nConnection: keep-alive, close\r\n\r\n"), &req3, defaultLimits())
	if !req3.Close {
		t.Fatal("close token in list not detected")
	}
	if !containsToken([]byte("a, b ,c"), "b") || containsToken([]byte("a,b"), "d") {
		t.Fatal("containsToken edge")
	}
	if !validToken([]byte("abc")) || validToken([]byte("")) || validToken([]byte("a b")) {
		t.Fatal("validToken edge")
	}
	if validTarget([]byte("/a\x7f")) || !validTarget([]byte("/ok")) {
		t.Fatal("validTarget edge")
	}
}

func FuzzParseHead(f *testing.F) {
	f.Add([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"))
	f.Add([]byte("POST / HTTP/1.1\r\nContent-Length: 5\r\nTransfer-Encoding: chunked\r\n\r\n"))
	f.Add([]byte("POST / HTTP/1.1\r\nTransfer-Encoding: chunked\r\n\r\n"))
	f.Add([]byte("GET / HTTP/1.1\r\nX: a\r\n b\r\n\r\n"))
	f.Fuzz(func(t *testing.T, head []byte) {
		var req Request
		// Must never panic; errors are fine.
		_ = parseHead(head, &req, defaultLimits())
	})
}

func FuzzParseHeadStreaming(f *testing.F) {
	seeds := []string{
		"GET / HTTP/1.1\r\nHost: x\r\n\r\n",
		"GET /path?a=1&b=2 HTTP/1.1\r\nHost: example.com\r\nConnection: keep-alive\r\n\r\nGET /next HTTP/1.1\r\nHost: x\r\n\r\n",
		"POST /upload HTTP/1.1\r\nHost: x\r\nContent-Length: 12\r\nExpect: 100-continue\r\n\r\nhello world!",
		"POST /stream HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n0\r\n\r\n",
		"GET /ws HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n",
		"CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n",
		"OPTIONS * HTTP/1.1\r\nHost: x\r\n\r\n",
		"GET / HTTP/1.0\r\nConnection: keep-alive\r\n\r\n",
		"POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 5, 5\r\n\r\n",
		"POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 5,\r\n\r\n",
		"POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 5\r\nTransfer-Encoding: chunked\r\n\r\n",
		"GET / HTTP/1.1\r\nHost: x\r\nX-Space : val\r\n\r\n",
		"GET / HTTP/1.1\r\nHost: x\r\nX-Fold: a\r\n b\r\n\r\n",
		"GET / HTTP/1.1\nHost: x\n\n",
	}
	for _, s := range seeds {
		f.Add([]byte(s), uint8(1), uint16(512))
		f.Add([]byte(s), uint8(7), uint16(64))
	}
	f.Fuzz(func(t *testing.T, buf []byte, stepRaw uint8, maxHdrRaw uint16) {
		step := int(stepRaw)%32 + 1
		maxHdr := int(maxHdrRaw)%4096 + 16
		lim := limits{maxHeaderBytes: maxHdr, maxHeaderCount: 32, maxURILen: 256}

		var refReq Request
		refConsumed, refComplete, refErr := tryParseHead(buf, &refReq, lim)
		if refComplete {
			if refErr != nil {
				t.Fatalf("complete=true with non-nil err=%v", refErr)
			}
			if refConsumed <= 0 || refConsumed > len(buf) || refConsumed > lim.maxHeaderBytes {
				t.Fatalf("invalid refConsumed=%d (len=%d maxHdr=%d)", refConsumed, len(buf), lim.maxHeaderBytes)
			}
		}

		// Feed incrementally in step-sized increments up to len(buf).
		var incReq Request
		var incConsumed int
		var incComplete bool
		var incErr error
		for n := 0; n <= len(buf); {
			incReq = Request{}
			incConsumed, incComplete, incErr = tryParseHead(buf[:n], &incReq, lim)
			if incErr != nil || incComplete {
				break
			}
			if n == len(buf) {
				break
			}
			n += step
			if n > len(buf) {
				n = len(buf)
			}
		}

		if refComplete {
			if incErr != nil || !incComplete {
				t.Fatalf("full pass completed (consumed=%d) but streaming got complete=%v err=%v", refConsumed, incComplete, incErr)
			}
			if incConsumed != refConsumed {
				t.Fatalf("consumed mismatch: streaming=%d full=%d", incConsumed, refConsumed)
			}
			if incReq.Method != refReq.Method ||
				incReq.ProtoMajor != refReq.ProtoMajor ||
				incReq.ProtoMinor != refReq.ProtoMinor ||
				!bytes.Equal(incReq.URI.Raw, refReq.URI.Raw) ||
				!bytes.Equal(incReq.URI.Path, refReq.URI.Path) ||
				!bytes.Equal(incReq.URI.RawQuery, refReq.URI.RawQuery) ||
				incReq.ContentLength != refReq.ContentLength ||
				incReq.Chunked != refReq.Chunked ||
				incReq.Close != refReq.Close ||
				incReq.ExpectContinue != refReq.ExpectContinue ||
				incReq.Upgrade != refReq.Upgrade ||
				incReq.UpgradeProtocol != refReq.UpgradeProtocol ||
				incReq.Header.Len() != refReq.Header.Len() {
				t.Fatalf("parsed request mismatch between streaming and full pass")
			}
		} else if refErr != nil {
			if incComplete {
				t.Fatalf("full pass errored (%v) but streaming completed (consumed=%d)", refErr, incConsumed)
			}
			if incErr == nil {
				t.Fatalf("full pass errored (%v) but streaming returned nil error", refErr)
			}
		} else {
			if incComplete || incErr != nil {
				t.Fatalf("full pass incomplete/nil-err but streaming got complete=%v err=%v", incComplete, incErr)
			}
		}
	})
}
