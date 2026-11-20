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
	"strings"
	"testing"
)

func TestParseHex(t *testing.T) {
	cases := []struct {
		in   string
		want int64
		ok   bool
	}{
		{"0", 0, true},
		{"1a", 26, true},
		{"FF", 255, true},
		{"ff", 255, true},
		{"AbC", 0xabc, true},
		{"  10 \t", 16, true},
		{"", 0, false},
		{"   ", 0, false},
		{"gg", 0, false},
		{"12g", 0, false},
		{"ffffffffffffffffffff", 0, false}, // overflow
	}
	for _, c := range cases {
		n, ok := parseHex([]byte(c.in))
		if ok != c.ok || (ok && n != c.want) {
			t.Errorf("parseHex(%q) = %d,%v want %d,%v", c.in, n, ok, c.want, c.ok)
		}
	}
}

func TestChunkedComplete(t *testing.T) {
	cases := []struct {
		name string
		buf  string
		ok   bool
	}{
		{"simple", "5\r\nhello\r\n0\r\n\r\n", true},
		{"multi", "5\r\nhello\r\n6\r\n world\r\n0\r\n\r\n", true},
		{"extension", "5;ext=val\r\nhello\r\n0\r\n\r\n", true},
		{"trailers", "5\r\nhello\r\n0\r\nX-T: v\r\n\r\n", true},
		{"incomplete-data", "5\r\nhel", false},
		{"incomplete-no-zero", "5\r\nhello\r\n", false},
		{"incomplete-trailer", "5\r\nhello\r\n0\r\nX-T: v\r\n", false},
		{"empty-body", "0\r\n\r\n", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			n, ok := chunkedComplete([]byte(c.buf))
			if ok != c.ok {
				t.Fatalf("chunkedComplete(%q) ok=%v want %v", c.buf, ok, c.ok)
			}
			if ok && n != len(c.buf) {
				t.Fatalf("chunkedComplete(%q) = %d want %d", c.buf, n, len(c.buf))
			}
		})
	}
}

// A chunked request with extensions and trailers: body decodes, trailer captured.
func TestChunkedRequestExtensionsTrailers(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("X-Trailer", r.Trailer.Get("X-Checksum"))
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
		w.Write(body)
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
	fmt.Fprintf(c, "5;name=val\r\nhello\r\n6\r\n world\r\n0\r\nX-Checksum: sum123\r\n\r\n")
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "hello world" {
		t.Fatalf("body = %q", body)
	}
	if resp.Header.Get("X-Trailer") != "sum123" {
		t.Fatalf("trailer = %q", resp.Header.Get("X-Trailer"))
	}
}

// Many small chunks reassemble correctly.
func TestChunkedManySmallChunks(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
		w.Write(body)
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
	want := ""
	for i := 0; i < 20; i++ {
		ch := fmt.Sprintf("%c", 'a'+i%26)
		fmt.Fprintf(c, "1\r\n%s\r\n", ch)
		want += ch
	}
	fmt.Fprintf(c, "0\r\n\r\n")
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != want {
		t.Fatalf("body = %q want %q", body, want)
	}
}

// A large content-length body spanning multiple inbound chunks (sync path).
func TestLargeSyncBody(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		body, _ := io.ReadAll(r.Body)
		sum := 0
		for _, b := range body {
			sum += int(b)
		}
		w.Header().Set("Content-Length", "32")
		fmt.Fprintf(w, "%d:%d", len(body), sum)
	})
	addr := startServer(t, h, Options{MaxBodyBytes: 1 << 20})
	c, br := dial(t, addr)
	payload := bytes.Repeat([]byte("abcdefghij"), 30000) // 300 KB
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", len(payload))
	c.Write(payload)
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	wantSum := 0
	for _, b := range payload {
		wantSum += int(b)
	}
	if string(body) != fmt.Sprintf("%d:%d", len(payload), wantSum) {
		t.Fatalf("large sync body = %q", body)
	}
}

// A large chunked body spanning multiple inbound chunks.
func TestLargeChunkedBody(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Length", "16")
		fmt.Fprintf(w, "%d", len(body))
	})
	addr := startServer(t, h, Options{MaxBodyBytes: 1 << 20})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
	tile := strings.Repeat("z", 4096)
	total := 0
	for i := 0; i < 60; i++ { // 240 KB across many chunks
		fmt.Fprintf(c, "%x\r\n%s\r\n", len(tile), tile)
		total += len(tile)
	}
	fmt.Fprintf(c, "0\r\n\r\n")
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != fmt.Sprintf("%d", total) {
		t.Fatalf("large chunked body = %q want %d", body, total)
	}
}

// A forbidden framing field in the trailer section is refused with 400 before
// the handler runs (trailer smuggling).
func TestTrailerSmugglingRejected(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n"+
		"4\r\nabcd\r\n0\r\nContent-Length: 99\r\n\r\n")
	resp := readResp(t, br, "POST")
	io.ReadAll(resp.Body)
	if resp.StatusCode != 400 {
		t.Fatalf("status = %d, want 400 (forbidden framing trailer)", resp.StatusCode)
	}
}

// An obs-fold trailer line is refused (the head parser rejects obs-fold too).
func TestTrailerObsFoldRejected(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n"+
		"4\r\nabcd\r\n0\r\nX-Foo: bar\r\n baz\r\n\r\n")
	resp := readResp(t, br, "POST")
	io.ReadAll(resp.Body)
	if resp.StatusCode != 400 {
		t.Fatalf("status = %d, want 400 (obs-fold trailer)", resp.StatusCode)
	}
}

// A legitimate trailer still reaches the handler.
func TestTrailerValid(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("X-Got-Trailer", r.Trailer.Get("X-Checksum"))
		_, _ = w.WriteString("ok")
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\nTrailer: X-Checksum\r\n\r\n"+
		"4\r\nabcd\r\n0\r\nX-Checksum: abc123\r\n\r\n")
	resp := readResp(t, br, "POST")
	io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || resp.Header.Get("X-Got-Trailer") != "abc123" {
		t.Fatalf("status=%d trailer=%q, want 200 abc123", resp.StatusCode, resp.Header.Get("X-Got-Trailer"))
	}
}

func TestCheckTrailerLine(t *testing.T) {
	cases := []struct {
		line    string
		wantErr bool
	}{
		{"X-Checksum: abc", false},
		{"Content-Length: 5", true},
		{"Transfer-Encoding: chunked", true},
		{"Host: x", true},
		{" obs-fold: yes", true},
		{"Bad-Key : spaced", true},
		{"Bad\rKey: v", true},
		{"X: a\x01b", true},
		{"NoColon", true},
	}
	for _, tc := range cases {
		err := checkTrailerLine([]byte(tc.line))
		if (err != nil) != tc.wantErr {
			t.Errorf("checkTrailerLine(%q) err=%v wantErr=%v", tc.line, err, tc.wantErr)
		}
	}
}
