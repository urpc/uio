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
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
)

func TestHeaderSetGetDel(t *testing.T) {
	var h Header
	h.Set("Content-Type", "text/plain")
	h.Add("X-Multi", "a")
	h.Add("X-Multi", "b")
	if h.Len() != 3 {
		t.Fatalf("Len = %d", h.Len())
	}
	if h.Get("content-type") != "text/plain" {
		t.Fatalf("case-insensitive Get = %q", h.Get("content-type"))
	}
	vals := h.Values("x-multi")
	if len(vals) != 2 || vals[0] != "a" || vals[1] != "b" {
		t.Fatalf("Values = %v", vals)
	}
	if v, ok := h.Lookup("X-MULTI"); !ok || string(v) != "a" {
		t.Fatalf("Lookup = %q %v", v, ok)
	}
	if _, ok := h.Lookup("absent"); ok {
		t.Fatal("Lookup absent should be false")
	}
	if h.Get("absent") != "" {
		t.Fatal("Get absent should be empty")
	}
	h.Set("X-Multi", "c") // replaces both
	if h.Values("X-Multi")[0] != "c" || len(h.Values("X-Multi")) != 1 {
		t.Fatalf("Set replace = %v", h.Values("X-Multi"))
	}
	h.Del("x-multi")
	if h.Len() != 1 {
		t.Fatalf("after Del Len = %d", h.Len())
	}
	count := 0
	for range h.All() {
		count++
	}
	if count != 1 {
		t.Fatalf("All count = %d", count)
	}
	stopped := 0
	for range h.All() {
		stopped++
		break
	}
	if stopped != 1 {
		t.Fatalf("All early stop count = %d", stopped)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		for k, v := range h.All() {
			if len(k)+len(v) == -1 {
				break
			}
		}
	}); allocs != 0 {
		t.Fatalf("Header.All allocs = %v, want 0", allocs)
	}
	h.reset()
	if h.Len() != 0 {
		t.Fatalf("reset Len = %d", h.Len())
	}
}

func TestHeaderAllMutationDuringIteration(t *testing.T) {
	// 1. Deleting every header (including duplicate keys) inside range h.All()
	//    must neither panic nor skip shifted entries.
	var h Header
	h.Add("X-One", "1")
	h.Add("X-Dup", "a")
	h.Add("X-Dup", "b")
	h.Add("X-Two", "2")
	h.Add("X-Three", "3")

	var deletedOrder []string
	for k := range h.All() {
		key := string(k)
		deletedOrder = append(deletedOrder, key)
		h.Del(key)
	}
	if h.Len() != 0 {
		t.Fatalf("expected empty Header after deleting all in All(), remaining=%d", h.Len())
	}
	if !slices.Equal(deletedOrder, []string{"X-One", "X-Dup", "X-Two", "X-Three"}) {
		t.Fatalf("unexpected visit order during delete-all: %v", deletedOrder)
	}

	// 2. Deleting an earlier already-visited field (including multiple duplicate
	//    entries before the cursor) must shift the cursor left without re-visiting
	//    the current field or skipping the next field.
	h.Add("X-Early", "e1")
	h.Add("X-Early", "e2")
	h.Add("X-Mid", "m")
	h.Add("X-Tail", "t")

	var seen []string
	for k, v := range h.All() {
		key := string(k)
		seen = append(seen, key+"="+string(v))
		if key == "X-Mid" {
			h.Del("X-Early")
		}
	}
	if !slices.Equal(seen, []string{"X-Early=e1", "X-Early=e2", "X-Mid=m", "X-Tail=t"}) {
		t.Fatalf("unexpected visit sequence when deleting earlier key: %v", seen)
	}
	if h.Len() != 2 || h.Get("X-Mid") != "m" || h.Get("X-Tail") != "t" {
		t.Fatalf("unexpected surviving headers: len=%d", h.Len())
	}

	// 3. Updating the current key in place via Set (case change) during All().
	var seenSet []string
	for k := range h.All() {
		key := string(k)
		seenSet = append(seenSet, key)
		if key == "X-Mid" {
			h.Set(strings.ToLower(key), "m2")
		}
	}
	if !slices.Equal(seenSet, []string{"X-Mid", "X-Tail"}) || h.Get("X-Mid") != "m2" {
		t.Fatalf("unexpected in-place Set during All(): seen=%v val=%q", seenSet, h.Get("X-Mid"))
	}
}

func TestEqualFold(t *testing.T) {
	cases := []struct {
		b    string
		s    string
		want bool
	}{
		{"Content-Length", "content-length", true},
		{"ABC", "abc", true},
		{"abc", "abd", false},
		{"ab", "abc", false},
		{"", "", true},
	}
	for _, c := range cases {
		if got := equalFold([]byte(c.b), c.s); got != c.want {
			t.Errorf("equalFold(%q,%q)=%v", c.b, c.s, got)
		}
	}
}

// parseURI splits a request-target into its forms (RFC 9112 §3.2) for unit and
// fuzz tests that construct synthetic Requests without going through parseHead.
func parseURI(raw []byte, method string) URI {
	u := URI{Raw: raw}
	if len(raw) > 0 && raw[0] == '/' && method != MethodConnect {
		if q := bytes.IndexByte(raw, '?'); q >= 0 {
			u.Path, u.RawQuery = raw[:q], raw[q+1:]
		} else {
			u.Path = raw
		}
		return u
	}
	if method == MethodConnect {
		u.Host = raw
		return u
	}
	if scheme, rest, ok := splitAbsoluteHTTP(raw); ok {
		u.Scheme = scheme
		q := bytes.IndexByte(rest, '?')
		j := bytes.IndexByte(rest, '/')
		if j >= 0 && (q < 0 || j < q) {
			u.Host = rest[:j]
			if q >= 0 {
				u.Path, u.RawQuery = rest[j:q], rest[q+1:]
			} else {
				u.Path = rest[j:]
			}
		} else if q >= 0 {
			u.Host = rest[:q]
			u.Path = slashPath
			u.RawQuery = rest[q+1:]
		} else {
			u.Host = rest
			u.Path = slashPath
		}
		return u
	}
	if len(raw) == 1 && raw[0] == '*' {
		u.Path = raw
		return u
	}
	if q := bytes.IndexByte(raw, '?'); q >= 0 {
		u.Path, u.RawQuery = raw[:q], raw[q+1:]
	} else {
		u.Path = raw
	}
	return u
}

func TestParseURIForms(t *testing.T) {
	var emptyHdr Header
	emptyHdr.Del("Content-Length")
	if emptyHdr.flags != 0 {
		t.Fatalf("Del on empty Header dirtied flags: %#x", emptyHdr.flags)
	}
	emptyHdr.Set("Content-Length", "5")
	emptyHdr.Del("X-Missing")
	if emptyHdr.flags&hdrDeleted != 0 {
		t.Fatalf("Del of absent key falsely set hdrDeleted: %#x", emptyHdr.flags)
	}
	emptyHdr.Del("Content-Length")
	if emptyHdr.flags != 0 {
		t.Fatalf("Del emptying Header left non-zero flags: %#x", emptyHdr.flags)
	}
	cases := []struct {
		method, target, path, host, scheme, query string
	}{
		{"GET", "/a/b?x=1", "/a/b", "", "", "x=1"},
		{"GET", "/plain", "/plain", "", "", ""},
		{"GET", "http://host/a?x=1", "/a", "host", "http", "x=1"},
		{"GET", "HTTP://host/a?x=1", "/a", "host", "http", "x=1"},
		{"GET", "HTTPS://host:8443/", "/", "host:8443", "https", ""},
		{"GET", "https://host:8443/", "/", "host:8443", "https", ""},
		{"GET", "http://host", "/", "host", "http", ""},
		{"GET", "http://example.com?a=1/b", "/", "example.com", "http", "a=1/b"},
		{"GET", "http://example.com?", "/", "example.com", "http", ""},
		{"GET", "http://?a=1", "/", "", "http", "a=1"},
		{"CONNECT", "host:443", "", "host:443", "", ""},
		{"OPTIONS", "*", "*", "", "", ""},
		{"GET", "*/.?", "*/.", "", "", ""},
		{"GET", "*/foo?x=1", "*/foo", "", "", "x=1"},
		{"GET", "*?a=1", "*", "", "", "a=1"},
		{"OPTIONS", "*?a=1", "*", "", "", "a=1"},
	}
	for _, c := range cases {
		u := parseURI([]byte(c.target), c.method)
		if string(u.Path) != c.path || string(u.Host) != c.host || string(u.Scheme) != c.scheme || string(u.RawQuery) != c.query {
			t.Errorf("%s %s: path=%q host=%q scheme=%q query=%q", c.method, c.target, u.Path, u.Host, u.Scheme, u.RawQuery)
		}
	}
}

// Header methods exercised on a real parsed request via the handler.
func TestRequestHeaderMethods(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		if r.Header.Len() != 3 {
			t.Errorf("Len = %d", r.Header.Len())
		}
		if got := r.Header.Get("X-Multi"); got != "a" {
			t.Errorf("Get first = %q", got)
		}
		vals := r.Header.Values("X-Multi")
		if len(vals) != 2 || vals[0] != "a" || vals[1] != "b" {
			t.Errorf("Values = %v", vals)
		}
		if _, ok := r.Header.Lookup("x-multi"); !ok {
			t.Error("case-insensitive Lookup failed")
		}
		if r.Context() == nil {
			t.Error("Context nil")
		}
		count := 0
		for range r.Header.All() {
			count++
		}
		if count != 3 {
			t.Errorf("All count = %d", count)
		}
		w.WriteHeader(200)
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\nX-Multi: a\r\nX-Multi: b\r\n\r\n")
	resp := readResp(t, br, "GET")
	io.ReadAll(resp.Body)
}

func TestZeroCopyConversions(t *testing.T) {
	if b2s(nil) != "" || b2s([]byte{}) != "" {
		t.Fatal("b2s empty should be empty string")
	}
	if b2s([]byte("abc")) != "abc" {
		t.Fatal("b2s round-trip")
	}
	if len(s2b("")) != 0 {
		t.Fatal("s2b empty should be empty slice")
	}
	if string(s2b("abc")) != "abc" {
		t.Fatal("s2b round-trip")
	}
}

// An empty header value parses and round-trips (zero-copy empty branches).
func TestEmptyHeaderValue(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		if v, ok := r.Header.Lookup("X-Empty"); !ok || len(v) != 0 {
			t.Errorf("X-Empty = %q ok=%v", v, ok)
		}
		if r.Header.Get("X-Empty") != "" {
			t.Error("Get empty")
		}
		w.Header().Set("X-Empty-Out", "")
		w.WriteHeader(200)
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\nX-Empty:\r\n\r\n")
	resp := readResp(t, br, "GET")
	io.ReadAll(resp.Body)
	if _, ok := resp.Header["X-Empty-Out"]; !ok {
		t.Fatal("empty response header missing")
	}
}
