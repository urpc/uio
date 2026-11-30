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
	"math/rand/v2"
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

func TestChunkScan(t *testing.T) {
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
		{"bad-size", "5x\r\nhello\r\n0\r\n\r\n", false},
		{"bad-data-terminator", "5\r\nhelloXX0\r\n\r\n", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// At once, and then a byte at a time: the walk must reach the same
			// conclusion whichever way the body arrives.
			var whole chunkScan
			end, done, err := whole.advance([]byte(c.buf), 1<<10)
			if err != nil || done != c.ok || (done && end != len(c.buf)) {
				t.Fatalf("advance(%q) = %d,%v,%v want ok=%v end=%d", c.buf, end, done, err, c.ok, len(c.buf))
			}
			var bytewise chunkScan
			for k := 1; k <= len(c.buf); k++ {
				end, done, err = bytewise.advance([]byte(c.buf[:k]), 1<<10)
				if err != nil || done {
					break
				}
			}
			if err != nil || done != c.ok || (done && end != len(c.buf)) {
				t.Fatalf("bytewise advance(%q) = %d,%v,%v want ok=%v end=%d", c.buf, end, done, err, c.ok, len(c.buf))
			}
		})
	}
}

// chunkedCompleteOracle is the rescanning completeness check chunkScan
// replaced, kept as the reference its conclusions must match: it walks the
// whole prefix every time, with no bound on a line.
func chunkedCompleteOracle(buf []byte) (int, bool) {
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
		if buf[off+int(size)] != '\r' || buf[off+int(size)+1] != '\n' {
			return 0, false
		}
		off += int(size) + 2
	}
}

// checkChunkScan feeds buf to a chunkScan in prefixes step bytes apart and
// compares every conclusion with the oracle's on the same prefix. A walk may
// fail only where the oracle has no bound: a chunk-size line longer than
// maxChunkLine, or a trailer section longer than maxTrailer.
func checkChunkScan(t *testing.T, buf []byte, step, maxTrailer int) {
	t.Helper()
	var s chunkScan
	for k := min(step, len(buf)); ; k = min(k+step, len(buf)) {
		end, done, err := s.advance(buf[:k], maxTrailer)
		switch err {
		case nil:
		case ErrChunked:
			// s.off is where the failing line starts.
			i := bytes.Index(buf[s.off:k], crlf)
			if !(i > maxChunkLine || (i < 0 && k-s.off > maxChunkLine+1)) {
				t.Fatalf("prefix %d of %q: ErrChunked with the chunk-size line at %d within bounds", k, buf, s.off)
			}
			return
		case ErrHeaderTooLarge:
			if s.trailers == 0 || k-s.trailers <= maxTrailer {
				t.Fatalf("prefix %d of %q: ErrHeaderTooLarge with the trailer section within bounds", k, buf)
			}
			return
		default:
			t.Fatalf("prefix %d of %q: unexpected error %v", k, buf, err)
		}
		oend, ook := chunkedCompleteOracle(buf[:k])
		if done != ook || (done && end != oend) {
			t.Fatalf("prefix %d of %q: walk %d,%v, oracle %d,%v", k, buf, end, done, oend, ook)
		}
		if done || k == len(buf) {
			return
		}
	}
}

// Generated bodies — well formed, truncated, corrupted, with extensions and
// trailers — reach the oracle's conclusions however they are split.
func TestChunkScanMatchesOracle(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	for n := range 3000 {
		var b bytes.Buffer
		for range rng.IntN(6) {
			size := rng.IntN(40)
			if size == 0 {
				size = 1
			}
			fmt.Fprintf(&b, "%x", size)
			if rng.IntN(4) == 0 {
				b.WriteString(";ext=v")
			}
			b.WriteString("\r\n")
			b.Write(bytes.Repeat([]byte{'a' + byte(n%26)}, size))
			b.WriteString("\r\n")
		}
		b.WriteString("0\r\n")
		for range rng.IntN(3) {
			fmt.Fprintf(&b, "X-T%d: %s\r\n", n, strings.Repeat("v", rng.IntN(30)))
		}
		b.WriteString("\r\n")
		if rng.IntN(3) == 0 {
			b.WriteString("GET / HTTP/1.1\r\n") // a pipelined request behind the body
		}
		buf := b.Bytes()
		switch rng.IntN(4) {
		case 0: // truncated
			buf = buf[:rng.IntN(len(buf)+1)]
		case 1: // one byte corrupted
			buf[rng.IntN(len(buf))] = byte(rng.IntN(256))
		}
		for _, step := range []int{1, 2, 3, 7, 64, len(buf) + 1} {
			checkChunkScan(t, buf, max(step, 1), 1+rng.IntN(64))
		}
	}
}

// The walk resumes where it stopped: across a body of a million one-byte
// chunks arriving 64 KiB at a time, the bytes it examines stay within twice the
// body, where rescanning from the start examined each prefix in full.
func TestChunkScanWalksOnce(t *testing.T) {
	var b bytes.Buffer
	for range 1_000_000 {
		b.WriteString("1\r\nX\r\n")
	}
	b.WriteString("0\r\n\r\n")
	buf := b.Bytes()
	var s chunkScan
	examined := 0
	for k := 64 << 10; ; k = min(k+64<<10, len(buf)) {
		examined += k - s.off
		end, done, err := s.advance(buf[:k], 1<<10)
		if err != nil {
			t.Fatal(err)
		}
		if done {
			if end != len(buf) {
				t.Fatalf("end %d want %d", end, len(buf))
			}
			break
		}
		if k == len(buf) {
			t.Fatal("never completed")
		}
	}
	if examined > 2*len(buf) {
		t.Fatalf("examined %d bytes of a %d-byte body", examined, len(buf))
	}
}

// A chunk-size line is bounded whether or not its CRLF has arrived; a trailer
// section is bounded by its own length.
func TestChunkScanBounds(t *testing.T) {
	long := "5;" + strings.Repeat("x", maxChunkLine) + "\r\nhello\r\n0\r\n\r\n"
	var s chunkScan
	if _, _, err := s.advance([]byte(long), 1<<10); err != ErrChunked {
		t.Fatalf("complete overlong line: %v", err)
	}
	s = chunkScan{}
	if _, _, err := s.advance([]byte(long[:maxChunkLine+2]), 1<<10); err != ErrChunked {
		t.Fatalf("incomplete overlong line: %v", err)
	}
	exact := "5;" + strings.Repeat("x", maxChunkLine-2) + "\r\nhello\r\n0\r\n\r\n"
	s = chunkScan{}
	if end, done, err := s.advance([]byte(exact), 1<<10); err != nil || !done || end != len(exact) {
		t.Fatalf("line at the bound: %d,%v,%v", end, done, err)
	}
	trailer := "1\r\nX\r\n0\r\nX-A: " + strings.Repeat("a", 100) + "\r\n\r\n"
	s = chunkScan{}
	if _, _, err := s.advance([]byte(trailer), 64); err != ErrHeaderTooLarge {
		t.Fatalf("long trailer section: %v", err)
	}
	s = chunkScan{}
	if end, done, err := s.advance([]byte(trailer), 1<<10); err != nil || !done || end != len(trailer) {
		t.Fatalf("trailer section within bound: %d,%v,%v", end, done, err)
	}
}

func FuzzChunkScan(f *testing.F) {
	for _, seed := range []string{
		"5\r\nhello\r\n0\r\n\r\n",
		"5;ext=val\r\nhello\r\n6\r\n world\r\n0\r\nX-T: v\r\n\r\n",
		"5\r\nhel",
		"0\r\n\r\nGET / HTTP/1.1\r\n",
		"5x\r\nhello\r\n0\r\n\r\n",
	} {
		f.Add([]byte(seed), uint8(1), uint8(16))
	}
	f.Fuzz(func(t *testing.T, buf []byte, step, maxTrailer uint8) {
		checkChunkScan(t, buf, int(step)+1, int(maxTrailer)+1)
	})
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
