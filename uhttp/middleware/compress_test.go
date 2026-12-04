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

package middleware_test

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	kgzip "github.com/klauspost/compress/gzip"
	"github.com/urpc/uio"
	"github.com/urpc/uio/uhttp"
	"github.com/urpc/uio/uhttp/middleware"
)

func gunzipBytes(t *testing.T, raw []byte) []byte {
	t.Helper()
	gr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer gr.Close()
	out, err := io.ReadAll(gr)
	if err != nil {
		t.Fatalf("gunzip read: %v", err)
	}
	return out
}

func TestCompressThresholdAndAcceptEncodingMatrix(t *testing.T) {
	largeBody := strings.Repeat("compressible text payload 0123456789 ", 80) // ~2.9 KiB
	smallBody := "tiny"

	mux := uhttp.NewServeMux()
	mux.HandleFunc("GET /large", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(largeBody)))
		_, _ = w.WriteString(largeBody)
	})
	mux.HandleFunc("GET /small", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(smallBody)))
		_, _ = w.WriteString(smallBody)
	})

	url, client := startServer(t, middleware.Chain(mux, middleware.Compress()))

	// 1. Accept-Encoding negotiation matrix on /large.
	cases := []struct {
		ae       string
		wantGzip bool
	}{
		{"", false},
		{"br", false},
		{"gzip", true},
		{"x-gzip", true},
		{"gzip, deflate", true},
		{"gzip, br", true},
		{"gzip, deflate, br", true},
		{"deflate, gzip;q=0.5", true},
		{"gzip;q=0", false},
		{"gzip;q=0.000", false},
		{"*;q=1, gzip;q=0", false},
		{"*;q=0.5", true},
		{"*;q=0", false},
		{"gzip;q=invalid", false},
		{"GZIP;Q=0.8", true},
	}
	for _, tc := range cases {
		req, _ := http.NewRequest("GET", url+"/large", nil)
		if tc.ae != "" {
			req.Header.Set("Accept-Encoding", tc.ae)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("ae=%q: %v", tc.ae, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		gotGzip := resp.Header.Get("Content-Encoding") == "gzip"
		if gotGzip != tc.wantGzip {
			t.Fatalf("ae=%q: Content-Encoding=%q (gotGzip=%v), wantGzip=%v",
				tc.ae, resp.Header.Get("Content-Encoding"), gotGzip, tc.wantGzip)
		}
		if tc.wantGzip {
			if !strings.Contains(strings.Join(resp.Header.Values("Vary"), ","), "Accept-Encoding") {
				t.Fatalf("ae=%q: missing Vary: Accept-Encoding: %v", tc.ae, resp.Header.Values("Vary"))
			}
			plain := gunzipBytes(t, raw)
			if string(plain) != largeBody {
				t.Fatalf("ae=%q: gunzip mismatch (%d vs %d bytes)", tc.ae, len(plain), len(largeBody))
			}
		} else if string(raw) != largeBody {
			t.Fatalf("ae=%q: plain mismatch", tc.ae)
		}
	}

	// 2. Small response (< MinSize 1024) passes through uncompressed with original Content-Length.
	req, _ := http.NewRequest("GET", url+"/small", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.Header.Get("Content-Encoding") != "" || string(raw) != smallBody || resp.ContentLength != int64(len(smallBody)) {
		t.Fatalf("/small = ce=%q cl=%d body=%q", resp.Header.Get("Content-Encoding"), resp.ContentLength, raw)
	}

	// 3. HEAD request bypasses compression completely.
	req, _ = http.NewRequest("HEAD", url+"/large", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.Header.Get("Content-Encoding") != "" || len(raw) != 0 {
		t.Fatalf("HEAD /large = ce=%q len=%d", resp.Header.Get("Content-Encoding"), len(raw))
	}
}

func TestCompressWithMinSizeLevelExclusionsAndStatusEdges(t *testing.T) {
	// Invalid compression level must panic.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on invalid gzip level")
			}
		}()
		middleware.CompressWith(middleware.CompressConfig{Level: 99})
	}()

	large := bytes.Repeat([]byte("A"), 2048)

	mux := uhttp.NewServeMux()
	mux.HandleFunc("GET /png", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(large)
	})
	mux.HandleFunc("GET /sse", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		_, _ = w.Write(large)
	})
	mux.HandleFunc("GET /pre-encoded", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		w.Header().Set("Content-Encoding", "br")
		_, _ = w.Write(large)
	})
	mux.HandleFunc("GET /range", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		w.Header().Set("Content-Range", "bytes 0-2047/4096")
		w.WriteHeader(206)
		_, _ = w.Write(large)
	})
	mux.HandleFunc("GET /204", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		w.WriteHeader(uhttp.StatusNoContent)
	})
	mux.HandleFunc("GET /304", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		w.WriteHeader(uhttp.StatusNotModified)
	})
	mux.HandleFunc("GET /early-flush", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		// Flush before MinSize forces passthrough so streaming clients are not blocked.
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.WriteString("chunk1-")
		_ = w.Flush()
		_, _ = w.Write(large)
	})
	mux.HandleFunc("GET /late-flush", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		// Write >= MinSize then Flush streams gzip cleanly.
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write(large)
		_ = w.Flush()
		buf := append(w.AvailableBuffer(), "-tail"...)
		_, _ = w.Write(buf)
	})
	mux.HandleFunc("GET /vary-dedup", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		w.Header().Set("Vary", "Origin, Accept-Encoding")
		_, _ = w.Write(large)
	})
	mux.HandleFunc("GET /early-hints", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		w.Header().Set("Link", "</app.css>; rel=preload")
		w.WriteHeader(uhttp.StatusEarlyHints)
		w.Header().Del("Link")
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(uhttp.StatusOK)
		_, _ = w.Write(large)
	})

	url, client := startServer(t, middleware.Chain(mux, middleware.Compress()))

	getGzip := func(path string) (*http.Response, []byte) {
		req, _ := http.NewRequest("GET", url+path, nil)
		req.Header.Set("Accept-Encoding", "gzip")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, b
	}

	// Excluded types bypass compression.
	for _, p := range []string{"/png", "/sse"} {
		resp, b := getGzip(p)
		if resp.Header.Get("Content-Encoding") != "" || !bytes.Equal(b, large) {
			t.Fatalf("%s should bypass gzip: ce=%q len=%d", p, resp.Header.Get("Content-Encoding"), len(b))
		}
	}

	// Already encoded / Content-Range bypass.
	resp, b := getGzip("/pre-encoded")
	if resp.Header.Get("Content-Encoding") != "br" || !bytes.Equal(b, large) {
		t.Fatalf("/pre-encoded ce=%q", resp.Header.Get("Content-Encoding"))
	}
	resp, b = getGzip("/range")
	if resp.StatusCode != 206 || resp.Header.Get("Content-Encoding") != "" || !bytes.Equal(b, large) {
		t.Fatalf("/range status=%d ce=%q", resp.StatusCode, resp.Header.Get("Content-Encoding"))
	}

	// 204 and 304 bypass compression.
	for _, tc := range []struct {
		p    string
		code int
	}{{"/204", 204}, {"/304", 304}} {
		resp, b = getGzip(tc.p)
		if resp.StatusCode != tc.code || resp.Header.Get("Content-Encoding") != "" || len(b) != 0 {
			t.Fatalf("%s = %d ce=%q len=%d", tc.p, resp.StatusCode, resp.Header.Get("Content-Encoding"), len(b))
		}
	}

	// Early flush (< MinSize) passes through uncompressed.
	resp, b = getGzip("/early-flush")
	if resp.Header.Get("Content-Encoding") != "" || string(b) != "chunk1-"+string(large) {
		t.Fatalf("/early-flush ce=%q len=%d", resp.Header.Get("Content-Encoding"), len(b))
	}

	// Late flush (>= MinSize) compresses cleanly including AvailableBuffer tail.
	resp, b = getGzip("/late-flush")
	if resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("/late-flush ce=%q, want gzip", resp.Header.Get("Content-Encoding"))
	}
	if plain := gunzipBytes(t, b); string(plain) != string(large)+"-tail" {
		t.Fatalf("/late-flush gunzip mismatch: len=%d", len(plain))
	}

	// Vary deduplication.
	resp, _ = getGzip("/vary-dedup")
	varyAll := strings.Join(resp.Header.Values("Vary"), ", ")
	if strings.Count(strings.ToLower(varyAll), "accept-encoding") != 1 {
		t.Fatalf("duplicate Accept-Encoding in Vary: %q", varyAll)
	}

	// 103 Early Hints forwarded ahead of compressed 200.
	c, br := dialRaw(t, url)
	fmt.Fprintf(c, "GET /early-hints HTTP/1.1\r\nHost: x\r\nAccept-Encoding: gzip\r\n\r\n")
	line, err := br.ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "HTTP/1.1 103 ") {
		t.Fatalf("expected 103 interim line, got %q (%v)", line, err)
	}
	for {
		l, err := br.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if l == "\r\n" {
			break
		}
	}
	finalResp, err := http.ReadResponse(br, &http.Request{Method: "GET"})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(finalResp.Body)
	finalResp.Body.Close()
	if finalResp.StatusCode != 200 || finalResp.Header.Get("Content-Encoding") != "gzip" ||
		!bytes.Equal(gunzipBytes(t, raw), large) {
		t.Fatalf("/early-hints final = %d ce=%q", finalResp.StatusCode, finalResp.Header.Get("Content-Encoding"))
	}

	// MinSize: -1 and ExcludedContentTypes: []string{} compresses even tiny binary bodies.
	hAll := middleware.Chain(
		uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.WriteString("x")
		}),
		middleware.CompressWith(middleware.CompressConfig{
			Level:                kgzip.BestCompression,
			MinSize:              -1,
			ExcludedContentTypes: []string{},
		}),
	)
	url2, client2 := startServer(t, hAll)
	req, _ := http.NewRequest("GET", url2+"/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err = client2.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.Header.Get("Content-Encoding") != "gzip" || string(gunzipBytes(t, raw)) != "x" {
		t.Fatalf("MinSize=-1 / empty exclusions failed: ce=%q", resp.Header.Get("Content-Encoding"))
	}
}

func TestCompressSendFileWriteSharedHijackAndPanic(t *testing.T) {
	dir := t.TempDir()
	smallFile := dir + "/small.txt"
	largeFile := dir + "/large.txt"
	smallData := []byte("small-file")
	largeData := bytes.Repeat([]byte("sendfile-compressible-line\n"), 200)
	if err := os.WriteFile(smallFile, smallData, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(largeFile, largeData, 0o600); err != nil {
		t.Fatal(err)
	}

	mux := uhttp.NewServeMux()
	mux.HandleFunc("GET /sf-small", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		f, _ := os.Open(smallFile)
		defer f.Close()
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(smallData)))
		_, _ = w.SendFile(f, 0, int64(len(smallData)))
	})
	mux.HandleFunc("GET /sf-large", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		f, _ := os.Open(largeFile)
		defer f.Close()
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.SendFile(f, 0, int64(len(largeData)))
	})
	mux.HandleFunc("GET /sf-all", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		f, _ := os.Open(largeFile)
		defer f.Close()
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.SendFile(f, 10, -1)
	})
	mux.HandleFunc("GET /shared-text", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		sb := uio.NewSharedBuffer(largeData)
		defer sb.Release()
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(largeData)))
		if _, err := w.WriteShared(sb); err != nil {
			t.Errorf("WriteShared text: %v", err)
		}
	})
	mux.HandleFunc("GET /shared-bin", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		sb := uio.NewSharedBuffer(largeData)
		defer sb.Release()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(largeData)))
		if _, err := w.WriteShared(sb); err != nil {
			t.Errorf("WriteShared bin: %v", err)
		}
	})
	mux.HandleFunc("GET /hijack", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		if uw, ok := w.(interface{ Unwrap() uhttp.ResponseWriter }); !ok || uw.Unwrap() == nil {
			t.Error("expected Unwrap() on compressResponseWriter")
		}
		c, err := w.Hijack()
		if err != nil {
			t.Errorf("Hijack: %v", err)
			return
		}
		_, _ = c.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nplain"))
		_ = c.Close()
	})
	mux.HandleFunc("GET /panic-mid", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write(largeData)
		panic("mid-compress")
	})

	url, client := startServer(t, middleware.Chain(mux, middleware.Recover(), middleware.Compress()))

	do := func(path string) (*http.Response, []byte) {
		req, _ := http.NewRequest("GET", url+path, nil)
		req.Header.Set("Accept-Encoding", "gzip")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, b
	}

	// Small SendFile passes through uncompressed.
	resp, b := do("/sf-small")
	if resp.Header.Get("Content-Encoding") != "" || !bytes.Equal(b, smallData) {
		t.Fatalf("/sf-small ce=%q body=%q", resp.Header.Get("Content-Encoding"), b)
	}

	// Large SendFile compresses transparently.
	resp, b = do("/sf-large")
	if resp.Header.Get("Content-Encoding") != "gzip" || !bytes.Equal(gunzipBytes(t, b), largeData) {
		t.Fatalf("/sf-large ce=%q", resp.Header.Get("Content-Encoding"))
	}

	// SendFile with count < 0 from offset 10.
	resp, b = do("/sf-all")
	if resp.Header.Get("Content-Encoding") != "gzip" || !bytes.Equal(gunzipBytes(t, b), largeData[10:]) {
		t.Fatalf("/sf-all ce=%q", resp.Header.Get("Content-Encoding"))
	}

	// WriteShared text -> compressed; application/octet-stream -> zero-copy passthrough.
	resp, b = do("/shared-text")
	if resp.Header.Get("Content-Encoding") != "gzip" || !bytes.Equal(gunzipBytes(t, b), largeData) {
		t.Fatalf("/shared-text ce=%q", resp.Header.Get("Content-Encoding"))
	}
	resp, b = do("/shared-bin")
	if resp.Header.Get("Content-Encoding") != "" || !bytes.Equal(b, largeData) {
		t.Fatalf("/shared-bin ce=%q", resp.Header.Get("Content-Encoding"))
	}

	// Hijack under Compress emits exact raw bytes with no trailing gzip trailer.
	c, br := dialRaw(t, url)
	fmt.Fprintf(c, "GET /hijack HTTP/1.1\r\nHost: x\r\nAccept-Encoding: gzip\r\n\r\n")
	rawResp, err := http.ReadResponse(br, &http.Request{Method: "GET"})
	if err != nil {
		t.Fatal(err)
	}
	rawBody, _ := io.ReadAll(rawResp.Body)
	rawResp.Body.Close()
	if rawResp.StatusCode != 200 || string(rawBody) != "plain" {
		t.Fatalf("/hijack = %d %q", rawResp.StatusCode, rawBody)
	}

	// Panic mid-gzip returns cleanly via Recover and does not poison pooled gzip writers.
	resp, _ = do("/panic-mid")
	if resp.StatusCode != 200 {
		t.Fatalf("/panic-mid status = %d, want 200 (already committed)", resp.StatusCode)
	}
	// Follow-up compressed request still succeeds with valid gzip stream.
	resp, b = do("/sf-large")
	if resp.Header.Get("Content-Encoding") != "gzip" || !bytes.Equal(gunzipBytes(t, b), largeData) {
		t.Fatalf("post-panic /sf-large failed: ce=%q", resp.Header.Get("Content-Encoding"))
	}
}

func TestCompressPassthroughStatusFlushAndRepeatedWrites(t *testing.T) {
	dir := t.TempDir()
	fPath := dir + "/f.bin"
	fData := bytes.Repeat([]byte("Z"), 64)
	if err := os.WriteFile(fPath, fData, 0o600); err != nil {
		t.Fatal(err)
	}

	mux := uhttp.NewServeMux()
	mux.HandleFunc("GET /passthrough-ops", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		// Force passthrough via excluded type, then exercise every method on
		// compressResponseWriter in passthrough mode.
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", 3+len(fData)))
		if w.Status() != 0 {
			t.Errorf("initial Status() = %d, want 0", w.Status())
		}
		w.WriteHeader(201)
		w.WriteHeader(202) // duplicate WriteHeader ignored
		if w.Status() != 201 {
			t.Errorf("Status() after WriteHeader(201) = %d", w.Status())
		}
		// Empty writes are safe no-ops.
		if n, err := w.Write(nil); n != 0 || err != nil {
			t.Errorf("Write(nil) = %d, %v", n, err)
		}
		if n, err := w.WriteString(""); n != 0 || err != nil {
			t.Errorf("WriteString('') = %d, %v", n, err)
		}
		if n, err := w.WriteShared(nil); n != 0 || err != nil {
			t.Errorf("WriteShared(nil) = %d, %v", n, err)
		}
		_, _ = w.WriteString("a")
		// Now in passthrough: exercise AvailableBuffer, WriteString, Flush, SendFile.
		buf := append(w.AvailableBuffer(), 'b')
		_, _ = w.Write(buf)
		_, _ = w.WriteString("c")
		_ = w.Flush()
		f, _ := os.Open(fPath)
		defer f.Close()
		if _, err := w.SendFile(f, 0, int64(len(fData))); err != nil {
			t.Errorf("passthrough SendFile: %v", err)
		}
	})
	mux.HandleFunc("GET /multi-write-gzip", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		w.Header().Set("Content-Type", "text/plain")
		// Two small writes below MinSize followed by a push past MinSize + Flush + SendFile.
		_, _ = w.WriteString("part1-")
		_, _ = w.WriteString("part2-")
		_, _ = w.Write(bytes.Repeat([]byte("M"), 1200))
		if w.Status() != 200 && w.Status() != 0 {
			t.Errorf("unexpected Status() = %d", w.Status())
		}
		f, _ := os.Open(fPath)
		defer f.Close()
		_, _ = w.SendFile(f, 0, int64(len(fData)))
		_ = w.Flush()
	})
	mux.HandleFunc("GET /switch-proto", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		// Non-Upgrade request cannot SwitchProtocols -> verify error forwarded cleanly.
		if _, err := w.SwitchProtocols("demo"); err == nil {
			t.Error("expected ErrUnsupported for SwitchProtocols without Upgrade")
		}
		_, _ = w.WriteString("ok")
	})

	url, client := startServer(t, middleware.Chain(mux, middleware.Compress()))

	do := func(path string) (*http.Response, []byte) {
		req, _ := http.NewRequest("GET", url+path, nil)
		req.Header.Set("Accept-Encoding", "gzip")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, b
	}

	resp, b := do("/passthrough-ops")
	want := "abc" + string(fData)
	if resp.StatusCode != 201 || resp.Header.Get("Content-Encoding") != "" || string(b) != want {
		t.Fatalf("/passthrough-ops = %d ce=%q body=%q", resp.StatusCode, resp.Header.Get("Content-Encoding"), b)
	}

	resp, b = do("/multi-write-gzip")
	wantMulti := "part1-part2-" + strings.Repeat("M", 1200) + string(fData)
	if resp.Header.Get("Content-Encoding") != "gzip" || string(gunzipBytes(t, b)) != wantMulti {
		t.Fatalf("/multi-write-gzip ce=%q", resp.Header.Get("Content-Encoding"))
	}

	resp, b = do("/switch-proto")
	if resp.StatusCode != 200 || string(b) != "ok" {
		t.Fatalf("/switch-proto = %d %q", resp.StatusCode, b)
	}
}
