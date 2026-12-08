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
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/urpc/uio"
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
		{"10 \t", 0, false},   // trailing OWS without chunk-ext ';' is rejected (RFC 9112 §7.1)
		{"  10 \t", 0, false}, // leading OWS before chunk-size is rejected (RFC 9112 §7.1)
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

// Trailers outlive the read that ends their body. A body that arrives over
// several reads is gathered into a pooled block, and reading its last line
// returns that block to the pool, so the trailer fields must not view it: here
// the handler reuses pooled buffers before it looks at them, as another
// connection's reads could at any moment.
func TestChunkedTrailersOutliveTheirBlock(t *testing.T) {
	got := make(chan string, 1)
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		for size := 64; size <= 64<<10; size *= 2 {
			for range 4 {
				b := uio.AcquireBuffer(size)
				p := b.AvailableBuffer()[:size]
				for i := range p {
					p[i] = 'Z'
				}
				b.CommitWrite(size)
				uio.ReleaseBuffer(b)
			}
		}
		got <- r.Trailer.Get("X-Check")
		w.WriteHeader(StatusNoContent)
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\nTrailer: X-Check\r\n\r\n")
	fmt.Fprintf(c, "200\r\n%s\r\n", strings.Repeat("a", 0x200))
	time.Sleep(100 * time.Millisecond) // the rest arrives on a later read
	fmt.Fprintf(c, "0\r\nX-Check: trailer-value-0123456789\r\n\r\n")
	resp := readResp(t, br, "POST")
	io.ReadAll(resp.Body)
	if v := <-got; v != "trailer-value-0123456789" {
		t.Fatalf("trailer read after the body = %q, want trailer-value-0123456789", v)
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

// A body of many one-byte chunks arrives whole: the completeness walk resumes
// where it stopped rather than rescanning every chunk on each arrival.
func TestChunkedTinyChunks(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			w.WriteHeader(StatusBadRequest)
			return
		}
		fmt.Fprintf(w, "%d", n)
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	const chunks = 100_000
	var b bytes.Buffer
	b.WriteString("POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
	for range chunks {
		b.WriteString("1\r\nX\r\n")
	}
	b.WriteString("0\r\n\r\n")
	go func() { _, _ = c.Write(b.Bytes()) }()
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != fmt.Sprint(chunks) {
		t.Fatalf("status %d body %q, want 200 %d", resp.StatusCode, body, chunks)
	}
}

// A chunk-size line longer than maxChunkLine is refused with 400, whether its
// CRLF arrived or the line is still going.
func TestChunkSizeLineTooLong(t *testing.T) {
	ext := strings.Repeat("x", maxChunkLine)
	for _, tail := range []string{
		"5;" + ext + "\r\nhello\r\n0\r\n\r\n", // complete
		"5;" + ext,                            // no CRLF yet
	} {
		addr := startServer(t, echoHandler(), Options{})
		c, br := dial(t, addr)
		fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n%s", tail)
		resp := readResp(t, br, "POST")
		io.ReadAll(resp.Body)
		if resp.StatusCode != 400 {
			t.Fatalf("status = %d, want 400 (chunk-size line of %d bytes)", resp.StatusCode, len(tail))
		}
	}
}

// A trailer section longer than MaxHeaderBytes is refused with 431, as an
// oversized head is.
func TestChunkedTrailerTooLarge(t *testing.T) {
	addr := startServer(t, echoHandler(), Options{MaxHeaderBytes: 1024})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n"+
		"4\r\nabcd\r\n0\r\nX-Checksum: %s\r\n\r\n", strings.Repeat("a", 2048))
	resp := readResp(t, br, "POST")
	io.ReadAll(resp.Body)
	if resp.StatusCode != 431 {
		t.Fatalf("status = %d, want 431 (trailer section over MaxHeaderBytes)", resp.StatusCode)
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

// An inline chunked body far past the pooled block size does not re-copy
// itself on every read: gathering its room geometrically keeps the copies —
// and the allocations of blocks the pool does not take — within a few times
// the body, where an exact-sized gather every read cost dozens of times it.
func TestInlineChunkedLargeBodyBoundedCopies(t *testing.T) {
	const size = 32 << 20
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		fmt.Fprintf(w, "%d", n)
	})
	addr := startServer(t, h, Options{MaxBodyBytes: 64 << 20})
	c, br := dial(t, addr)
	_ = c.SetDeadline(time.Now().Add(120 * time.Second))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	go func() {
		fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
		chunk := make([]byte, 64<<10)
		for sent := 0; sent < size; sent += len(chunk) {
			fmt.Fprintf(c, "%x\r\n", len(chunk))
			_, _ = c.Write(chunk)
			_, _ = io.WriteString(c, "\r\n")
		}
		_, _ = io.WriteString(c, "0\r\n\r\n")
	}()
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	runtime.ReadMemStats(&after)
	if string(body) != fmt.Sprint(size) {
		t.Fatalf("body = %q, want %d", body, size)
	}
	if grown := int64(after.TotalAlloc - before.TotalAlloc); grown > 8*size {
		t.Fatalf("%d MiB chunked body allocated %d MiB server-side: the whole body re-gathered on every read", size>>20, grown>>20)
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
