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
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/urpc/uio"
)

// WriteString, Flush, Status, and declared trailers.
func TestResponseWriterSurface(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		if w.Status() != 0 {
			t.Errorf("Status before write = %d", w.Status())
		}
		w.Header().Set("Trailer", "X-Checksum")
		w.WriteHeader(201)
		if w.Status() != 201 {
			t.Errorf("Status = %d", w.Status())
		}
		w.WriteString("part-")
		w.Flush()
		w.WriteString("two")
		w.Header().Set("X-Checksum", "abc")
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	if resp.StatusCode != 201 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "part-two" {
		t.Fatalf("body = %q", body)
	}
	if resp.Trailer.Get("X-Checksum") != "abc" {
		t.Fatalf("trailer = %v", resp.Trailer)
	}
}

// WriteHeader alone (no body) still sends a complete response.
func TestResponseWriteHeaderOnly(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) { w.WriteHeader(202) })
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 202 || len(body) != 0 {
		t.Fatalf("status=%d body=%q", resp.StatusCode, body)
	}
}

// A handler that does nothing gets an empty 200.
func TestResponseEmptyHandler(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || len(body) != 0 {
		t.Fatalf("status=%d body=%q", resp.StatusCode, body)
	}
}

func TestResponseSendFile(t *testing.T) {
	f, err := os.CreateTemp("", "uhttp-send-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(f.Name())
	content := strings.Repeat("sendfile-content-", 100)
	f.WriteString(content)
	f.Close()
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		file, _ := os.Open(f.Name())
		defer file.Close()
		st, _ := file.Stat()
		w.Header().Set("Content-Length", fmt.Sprintf("%d", st.Size()))
		w.SendFile(file, 0, st.Size())
	})
	addr := startServer(t, h, Options{})
	resp, err := http.Get("http://" + addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != content {
		t.Fatalf("SendFile body len = %d, want %d", len(body), len(content))
	}
}

func TestResponseWriteShared(t *testing.T) {
	shared := uio.NewSharedBuffer([]byte("shared-broadcast-payload"))
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", shared.Len()))
		w.WriteShared(shared)
	})
	addr := startServer(t, h, Options{})
	resp, err := http.Get("http://" + addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "shared-broadcast-payload" {
		t.Fatalf("WriteShared body = %q", body)
	}
}

func TestResponseHijack(t *testing.T) {
	secondErr := make(chan error, 1)
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		conn, err := w.Hijack()
		if err != nil {
			return
		}
		_, err2 := w.Hijack()
		secondErr <- err2
		conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 7\r\n\r\nhijack!"))
		conn.Close()
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "hijack!" {
		t.Fatalf("hijack body = %q", body)
	}
	if err := <-secondErr; !errors.Is(err, ErrUnsupported) {
		t.Fatalf("second Hijack err = %v, want ErrUnsupported", err)
	}
}

// Hijack after the header was written is refused.
func TestResponseHijackAfterWrite(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.WriteString("body")
		if _, err := w.Hijack(); err == nil {
			t.Error("Hijack after write should fail")
		}
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	io.ReadAll(resp.Body)
}

// HTTP/1.0 without Content-Length: close-delimited response.
func TestHTTP10CloseDelimited(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.WriteString("close-delimited-body")
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.0\r\n\r\n")
	resp := readResp(t, br, "GET")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "close-delimited-body" {
		t.Fatalf("body = %q", body)
	}
	if !resp.Close {
		t.Fatal("HTTP/1.0 response should close")
	}
}

// Handler declares a Content-Length but writes less: the connection must close
// (framing integrity), not keep-alive — on the default and custom Executor
// alike — so the client sees the body cut short instead of waiting for bytes
// that never come.
func TestContentLengthMismatchCloses(t *testing.T) {
	short := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.WriteString("short")
	})
	for _, tc := range []struct {
		name string
		opts Options
	}{
		{"default", Options{}},
		{"custom-executor", Options{Executor: testExec}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr := startServer(t, short, tc.opts)
			c, br := dial(t, addr)
			_ = c.SetDeadline(time.Now().Add(2 * time.Second))
			fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
			resp := readResp(t, br, "GET")
			n, err := io.Copy(io.Discard, resp.Body)
			if n != 5 || !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("status %d: read %d body bytes, %v; want the 5 sent, then the connection closed", resp.StatusCode, n, err)
			}
		})
	}
}

// A second WriteHeader is ignored; an empty Write produces no chunk.
func TestResponseWriteHeaderIdempotent(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.WriteHeader(201)
		w.WriteHeader(500) // ignored
		w.Write(nil)       // no chunk
		w.Write([]byte("x"))
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 201 || string(body) != "x" {
		t.Fatalf("status=%d body=%q", resp.StatusCode, body)
	}
}

// HEAD suppresses SendFile/WriteShared bodies.
func TestHeadSuppressesZeroCopy(t *testing.T) {
	shared := uio.NewSharedBuffer([]byte("payload"))
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Content-Length", "7")
		w.WriteShared(shared)
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "HEAD / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "HEAD")
	body, _ := io.ReadAll(resp.Body)
	if len(body) != 0 {
		t.Fatalf("HEAD body should be empty, got %q", body)
	}
}

// Flush before any write sends the head.
func TestResponseFlushBeforeWrite(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.WriteHeader(202)
		w.Flush()
		w.Write([]byte("after-flush"))
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 202 || string(body) != "after-flush" {
		t.Fatalf("status=%d body=%q", resp.StatusCode, body)
	}
}

// HEAD suppresses a SendFile body.
func TestHeadSendFile(t *testing.T) {
	f, _ := os.CreateTemp("", "uhttp-head-*")
	defer os.Remove(f.Name())
	f.WriteString("file-body")
	f.Close()
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		file, _ := os.Open(f.Name())
		defer file.Close()
		st, _ := file.Stat()
		w.Header().Set("Content-Length", fmt.Sprintf("%d", st.Size()))
		w.SendFile(file, 0, st.Size())
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "HEAD / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "HEAD")
	body, _ := io.ReadAll(resp.Body)
	if len(body) != 0 {
		t.Fatalf("HEAD SendFile body should be empty, got %q", body)
	}
}

// Handler explicitly sets Transfer-Encoding: chunked.
func TestResponseExplicitChunked(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Transfer-Encoding", "chunked")
		w.Write([]byte("explicit"))
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "explicit" || len(resp.TransferEncoding) == 0 {
		t.Fatalf("body=%q TE=%v", body, resp.TransferEncoding)
	}
}

// HEAD suppresses a plain Write body too.
func TestHeadSuppressesWrite(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Content-Length", "5")
		w.Write([]byte("hello"))
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "HEAD / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "HEAD")
	body, _ := io.ReadAll(resp.Body)
	if len(body) != 0 {
		t.Fatalf("HEAD Write body should be empty, got %q", body)
	}
}

// An async handler reading past the body end gets a clean EOF (read twice).
func TestAsyncBodyReadPastEOF(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		io.ReadAll(r.Body)
		buf := make([]byte, 8)
		n, err := r.Body.Read(buf) // past end
		if n != 0 || err != io.EOF {
			t.Errorf("read past end = %d,%v", n, err)
		}
		w.Write([]byte("ok"))
	})
	addr := startServer(t, h, Options{Executor: testExec})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 3\r\n\r\nabc")
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "ok" {
		t.Fatalf("body = %q", body)
	}
}

// A Trailer header with an empty member (leading comma) skips the empty key.
func TestResponseTrailerEmptyMember(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Trailer", ",X-Checksum")
		w.Write([]byte("data"))
		w.Header().Set("X-Checksum", "v")
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	io.ReadAll(resp.Body)
	if resp.Trailer.Get("X-Checksum") != "v" {
		t.Fatalf("trailer = %v", resp.Trailer)
	}
}

// Chunked response trailers sanitize CRLF/control bytes and drop non-token keys,
// matching main response header injection protection.
func TestResponseTrailerSanitizesCRLF(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Trailer", "X-Checksum, Bad Key")
		_, _ = w.WriteString("body")
		w.Header().Set("X-Checksum", "abc\r\nX-Injected: evil")
		w.Header().Set("Bad Key", "ignored")
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	_, _ = io.ReadAll(resp.Body)
	if got := resp.Trailer.Get("X-Checksum"); got != "abcX-Injected: evil" {
		t.Fatalf("X-Checksum trailer = %q, want sanitized value", got)
	}
	if got := resp.Trailer.Get("X-Injected"); got != "" {
		t.Fatalf("injected trailer present: %q", got)
	}
	if got := resp.Trailer.Get("Bad Key"); got != "" {
		t.Fatalf("non-token trailer present: %q", got)
	}
}

// Content-Length with multiple Writes: first coalesces head+body, rest write
// directly.
func TestResponseCLMultiWrite(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Content-Length", "10")
		w.Write([]byte("abcde"))
		w.Write([]byte("fghij"))
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "abcdefghij" {
		t.Fatalf("body = %q", body)
	}
}

// Flush sends the head immediately; a later Write goes directly (head already
// sent).
func TestResponseFlushThenWrite(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Content-Length", "4")
		w.Flush()
		w.Write([]byte("data"))
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "data" {
		t.Fatalf("body = %q", body)
	}
}

// readRawHead reads the status line and headers up to the blank line.
func readRawHead(t *testing.T, br *bufio.Reader) string {
	t.Helper()
	var sb strings.Builder
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read head: %v", err)
		}
		sb.WriteString(line)
		if line == "\r\n" {
			return sb.String()
		}
	}
}

// A chunked response must not also carry Content-Length (RFC 9112 §6.1).
func TestResponseNoCLWithChunked(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Content-Length", "5")
		w.Header().Set("Transfer-Encoding", "chunked")
		_, _ = w.WriteString("hello")
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	head := readRawHead(t, br)
	if strings.Contains(head, "Content-Length") {
		t.Fatalf("chunked response also carries Content-Length:\n%s", head)
	}
}

// A HEAD response with chunked framing must not emit a chunked terminator body
// (a pipelined GET after it must still parse cleanly).
func TestHeadNoChunkedTerminator(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Transfer-Encoding", "chunked")
		_, _ = w.WriteString("hello")
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "HEAD / HTTP/1.1\r\nHost: x\r\n\r\nGET / HTTP/1.1\r\nHost: x\r\n\r\n")
	r1 := readResp(t, br, "HEAD")
	if r1.StatusCode != 200 {
		t.Fatalf("HEAD status = %d", r1.StatusCode)
	}
	r2 := readResp(t, br, "GET")
	b2, _ := io.ReadAll(r2.Body)
	if r2.StatusCode != 200 || string(b2) != "hello" {
		t.Fatalf("pipelined GET after HEAD: status=%d body=%q (HEAD leaked a body)", r2.StatusCode, b2)
	}
}

// Handler-set header values must not inject extra fields via CRLF.
func TestResponseHeaderInjection(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Location", "http://x/\r\nSet-Cookie: evil=1")
		_, _ = w.WriteString("ok")
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	head := readRawHead(t, br)
	// The CRLF must not start a new header field (it may be stripped into the
	// Location value, but no injected Set-Cookie field line may appear).
	if strings.Contains(head, "\r\nSet-Cookie:") {
		t.Fatalf("header injection succeeded:\n%s", head)
	}
}

// An interim 1xx (Early Hints) via WriteHeader+Flush must not poison the final
// response: the 200 and its body still go out.
func TestInterim1xxThenFinal(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Link", "</style.css>; rel=preload")
		w.WriteHeader(103)
		_ = w.Flush()
		w.Header().Del("Link")
		w.WriteHeader(200)
		_, _ = w.WriteString("final")
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	interim := readResp(t, br, "GET")
	if interim.StatusCode != 103 {
		t.Fatalf("interim status = %d, want 103", interim.StatusCode)
	}
	final := readResp(t, br, "GET")
	body, _ := io.ReadAll(final.Body)
	if final.StatusCode != 200 || string(body) != "final" {
		t.Fatalf("final status=%d body=%q, want 200 final", final.StatusCode, body)
	}
}

// A 204 response must not carry Content-Length (RFC 9110 §6.4.1).
func Test204NoContentLength(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Content-Length", "5")
		w.WriteHeader(204)
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	head := readRawHead(t, br)
	if strings.Contains(head, "Content-Length") {
		t.Fatalf("204 carries Content-Length:\n%s", head)
	}
}

// SendFile cannot zero-copy through chunked framing: it refuses, and the handler
// can fall back to a chunked Write.
func TestSendFileChunkedUnsupported(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "sf")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("hello")
	_ = f.Close()
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Transfer-Encoding", "chunked")
		if _, err := w.SendFile(f, 0, 5); err != nil {
			_, _ = w.WriteString("fallback")
		}
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "fallback" {
		t.Fatalf("body = %q, want fallback (chunked SendFile must refuse)", body)
	}
}

// WriteShared likewise cannot zero-copy through chunked framing.
func TestWriteSharedChunkedUnsupported(t *testing.T) {
	shared := uio.NewSharedBuffer([]byte("payload"))
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Transfer-Encoding", "chunked")
		if _, err := w.WriteShared(shared); err != nil {
			_, _ = w.WriteString("fallback")
		}
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "fallback" {
		t.Fatalf("body = %q, want fallback (chunked WriteShared must refuse)", body)
	}
}

// SwitchProtocols refuses a request that is not an Upgrade.
func TestSwitchProtocolsNoUpgrade(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		if _, err := w.SwitchProtocols("chat"); err != nil {
			_, _ = w.WriteString("refused")
		} else {
			_, _ = w.WriteString("accepted")
		}
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "refused" {
		t.Fatalf("body = %q, want refused (no Upgrade)", body)
	}
}

// SwitchProtocols refuses a protocol that is not a token (injection vector).
func TestSwitchProtocolsInvalidToken(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		if _, err := w.SwitchProtocols("bad\r\nproto"); err != nil {
			_, _ = w.WriteString("refused")
		}
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\nConnection: upgrade\r\nUpgrade: chat\r\n\r\n")
	resp := readResp(t, br, "GET")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "refused" {
		t.Fatalf("body = %q, want refused (invalid protocol token)", body)
	}
}

// A handler header whose name is not a token is dropped, not injected.
func TestSanitizeInvalidHeaderKey(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Bad\r\nKey", "v")
		w.Header().Set("Good", "ok")
		_, _ = w.WriteString("body")
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	head := readRawHead(t, br)
	if strings.Contains(head, "Key: v") {
		t.Fatalf("invalid header key not dropped:\n%s", head)
	}
	if !strings.Contains(head, "Good: ok") {
		t.Fatalf("valid header missing:\n%s", head)
	}
}

// Response trailers support multiple Trailer declarations, multi-value fields,
// TrailerPrefix (set before or after Write), Content-Length override to
// chunked, withholding pre-declared/prefixed keys from the head, and rejecting
// RFC-forbidden trailer names.
func TestResponseTrailerFullSemantics(t *testing.T) {
	mux := NewServeMux()
	mux.HandleFunc("GET /multi", func(w ResponseWriter, _ *Request) {
		w.Header().Add("Trailer", "X-Alpha, X-Beta")
		w.Header().Add("Trailer", "X-Gamma, x-alpha, Content-Length, If-Match")
		// Pre-declared key set before WriteHeader must appear only in trailers.
		w.Header().Set("X-Beta", "pre-set")
		// Explicit Content-Length conflicts with Trailer and must switch to chunked.
		w.Header().Set("Content-Length", "5")
		w.Header().Set(TrailerPrefix+"X-Pre-Dyn", "before-write")
		_, _ = w.WriteString("hello")
		w.Header().Add("X-Alpha", "a1")
		w.Header().Add("X-Alpha", "a2")
		w.Header().Set("X-Gamma", "g1")
		w.Header().Set("If-Match", "forbidden")
		w.Header().Set(TrailerPrefix+"X-Post-Dyn", "after-write")
		w.Header().Set(TrailerPrefix+"Content-Type", "forbidden/type")
	})
	mux.HandleFunc("GET /prefix-only", func(w ResponseWriter, _ *Request) {
		// No Trailer header at all: only TrailerPrefix after Write.
		_, _ = w.WriteString("stream")
		w.Header().Add(TrailerPrefix+"X-Dyn", "d1")
		w.Header().Add(TrailerPrefix+"X-Dyn", "d2")
	})

	addr := startServer(t, mux, Options{})
	client := &http.Client{}

	// 1. Multi-header, multi-value, Content-Length override, forbidden filter.
	resp, err := client.Get("http://" + addr + "/multi")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "hello" {
		t.Fatalf("body = %q, want hello", body)
	}
	if resp.Header.Get("X-Beta") != "" {
		t.Fatalf("pre-declared trailer leaked into Header: %q", resp.Header.Get("X-Beta"))
	}
	if resp.Header.Get("Content-Length") != "" {
		t.Fatalf("Content-Length should be dropped for chunked trailer response: %q", resp.Header.Get("Content-Length"))
	}
	for k := range resp.Header {
		if strings.HasPrefix(k, TrailerPrefix) {
			t.Fatalf("TrailerPrefix key leaked into Header: %q", k)
		}
	}
	if got := resp.Trailer.Values("X-Alpha"); len(got) != 2 || got[0] != "a1" || got[1] != "a2" {
		t.Fatalf("Trailer X-Alpha = %v, want [a1 a2]", got)
	}
	if got := resp.Trailer.Get("X-Beta"); got != "pre-set" {
		t.Fatalf("Trailer X-Beta = %q, want pre-set", got)
	}
	if got := resp.Trailer.Get("X-Gamma"); got != "g1" {
		t.Fatalf("Trailer X-Gamma = %q, want g1", got)
	}
	if got := resp.Trailer.Get("X-Pre-Dyn"); got != "before-write" {
		t.Fatalf("Trailer X-Pre-Dyn = %q, want before-write", got)
	}
	if got := resp.Trailer.Get("X-Post-Dyn"); got != "after-write" {
		t.Fatalf("Trailer X-Post-Dyn = %q, want after-write", got)
	}
	if got := resp.Trailer.Get("If-Match"); got != "" {
		t.Fatalf("forbidden trailer If-Match emitted: %q", got)
	}
	if got := resp.Trailer.Get("Content-Type"); got != "" {
		t.Fatalf("forbidden trailer Content-Type emitted: %q", got)
	}
	if got := resp.Trailer.Get("Content-Length"); got != "" {
		t.Fatalf("forbidden trailer Content-Length emitted: %q", got)
	}

	// 2. Dynamic TrailerPrefix only (no Trailer header declared).
	resp2, err := client.Get("http://" + addr + "/prefix-only")
	if err != nil {
		t.Fatal(err)
	}
	body2, err := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if string(body2) != "stream" {
		t.Fatalf("body2 = %q, want stream", body2)
	}
	if got := resp2.Trailer.Values("X-Dyn"); len(got) != 2 || got[0] != "d1" || got[1] != "d2" {
		t.Fatalf("Trailer X-Dyn = %v, want [d1 d2]", got)
	}
}
