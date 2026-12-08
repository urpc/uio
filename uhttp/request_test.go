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
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urpc/uio"
)

// On a sync handler, ReceiveFile/SpliceTo fall back to a buffered copy.
func TestReceiveFileSyncFallback(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		var buf bytes.Buffer
		n, err := r.SpliceTo(&buf)
		if err != nil {
			w.WriteHeader(500)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", n))
		w.Write(buf.Bytes())
	})
	addr := startServer(t, h, Options{}) // sync (no Executor)
	c, br := dial(t, addr)
	payload := "sync-fallback-body"
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(payload), payload)
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != payload {
		t.Fatalf("sync SpliceTo body = %q", body)
	}
}

func TestReceiveFileSyncFile(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		f, _ := os.CreateTemp("", "uhttp-sync-*")
		defer os.Remove(f.Name())
		defer f.Close()
		n, err := r.ReceiveFile(f)
		if err != nil {
			w.WriteHeader(500)
			return
		}
		f.Seek(0, 0)
		data, _ := io.ReadAll(f)
		w.Header().Set("Content-Length", fmt.Sprintf("%d", n))
		w.Write(data)
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	payload := "sync-file-receive"
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(payload), payload)
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != payload {
		t.Fatalf("sync ReceiveFile body = %q", body)
	}
}

func TestRequestHasBody(t *testing.T) {
	cases := []struct {
		cl      int64
		chunked bool
		want    bool
	}{
		{0, false, false},
		{5, false, true},
		{-1, true, true},
		{-1, false, false},
	}
	for _, c := range cases {
		r := Request{ContentLength: c.cl, Chunked: c.chunked}
		if r.hasBody() != c.want {
			t.Errorf("hasBody(CL=%d,chunked=%v)=%v", c.cl, c.chunked, r.hasBody())
		}
	}
}

func TestRequestContextDefault(t *testing.T) {
	var r Request
	if r.Context() == nil {
		t.Fatal("zero-value Context should default to Background")
	}
	type ctxKey struct{}
	ctx := context.WithValue(context.Background(), ctxKey{}, "v1")
	r.SetContext(ctx)
	if got := r.Context().Value(ctxKey{}); got != "v1" {
		t.Fatalf("Context().Value = %v, want v1", got)
	}
	r.SetContext(nil)
	if r.Context() == nil || r.Context().Value(ctxKey{}) != nil {
		t.Fatal("SetContext(nil) did not reset to Background")
	}
}

// A second zero-copy receive claim is refused (body already claimed).
func TestReceiveFileDoubleClaim(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		f, _ := os.CreateTemp("", "uhttp-claim-*")
		defer os.Remove(f.Name())
		defer f.Close()
		_, err1 := r.ReceiveFile(f)
		_, err2 := r.ReceiveFile(f) // already claimed
		if err1 != nil || err2 == nil {
			w.WriteHeader(500)
			fmt.Fprintf(w, "err1=%v err2=%v", err1, err2)
			return
		}
		w.Write([]byte("ok"))
	})
	addr := startServer(t, h, Options{Executor: testExec})
	c, br := dial(t, addr)
	payload := "claim-body"
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(payload), payload)
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "ok" {
		t.Fatalf("body = %q", body)
	}
}

// SpliceTo streams fixed-length (including multi-block and empty) request
// bodies straight into ResponseWriter via bodyReader.WriteTo without losing
// keep-alive framing for subsequent requests on the same connection.
func TestSpliceToResponseWriter(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		if r.ContentLength >= 0 {
			w.Header().Set("Content-Length", strconv.FormatInt(r.ContentLength, 10))
		}
		if _, err := r.SpliceTo(w); err != nil {
			t.Errorf("SpliceTo: %v", err)
		}
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)

	// Large (>32 KiB) multi-chunk body, empty body, and small follow-up on one keep-alive conn.
	payloads := []string{
		strings.Repeat("0123456789abcdef", 4096), // 64 KiB
		"",
		"tail-request",
	}
	for i, want := range payloads {
		fmt.Fprintf(c, "POST /echo HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(want), want)
		resp := readResp(t, br, "POST")
		got, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("req %d read body: %v", i, err)
		}
		if string(got) != want {
			t.Fatalf("req %d mismatch: got %d bytes, want %d bytes", i, len(got), len(want))
		}
	}
}

// SpliceTo on a chunked request decodes chunks straight into dst and consumes
// trailers so r.Trailer is populated and keep-alive stays synchronized.
func TestSpliceToChunkedWithTrailers(t *testing.T) {
	trailerCh := make(chan string, 1)
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		var dst bytes.Buffer
		n, err := r.SpliceTo(&dst)
		if err != nil {
			w.WriteHeader(500)
			fmt.Fprintf(w, "err=%v", err)
			return
		}
		trailerCh <- r.Trailer.Get("X-Checksum")
		w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
		_, _ = w.Write(dst.Bytes())
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)

	fmt.Fprint(c, "POST /chunked HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\nTrailer: X-Checksum\r\n\r\n"+
		"5;ext=1\r\nhello\r\n6\r\n world\r\n0\r\nX-Checksum: deadbeef\r\n\r\n")
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "hello world" {
		t.Fatalf("chunked SpliceTo body = %q, want %q", body, "hello world")
	}
	if gotTrailer := <-trailerCh; gotTrailer != "deadbeef" {
		t.Fatalf("trailer X-Checksum = %q, want deadbeef", gotTrailer)
	}

	// Subsequent request on the same keep-alive connection must parse cleanly.
	fmt.Fprint(c, "POST /next HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\n\r\nok")
	resp2 := readResp(t, br, "POST")
	body2, _ := io.ReadAll(resp2.Body)
	if string(body2) != "ok" {
		t.Fatalf("follow-up body = %q, want ok", body2)
	}
}

type failingWriter struct {
	limit int
	err   error
}

func (f *failingWriter) Write(p []byte) (int, error) {
	if f.limit >= 0 && f.limit < len(p) {
		return f.limit, f.err
	}
	return len(p), f.err
}

// SpliceTo surfaces writer errors and short writes cleanly while leaving unread
// body bytes to be drained before the next keep-alive request.
func TestSpliceToWriterErrorAndShortWrite(t *testing.T) {
	boom := errors.New("sink failed")
	type spliceRes struct {
		n   int64
		err error
	}
	cases := []struct {
		name    string
		dst     *failingWriter
		wantErr error
		wantN   int64
	}{
		{"write_error", &failingWriter{limit: 3, err: boom}, boom, 3},
		{"short_write", &failingWriter{limit: 2, err: nil}, io.ErrShortWrite, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resCh := make(chan spliceRes, 1)
			h := HandlerFunc(func(w ResponseWriter, r *Request) {
				if string(r.URI.Path) == "/fail" {
					n, err := r.SpliceTo(tc.dst)
					resCh <- spliceRes{n: n, err: err}
					w.Header().Set("Content-Length", "2")
					_, _ = w.WriteString("ok")
					return
				}
				w.Header().Set("Content-Length", "4")
				_, _ = w.WriteString("next")
			})
			addr := startServer(t, h, Options{})
			c, br := dial(t, addr)

			fmt.Fprint(c, "POST /fail HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\n0123456789")
			resp := readResp(t, br, "POST")
			body, _ := io.ReadAll(resp.Body)
			if string(body) != "ok" {
				t.Fatalf("resp1 body = %q", body)
			}
			got := <-resCh
			if got.n != tc.wantN || !errors.Is(got.err, tc.wantErr) {
				t.Fatalf("SpliceTo = (%d, %v), want (%d, %v)", got.n, got.err, tc.wantN, tc.wantErr)
			}

			// Remaining 7-8 unread bytes must have been drained so keep-alive stays aligned.
			fmt.Fprint(c, "GET /next HTTP/1.1\r\nHost: x\r\n\r\n")
			resp2 := readResp(t, br, "GET")
			body2, _ := io.ReadAll(resp2.Body)
			if string(body2) != "next" {
				t.Fatalf("resp2 body = %q, want next", body2)
			}
		})
	}
}

// Pipelined single-chunk POSTs (fixed-length, single-chunk, empty chunked,
// unread body, SpliceTo, and multi-chunk with trailer) stay strictly framed
// and aligned across keep-alive turns on both native and stdio backends.
func TestPipelinedInlinePostAndChunked(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		switch string(r.URI.Path) {
		case "/echo":
			b, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Content-Length", strconv.Itoa(len(b)))
			_, _ = w.Write(b)
		case "/splice":
			var buf bytes.Buffer
			if _, err := r.SpliceTo(&buf); err != nil {
				w.WriteHeader(StatusBadRequest)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
			_, _ = w.Write(buf.Bytes())
		case "/skip":
			// Deliberately leave the inline body unread; framing must stay aligned.
			w.Header().Set("Content-Length", "7")
			_, _ = w.WriteString("skipped")
		case "/trailer":
			b, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(StatusBadRequest)
				return
			}
			out := string(b) + ":" + r.Trailer.Get("X-Checksum")
			w.Header().Set("Content-Length", strconv.Itoa(len(out)))
			_, _ = w.WriteString(out)
		default:
			w.Header().Set("Content-Length", "2")
			_, _ = w.WriteString("ok")
		}
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)

	// Send 7 mixed requests in one write so the server parses them from a single
	// inbound chunk: fixed POST, single-chunk POST, empty chunked POST, unread
	// fixed POST, SpliceTo chunked POST, multi-chunk+trailer POST, and final GET.
	wire := "" +
		"POST /echo HTTP/1.1\r\nHost: x\r\nContent-Length: 5\r\n\r\nhello" +
		"POST /echo HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n6\r\nworld!\r\n0\r\n\r\n" +
		"POST /echo HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n" +
		"POST /skip HTTP/1.1\r\nHost: x\r\nContent-Length: 9\r\n\r\nignore-me" +
		"POST /splice HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n7\r\nspliced\r\n0\r\n\r\n" +
		"POST /trailer HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n2\r\nab\r\n2\r\ncd\r\n0\r\nX-Checksum: 42\r\n\r\n" +
		"GET /end HTTP/1.1\r\nHost: x\r\n\r\n"
	if _, err := io.WriteString(c, wire); err != nil {
		t.Fatal(err)
	}

	wants := []struct {
		method string
		body   string
	}{
		{"POST", "hello"},
		{"POST", "world!"},
		{"POST", ""},
		{"POST", "skipped"},
		{"POST", "spliced"},
		{"POST", "abcd:42"},
		{"GET", "ok"},
	}
	for i, want := range wants {
		resp := readResp(t, br, want.method)
		got, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("req %d read body: %v", i, err)
		}
		if string(got) != want.body {
			t.Fatalf("req %d (%s): got %q, want %q", i, want.method, got, want.body)
		}
	}
}

func TestResponseHeadFastPathAndFallbacks(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		switch string(r.URI.Path) {
		case "/explicit-date":
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Date", "Wed, 21 Oct 2015 07:28:00 GMT")
			w.Header().Set("Content-Length", "4")
			_, _ = w.WriteString("date")
		case "/cl-and-te":
			w.Header().Set("Content-Length", "99")
			w.Header().Set("Transfer-Encoding", "chunked")
			_, _ = w.WriteString("chunk")
		case "/lower-cl":
			w.Header().Set("content-length", "5")
			_, _ = w.WriteString("lower")
		case "/dup-cl":
			w.Header().Add("Content-Length", "3")
			w.Header().Add("Content-Length", "3")
			_, _ = w.WriteString("dup")
		case "/sanitize-ct":
			w.Header().Set("Content-Type", "text/plain\r\nX-Injected: bad")
			w.Header().Set("Content-Length", "3")
			_, _ = w.WriteString("san")
		case "/query-check":
			out := string(r.URI.Path) + "|" + string(r.URI.RawQuery) + "|" + r.Header.Get("Host")
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Content-Length", strconv.Itoa(len(out)))
			_, _ = w.WriteString(out)
		case "/json-gzip":
			w.Header().Add("Content-Type", "application/json")
			w.Header().Add("Content-Encoding", "gzip")
			w.Header().Add("Content-Length", "2")
			_, _ = w.WriteString("{}")
		case "/json-utf8-br":
			w.Header().Add("Content-Type", "application/json; charset=utf-8")
			w.Header().Add("Content-Encoding", "br")
			w.Header().Add("Content-Length", "2")
			_, _ = w.WriteString("[]")
		case "/text-utf8-ce":
			w.Header().Add("Content-Type", "text/plain; charset=utf-8")
			w.Header().Add("Content-Encoding", "deflate")
			w.Header().Add("Content-Length", "2")
			_, _ = w.WriteString("ok")
		case "/sanitize-ce":
			w.Header().Add("Content-Type", "text/plain")
			w.Header().Add("Content-Encoding", "gzip\r\nX-CE-Injected: bad")
			w.Header().Add("Content-Length", "2")
			_, _ = w.WriteString("ce")
		default:
			w.WriteHeader(StatusNotFound)
		}
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)

	// Pipeline all edge cases over one keep-alive connection, including a
	// lowercase "host:" header and a long origin target with '?' past byte 8.
	wire := "" +
		"GET /explicit-date HTTP/1.1\r\nHost: x\r\n\r\n" +
		"GET /cl-and-te HTTP/1.1\r\nHost: x\r\n\r\n" +
		"GET /lower-cl HTTP/1.1\r\nHost: x\r\n\r\n" +
		"GET /dup-cl HTTP/1.1\r\nHost: x\r\n\r\n" +
		"GET /sanitize-ct HTTP/1.1\r\nHost: x\r\n\r\n" +
		"GET /query-check?a=1&b=2 HTTP/1.1\r\nhost: lower.example\r\nUser-Agent: test\r\n\r\n" +
		"GET /json-gzip HTTP/1.1\r\nHost: x\r\n\r\n" +
		"GET /json-utf8-br HTTP/1.1\r\nHost: x\r\n\r\n" +
		"GET /text-utf8-ce HTTP/1.1\r\nHost: x\r\n\r\n" +
		"GET /sanitize-ce HTTP/1.1\r\nHost: x\r\n\r\n"
	if _, err := io.WriteString(c, wire); err != nil {
		t.Fatal(err)
	}

	resp := readResp(t, br, "GET")
	if got := resp.Header.Get("Date"); got != "Wed, 21 Oct 2015 07:28:00 GMT" {
		t.Fatalf("explicit Date = %q", got)
	}
	if b, _ := io.ReadAll(resp.Body); string(b) != "date" {
		t.Fatalf("explicit-date body = %q", b)
	}

	resp = readResp(t, br, "GET")
	if resp.ContentLength != -1 {
		t.Fatalf("cl-and-te should stream chunked, got ContentLength=%d", resp.ContentLength)
	}
	if b, _ := io.ReadAll(resp.Body); string(b) != "chunk" {
		t.Fatalf("cl-and-te body = %q", b)
	}

	resp = readResp(t, br, "GET")
	if b, _ := io.ReadAll(resp.Body); string(b) != "lower" {
		t.Fatalf("lower-cl body = %q", b)
	}

	resp = readResp(t, br, "GET")
	if b, _ := io.ReadAll(resp.Body); string(b) != "dup" {
		t.Fatalf("dup-cl body = %q", b)
	}

	resp = readResp(t, br, "GET")
	if resp.Header.Get("X-Injected") != "" {
		t.Fatalf("CRLF injection was not stripped: %v", resp.Header)
	}
	if b, _ := io.ReadAll(resp.Body); string(b) != "san" {
		t.Fatalf("sanitize-ct body = %q", b)
	}

	resp = readResp(t, br, "GET")
	if b, _ := io.ReadAll(resp.Body); string(b) != "/query-check|a=1&b=2|lower.example" {
		t.Fatalf("query-check body = %q", b)
	}

	resp = readResp(t, br, "GET")
	if resp.Header.Get("Content-Type") != "application/json" || resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("json-gzip headers = %v", resp.Header)
	}
	if b, _ := io.ReadAll(resp.Body); string(b) != "{}" {
		t.Fatalf("json-gzip body = %q", b)
	}

	resp = readResp(t, br, "GET")
	if resp.Header.Get("Content-Type") != "application/json; charset=utf-8" || resp.Header.Get("Content-Encoding") != "br" {
		t.Fatalf("json-utf8-br headers = %v", resp.Header)
	}
	if b, _ := io.ReadAll(resp.Body); string(b) != "[]" {
		t.Fatalf("json-utf8-br body = %q", b)
	}

	resp = readResp(t, br, "GET")
	if resp.Header.Get("Content-Type") != "text/plain; charset=utf-8" || resp.Header.Get("Content-Encoding") != "deflate" {
		t.Fatalf("text-utf8-ce headers = %v", resp.Header)
	}
	if b, _ := io.ReadAll(resp.Body); string(b) != "ok" {
		t.Fatalf("text-utf8-ce body = %q", b)
	}

	resp = readResp(t, br, "GET")
	if resp.Header.Get("X-CE-Injected") != "" {
		t.Fatalf("Content-Encoding CRLF injection was not stripped: %v", resp.Header)
	}
	if b, _ := io.ReadAll(resp.Body); string(b) != "ce" {
		t.Fatalf("sanitize-ce body = %q", b)
	}

	// Control byte after '?' in query must still be rejected as 400.
	c2, br2 := dial(t, addr)
	if _, err := io.WriteString(c2, "GET /query-check?ok=\x01bad HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	resp = readResp(t, br2, "GET")
	if resp.StatusCode != StatusBadRequest {
		t.Fatalf("control byte in query status = %d, want 400", resp.StatusCode)
	}
}

// Hijacking after reading a complete single-chunk chunked body on the inline
// fast path must discard the framed chunk bytes cleanly so the hijacked stream
// begins at the post-request bytes rather than the chunked body framing.
func TestHijackAfterInlineSingleChunkBody(t *testing.T) {
	rawHeadCh := make(chan string, 1)
	bodyCh := make(chan string, 1)
	hijackErrCh := make(chan error, 1)

	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			hijackErrCh <- err
			return
		}
		bodyCh <- string(body)
		c, err := w.Hijack()
		if err != nil {
			hijackErrCh <- err
			return
		}
		rawHeadCh <- string(r.RawHead())
		// Install a raw echo driver that sends any bytes following the HTTP request.
		c.SetUserdata(uio.FuncHandler{
			Read: func(c uio.Conn) error {
				n := c.InboundBuffered()
				if n == 0 {
					return nil
				}
				buf := make([]byte, n)
				nr, _ := c.Read(buf)
				if nr > 0 {
					_, _ = c.Write(buf[:nr])
					_ = c.Flush()
				}
				return nil
			},
		})
		_, _ = c.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"))
		_ = c.Flush()
		hijackErrCh <- nil
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)

	// Send the single-chunk request and raw post-hijack bytes in one write so the
	// inline chunked fast path fires.
	wire := "POST /hijack HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n" +
		"5\r\nhello\r\n0\r\n\r\n" +
		"RAW-AFTER-HIJACK"
	if _, err := io.WriteString(c, wire); err != nil {
		t.Fatal(err)
	}
	if err := <-hijackErrCh; err != nil {
		t.Fatalf("hijack handler err: %v", err)
	}
	if got := <-bodyCh; got != "hello" {
		t.Fatalf("request body = %q, want hello", got)
	}
	if head := <-rawHeadCh; !strings.HasPrefix(head, "POST /hijack HTTP/1.1\r\n") {
		t.Fatalf("preserved RawHead = %q", head)
	}
	resp := readResp(t, br, "POST")
	_, _ = io.ReadAll(resp.Body)

	// The echoed raw bytes must be exactly "RAW-AFTER-HIJACK", with no leftover
	// "5\r\nhello\r\n0\r\n\r\n" framing from the chunked body.
	gotRaw := make([]byte, len("RAW-AFTER-HIJACK"))
	if _, err := io.ReadFull(br, gotRaw); err != nil {
		t.Fatalf("read echoed raw bytes: %v", err)
	}
	if string(gotRaw) != "RAW-AFTER-HIJACK" {
		t.Fatalf("hijacked stream got %q, want %q", gotRaw, "RAW-AFTER-HIJACK")
	}
}

func TestRequestContextCanceledOnDisconnect(t *testing.T) {
	t.Run("idle-handler-disconnect", func(t *testing.T) {
		entered := make(chan struct{})
		doneErr := make(chan error, 1)
		srv, addr := startServerOf(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			ctx := r.Context()
			ch1 := ctx.Done()
			ch2 := ctx.Done()
			if ch1 != ch2 {
				doneErr <- fmt.Errorf("Done() returned distinct channels before cancel")
				return
			}
			close(entered)
			<-ch1
			if ctx.Done() != ch1 {
				doneErr <- fmt.Errorf("Done() returned distinct channel after cancel")
				return
			}
			doneErr <- ctx.Err()
		}), Options{})

		c, _ := dial(t, addr)
		_, _ = io.WriteString(c, "GET /wait HTTP/1.1\r\nHost: x\r\n\r\n")
		<-entered
		_ = c.Close()

		select {
		case err := <-doneErr:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("ctx.Err() = %v, want context.Canceled", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("r.Context().Done() did not fire after client disconnect")
		}
		waitConns(t, srv, 0)
	})

	t.Run("streaming-response-disconnect", func(t *testing.T) {
		flushed := make(chan struct{})
		doneErr := make(chan error, 1)
		srv, addr := startServerOf(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(StatusOK)
			_, _ = w.WriteString("data: hello\n\n")
			_ = w.Flush()
			close(flushed)
			<-r.Context().Done()
			doneErr <- r.Context().Err()
		}), Options{})

		c, br := dial(t, addr)
		_, _ = io.WriteString(c, "GET /events HTTP/1.1\r\nHost: x\r\n\r\n")
		<-flushed
		// Read the response headers and first event line, then disconnect.
		line, err := br.ReadString('\n')
		if err != nil || !strings.Contains(line, "200") {
			t.Fatalf("status line = %q err=%v", line, err)
		}
		_ = c.Close()

		select {
		case err := <-doneErr:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("ctx.Err() = %v, want context.Canceled", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("streaming r.Context().Done() did not fire after client disconnect")
		}
		waitConns(t, srv, 0)
	})
}

func TestRequestContextLateCallAfterDisconnect(t *testing.T) {
	entered := make(chan struct{})
	proceed := make(chan struct{})
	doneErr := make(chan error, 1)
	srv, addr := startServerOf(t, HandlerFunc(func(w ResponseWriter, r *Request) {
		close(entered)
		<-proceed
		// First r.Context() call happens AFTER the connection has already closed.
		ctx := r.Context()
		select {
		case <-ctx.Done():
			doneErr <- ctx.Err()
		case <-time.After(2 * time.Second):
			doneErr <- fmt.Errorf("late r.Context() was not canceled")
		}
	}), Options{})

	c, _ := dial(t, addr)
	_, _ = io.WriteString(c, "GET /late HTTP/1.1\r\nHost: x\r\n\r\n")
	<-entered
	_ = c.Close()
	// Give the server turn a moment to observe EOF and run onClose before proceeding.
	time.Sleep(50 * time.Millisecond)
	close(proceed)

	select {
	case err := <-doneErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("late ctx.Err() = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for late handler")
	}
	waitConns(t, srv, 0)
}

func TestRequestContextCanceledOnReturnAndIsolatedAcrossKeepAlive(t *testing.T) {
	ctxCh := make(chan context.Context, 2)
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		// Concurrent r.Context() calls from child goroutines must be race-free
		// and observe the exact same context instance.
		var wg sync.WaitGroup
		ctxs := make([]context.Context, 4)
		for i := range ctxs {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				ctxs[idx] = r.Context()
				_ = ctxs[idx].Done()
			}(i)
		}
		wg.Wait()
		for i := 1; i < len(ctxs); i++ {
			if ctxs[i] != ctxs[0] {
				t.Errorf("concurrent r.Context() returned different instances")
			}
		}
		if ctxs[0].Err() != nil {
			t.Errorf("active request ctx.Err() = %v, want nil", ctxs[0].Err())
		}
		ctxCh <- ctxs[0]
		_, _ = w.WriteString("ok")
	})

	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)

	// Request 1 on keep-alive connection.
	_, _ = io.WriteString(c, "GET /1 HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	ctx1 := <-ctxCh
	select {
	case <-ctx1.Done():
		if !errors.Is(ctx1.Err(), context.Canceled) {
			t.Fatalf("ctx1.Err() = %v, want context.Canceled", ctx1.Err())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ctx1 not canceled after ServeHTTP returned")
	}

	// Request 2 on the same keep-alive connection gets a fresh active context.
	_, _ = io.WriteString(c, "GET /2 HTTP/1.1\r\nHost: x\r\n\r\n")
	resp = readResp(t, br, "GET")
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	ctx2 := <-ctxCh
	if ctx2 == ctx1 {
		t.Fatal("keep-alive request 2 reused request 1 context")
	}
	select {
	case <-ctx2.Done():
		if !errors.Is(ctx2.Err(), context.Canceled) {
			t.Fatalf("ctx2.Err() = %v, want context.Canceled", ctx2.Err())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ctx2 not canceled after ServeHTTP returned")
	}
}

func TestRequestWithContext(t *testing.T) {
	type key struct{}

	t.Run("nil-panics", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Fatal("WithContext(nil) did not panic")
			}
		}()
		var r Request
		_ = r.WithContext(nil)
	})

	t.Run("shallow-copy-preserves-original-and-disconnect-cancel", func(t *testing.T) {
		entered := make(chan struct{})
		doneErr := make(chan error, 1)
		valCh := make(chan string, 1)

		srv, addr := startServerOf(t, HandlerFunc(func(w ResponseWriter, r *Request) {
			origCtx := r.Context()
			r2 := r.WithContext(context.WithValue(origCtx, key{}, "copied"))
			if r2 == r {
				doneErr <- fmt.Errorf("WithContext returned the same pointer")
				return
			}
			if r.Context() != origCtx {
				doneErr <- fmt.Errorf("WithContext mutated original Request context")
				return
			}
			if r2.Method != r.Method || string(r2.URI.Path) != string(r.URI.Path) || r2.Header.Get("X-Test") != "1" {
				doneErr <- fmt.Errorf("WithContext did not preserve request fields")
				return
			}
			v, _ := r2.Context().Value(key{}).(string)
			valCh <- v
			close(entered)
			<-r2.Context().Done()
			doneErr <- r2.Context().Err()
		}), Options{})

		c, _ := dial(t, addr)
		_, _ = io.WriteString(c, "GET /with-ctx HTTP/1.1\r\nHost: x\r\nX-Test: 1\r\n\r\n")
		<-entered
		_ = c.Close()

		if got := <-valCh; got != "copied" {
			t.Fatalf("copied ctx value = %q, want copied", got)
		}
		select {
		case err := <-doneErr:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("r2.Context().Err() = %v, want context.Canceled", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("WithContext copy did not inherit disconnect cancellation")
		}
		waitConns(t, srv, 0)
	})

	t.Run("chunked-with-context-no-trailer-race", func(t *testing.T) {
		h := HandlerFunc(func(w ResponseWriter, r *Request) {
			// Take a copy while the chunked body + trailers are still streaming.
			r2 := r.WithContext(context.WithValue(r.Context(), key{}, "stream"))
			body, err := io.ReadAll(r2.Body)
			if err != nil {
				w.WriteHeader(StatusBadRequest)
				return
			}
			// After draining Body, a fresh WithContext copy also carries Trailer.
			r3 := r.WithContext(r2.Context())
			v, _ := r3.Context().Value(key{}).(string)
			_, _ = fmt.Fprintf(w, "%s|%s|%s", v, body, r3.Trailer.Get("X-Sum"))
		})
		addr := startServer(t, h, Options{})
		c, br := dial(t, addr)
		_, _ = io.WriteString(c, "POST /chunk HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\nTrailer: X-Sum\r\n\r\n")
		_, _ = io.WriteString(c, "5\r\nhello\r\n")
		time.Sleep(10 * time.Millisecond)
		_, _ = io.WriteString(c, "0\r\nX-Sum: ok99\r\n\r\n")
		resp := readResp(t, br, "POST")
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || string(body) != "stream|hello|ok99" {
			t.Fatalf("chunked WithContext = %d %q, want 200 stream|hello|ok99", resp.StatusCode, body)
		}
	})
}

// TestStreamingSpliceToFixedChunkedAndExpect100 exercises asyncBody.WriteTo
// through Request.SpliceTo for streaming fixed-length bodies (> streamWindow),
// multi-chunk chunked bodies, Expect: 100-continue, and partial writer errors
// with keep-alive recovery.
func TestStreamingSpliceToFixedChunkedAndExpect100(t *testing.T) {
	boom := errors.New("stream sink failed")
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		switch string(r.URI.Path) {
		case "/echo":
			w.Header().Set("Content-Type", "application/octet-stream")
			if r.ContentLength >= 0 {
				w.Header().Set("Content-Length", strconv.FormatInt(r.ContentLength, 10))
			}
			if _, err := r.SpliceTo(w); err != nil {
				return
			}
		case "/fail-stream":
			n, err := r.SpliceTo(&failingWriter{limit: 7, err: boom})
			w.Header().Set("Content-Type", "text/plain")
			_, _ = fmt.Fprintf(w, "%d|%v", n, errors.Is(err, boom))
		case "/ping":
			w.Header().Set("Content-Length", "4")
			_, _ = w.WriteString("pong")
		}
	})
	addr := startServer(t, h, Options{})

	t.Run("fixed-over-window-and-keepalive", func(t *testing.T) {
		c, br := dial(t, addr)
		payload := bytes.Repeat([]byte("0123456789abcdef"), (streamWindow/16)+4096)
		go func() {
			_, _ = fmt.Fprintf(c, "POST /echo HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", len(payload))
			for off := 0; off < len(payload); off += 16 << 10 {
				end := min(off+(16<<10), len(payload))
				_, _ = c.Write(payload[off:end])
			}
		}()
		resp := readResp(t, br, "POST")
		got, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("read echoed body: %v", err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("echoed len=%d, want %d", len(got), len(payload))
		}
		_, _ = io.WriteString(c, "GET /ping HTTP/1.1\r\nHost: x\r\n\r\n")
		resp2 := readResp(t, br, "GET")
		got2, _ := io.ReadAll(resp2.Body)
		resp2.Body.Close()
		if string(got2) != "pong" {
			t.Fatalf("keep-alive /ping = %q, want pong", got2)
		}
	})

	t.Run("chunked-multi-block-and-expect-100", func(t *testing.T) {
		c, br := dial(t, addr)
		chunkData := bytes.Repeat([]byte("chunk-data-"), 8000) // ~88 KiB > bodyBlockSize
		_, _ = io.WriteString(c, "POST /echo HTTP/1.1\r\nHost: x\r\nExpect: 100-continue\r\nTransfer-Encoding: chunked\r\n\r\n")
		line, err := br.ReadString('\n')
		if err != nil || !strings.Contains(line, "100 Continue") {
			t.Fatalf("expected 100 Continue, got %q (err=%v)", line, err)
		}
		if blank, err := br.ReadString('\n'); err != nil || blank != "\r\n" {
			t.Fatalf("expected blank line after 100 Continue, got %q (err=%v)", blank, err)
		}
		go func() {
			for range 2 {
				_, _ = fmt.Fprintf(c, "%x\r\n", len(chunkData))
				_, _ = c.Write(chunkData)
				_, _ = io.WriteString(c, "\r\n")
			}
			_, _ = io.WriteString(c, "0\r\n\r\n")
		}()
		resp := readResp(t, br, "POST")
		got, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("read chunked echo: %v", err)
		}
		want := append(append([]byte(nil), chunkData...), chunkData...)
		if !bytes.Equal(got, want) {
			t.Fatalf("chunked echo len=%d, want %d", len(got), len(want))
		}
	})

	t.Run("streaming-writer-error-drains-for-keepalive", func(t *testing.T) {
		c, br := dial(t, addr)
		// Send headers and first chunk separately so the body takes streamBody/asyncBody.
		_, _ = io.WriteString(c, "POST /fail-stream HTTP/1.1\r\nHost: x\r\nContent-Length: 40\r\n\r\n")
		time.Sleep(10 * time.Millisecond)
		_, _ = io.WriteString(c, "01234567890123456789")
		time.Sleep(10 * time.Millisecond)
		_, _ = io.WriteString(c, "abcdefghijabcdefghij")

		resp := readResp(t, br, "POST")
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(got) != "7|true" {
			t.Fatalf("/fail-stream = %q, want 7|true", got)
		}
		_, _ = io.WriteString(c, "GET /ping HTTP/1.1\r\nHost: x\r\n\r\n")
		resp2 := readResp(t, br, "GET")
		got2, _ := io.ReadAll(resp2.Body)
		resp2.Body.Close()
		if string(got2) != "pong" {
			t.Fatalf("keep-alive after stream error = %q, want pong", got2)
		}
	})
}
