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

package uhttp_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/uhttp"
)

func startUHTTPServer(t *testing.T, h uhttp.Handler, opts uhttp.Options, listenOpts ...uio.ListenOption) (string, *http.Client) {
	t.Helper()
	opts.Handler = h
	srv := uhttp.NewServer(opts)
	done := make(chan error, 1)
	go func() { done <- srv.Serve() }()
	var (
		ln  uio.Listener
		err error
	)
	deadline := time.Now().Add(5 * time.Second)
	for {
		ln, err = srv.Listen("127.0.0.1:0", listenOpts...)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Listen: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
	tr := &http.Transport{DisableCompression: true, MaxIdleConnsPerHost: 16}
	cli := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	t.Cleanup(func() {
		tr.CloseIdleConnections()
		_ = ln.Close()
		_ = srv.Close()
		<-done
	})
	return "http://" + ln.Addr().String(), cli
}

// TestResponseReadFromAndLayeredOwnedPaths exercises io.Copy / ReadFrom over
// regular files, LimitedReader, non-regular files (pipes), chunked/HEAD/CL
// overflow, layered owned-buffer writes (small, large, chunked, oversized
// header growth), WriteShared/SendFile contracts, and SwitchProtocols errors.
func TestResponseReadFromAndLayeredOwnedPaths(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 2048) // 32 KiB
	filePath := filepath.Join(t.TempDir(), "data.bin")
	if err := os.WriteFile(filePath, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	clErrCh := make(chan error, 1)
	chunkSFErrCh := make(chan error, 1)
	chunkWSErrCh := make(chan error, 1)
	badSwitchErrCh := make(chan error, 1)
	lateSwitchErrCh := make(chan error, 1)
	mux := uhttp.NewServeMux()

	mux.HandleFunc("GET /copy-file-cl", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		f, err := os.Open(filePath)
		if err != nil {
			uhttp.Error(w, err.Error(), uhttp.StatusInternalError)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		_, _ = io.Copy(w, f)
	})

	mux.HandleFunc("GET /copy-limited", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		f, err := os.Open(filePath)
		if err != nil {
			return
		}
		defer f.Close()
		_, _ = f.Seek(16, io.SeekStart)
		w.Header().Set("Content-Length", "128")
		// Zero-limit LimitedReader is a no-op; positive limit copies 128 bytes.
		_, _ = io.Copy(w, &io.LimitedReader{R: f, N: 0})
		_, _ = io.Copy(w, &io.LimitedReader{R: f, N: 128})
		// File already at EOF is also a no-op.
		_, _ = f.Seek(0, io.SeekEnd)
		_, _ = io.Copy(w, f)
	})

	mux.HandleFunc("GET /copy-chunked", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		f, err := os.Open(filePath)
		if err != nil {
			return
		}
		defer f.Close()
		_, _ = io.Copy(w, &io.LimitedReader{R: f, N: 256})
	})

	mux.HandleFunc("GET /copy-cl-overflow", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		f, err := os.Open(filePath)
		if err != nil {
			return
		}
		defer f.Close()
		w.Header().Set("Content-Length", "16")
		_, err = io.Copy(w, f)
		clErrCh <- err
		_, _ = w.WriteString("0123456789abcdef")
	})

	mux.HandleFunc("GET /copy-pipe-and-reader", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		pr, pw, err := os.Pipe()
		if err != nil {
			return
		}
		go func() {
			_, _ = pw.WriteString("from-pipe|")
			_ = pw.Close()
		}()
		defer pr.Close()
		_, _ = io.Copy(w, pr)
		_, _ = io.Copy(w, strings.NewReader("from-reader"))
	})

	mux.HandleFunc("GET /sendfile-and-shared-edges", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		f, err := os.Open(filePath)
		if err != nil {
			return
		}
		defer f.Close()
		// Chunked response refuses SendFile and WriteShared with ErrUnsupported.
		_, err = w.SendFile(f, 0, 16)
		chunkSFErrCh <- err
		sb := uio.AcquireBuffer(4)
		_, _ = sb.WriteString("abcd")
		var shared uio.SharedBuffer
		shared.InitOwned(sb)
		defer shared.Release()
		_, err = w.WriteShared(&shared)
		chunkWSErrCh <- err
		_, _ = w.WriteString("ok")
	})

	mux.HandleFunc("HEAD /head-sendfile-shared", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		f, err := os.Open(filePath)
		if err != nil {
			return
		}
		defer f.Close()
		w.Header().Set("Content-Length", "16")
		_, _ = w.SendFile(f, 0, 16)
		sb := uio.AcquireBuffer(4)
		_, _ = sb.WriteString("abcd")
		var shared uio.SharedBuffer
		shared.InitOwned(sb)
		defer shared.Release()
		_, _ = w.WriteShared(&shared)
	})

	mux.HandleFunc("GET /large-headers-and-chunked-owned", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		// Force ensureOwnedCap to grow ownedBuf on a layered connection and
		// exercise both small (<=384B) and large (>384B) chunked writes plus trailers.
		w.Header().Set("Trailer", "X-Digest, , X-Missing")
		for i := 0; i < 40; i++ {
			w.Header().Set(fmt.Sprintf("X-Pad-%02d", i), strings.Repeat("v", 200))
		}
		_, _ = w.WriteString("small-chunk-")
		_ = w.Flush()
		_, _ = w.Write(bytes.Repeat([]byte("L"), 1024))
		w.Header().Set("X-Digest", "sha256-ok")
	})

	mux.HandleFunc("GET /switch-bad", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		_, err := w.SwitchProtocols("bad\r\nproto")
		badSwitchErrCh <- err
		w.WriteHeader(uhttp.StatusOK)
		_, err = w.SwitchProtocols("websocket")
		lateSwitchErrCh <- err
		_, _ = w.WriteString("done")
	})

	// Run on a layered listener so responseWriter uses ownedBuf + WriteOwned too.
	url, cli := startUHTTPServer(t, mux, uhttp.Options{}, uio.WithLayers(uio.PassThroughLayer))

	// 1. Copy regular file with Content-Length.
	resp, err := cli.Get(url + "/copy-file-cl")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !bytes.Equal(got, payload) {
		t.Fatalf("/copy-file-cl = %d len=%d, want 200 len=%d", resp.StatusCode, len(got), len(payload))
	}

	// 2. Copy LimitedReader + zero limit + EOF.
	resp, err = cli.Get(url + "/copy-limited")
	if err != nil {
		t.Fatal(err)
	}
	got, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !bytes.Equal(got, payload[16:144]) {
		t.Fatalf("/copy-limited = %d len=%d", resp.StatusCode, len(got))
	}

	// 3. Copy chunked fallback.
	resp, err = cli.Get(url + "/copy-chunked")
	if err != nil {
		t.Fatal(err)
	}
	got, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !bytes.Equal(got, payload[:256]) {
		t.Fatalf("/copy-chunked = %d len=%d", resp.StatusCode, len(got))
	}

	// 4. Copy exceeding Content-Length -> ErrContentLength.
	resp, err = cli.Get(url + "/copy-cl-overflow")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if clErr := <-clErrCh; !errors.Is(clErr, uhttp.ErrContentLength) {
		t.Fatalf("clErr = %v, want ErrContentLength", clErr)
	}

	// 5. Copy non-regular file (pipe) and non-file reader.
	resp, err = cli.Get(url + "/copy-pipe-and-reader")
	if err != nil {
		t.Fatal(err)
	}
	got, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(got) != "from-pipe|from-reader" {
		t.Fatalf("/copy-pipe-and-reader = %q", got)
	}

	// 6. SendFile / WriteShared refused on chunked response.
	resp, err = cli.Get(url + "/sendfile-and-shared-edges")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if chunkSFErr, chunkWSErr := <-chunkSFErrCh, <-chunkWSErrCh; !errors.Is(chunkSFErr, uhttp.ErrUnsupported) || !errors.Is(chunkWSErr, uhttp.ErrUnsupported) {
		t.Fatalf("chunked SF=%v WS=%v, want ErrUnsupported", chunkSFErr, chunkWSErr)
	}

	// 7. HEAD suppresses SendFile / WriteShared bodies.
	resp, err = cli.Head(url + "/head-sendfile-shared")
	if err != nil {
		t.Fatal(err)
	}
	got, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || len(got) != 0 {
		t.Fatalf("HEAD = %d len=%d", resp.StatusCode, len(got))
	}

	// 8. Large headers + chunked ownedBuf growth + trailer.
	resp, err = cli.Get(url + "/large-headers-and-chunked-owned")
	if err != nil {
		t.Fatal(err)
	}
	got, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	wantBody := "small-chunk-" + strings.Repeat("L", 1024)
	if string(got) != wantBody || resp.Trailer.Get("X-Digest") != "sha256-ok" {
		t.Fatalf("large chunked len=%d trailer=%q", len(got), resp.Trailer.Get("X-Digest"))
	}

	// 9. SwitchProtocols with Upgrade header + invalid token / post-WriteHeader.
	addr := strings.TrimPrefix(url, "http://")
	rc, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	_ = rc.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(rc, "GET /switch-bad HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
	rawResp, err := http.ReadResponse(bufio.NewReader(rc), &http.Request{Method: "GET"})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(rawResp.Body)
	rawResp.Body.Close()
	if badSwitchErr, lateSwitchErr := <-badSwitchErrCh, <-lateSwitchErrCh; !errors.Is(badSwitchErr, uhttp.ErrUnsupported) || !errors.Is(lateSwitchErr, uhttp.ErrUnsupported) {
		t.Fatalf("SwitchProtocols bad=%v late=%v, want ErrUnsupported", badSwitchErr, lateSwitchErr)
	}
}

// TestMultipartStreamErrorAndEdgePaths covers NewMultipartStream error
// validation, malformed bodies, mixed media types, and limit breaches.
func TestMultipartStreamErrorAndEdgePaths(t *testing.T) {
	// Invalid Content-Type inputs to NewMultipartStream, plus nil body treated as empty.
	if msNil, err := uhttp.NewMultipartStream("multipart/form-data; boundary=abc", nil, uhttp.MultipartLimits{}); err != nil {
		t.Fatalf("nil reader returned err %v", err)
	} else {
		for _, perr := range msNil.Files() {
			if perr == nil {
				t.Fatal("nil reader yielded a part")
			}
		}
	}
	if _, err := uhttp.NewMultipartStream("", strings.NewReader(""), uhttp.MultipartLimits{}); !errors.Is(err, uhttp.ErrNotMultipart) {
		t.Fatalf("empty CT = %v, want ErrNotMultipart", err)
	}
	if _, err := uhttp.NewMultipartStream("application/json", strings.NewReader(""), uhttp.MultipartLimits{}); !errors.Is(err, uhttp.ErrNotMultipart) {
		t.Fatalf("json CT = %v, want ErrNotMultipart", err)
	}
	if _, err := uhttp.NewMultipartStream("multipart/form-data", strings.NewReader(""), uhttp.MultipartLimits{}); !errors.Is(err, uhttp.ErrMissingBoundary) {
		t.Fatalf("missing boundary = %v, want ErrMissingBoundary", err)
	}
	if _, err := uhttp.NewMultipartStream("multipart/form-data; ;;;", strings.NewReader(""), uhttp.MultipartLimits{}); !errors.Is(err, uhttp.ErrNotMultipart) {
		t.Fatalf("malformed CT = %v, want ErrNotMultipart", err)
	}

	// multipart/mixed with valid file + post-EOF Read returning io.EOF + negative limits.
	mixedBody := "--b1\r\nContent-Disposition: attachment; name=\"f\"; filename=\"a.txt\"\r\nContent-Type: text/plain\r\n\r\nhello\r\n--b1--\r\n"
	ms, err := uhttp.NewMultipartStream("multipart/mixed; boundary=b1", strings.NewReader(mixedBody), uhttp.MultipartLimits{
		MaxFieldBytes: -1,
		MaxFields:     -1,
	})
	if err != nil {
		t.Fatalf("multipart/mixed: %v", err)
	}
	var fileCount int
	for part, perr := range ms.Files() {
		if perr != nil {
			t.Fatalf("Files err: %v", perr)
		}
		fileCount++
		data, rerr := io.ReadAll(part)
		if rerr != nil || string(data) != "hello" {
			t.Fatalf("part = (%q, %v)", data, rerr)
		}
		// Second read after EOF returns io.EOF immediately.
		var buf [4]byte
		if n, rerr := part.Read(buf[:]); n != 0 || rerr != io.EOF {
			t.Fatalf("post-EOF Read = (%d, %v), want (0, EOF)", n, rerr)
		}
	}
	if fileCount != 1 {
		t.Fatalf("fileCount = %d, want 1", fileCount)
	}

	// MaxFields limit breach.
	fieldsBody := "--b2\r\nContent-Disposition: form-data; name=\"k1\"\r\n\r\nv1\r\n--b2\r\nContent-Disposition: form-data; name=\"k2\"\r\n\r\nv2\r\n--b2--\r\n"
	ms2, err := uhttp.NewMultipartStream("multipart/form-data; boundary=b2", strings.NewReader(fieldsBody), uhttp.MultipartLimits{MaxFields: 1})
	if err != nil {
		t.Fatal(err)
	}
	var gotErr error
	for _, perr := range ms2.Files() {
		if perr != nil {
			gotErr = perr
			break
		}
	}
	if !errors.Is(gotErr, uhttp.ErrTooManyFields) {
		t.Fatalf("MaxFields err = %v, want ErrTooManyFields", gotErr)
	}

	// MaxFieldBytes limit breach.
	ms3, err := uhttp.NewMultipartStream("multipart/form-data; boundary=b2", strings.NewReader(fieldsBody), uhttp.MultipartLimits{MaxFieldBytes: 1})
	if err != nil {
		t.Fatal(err)
	}
	gotErr = nil
	for _, perr := range ms3.Files() {
		if perr != nil {
			gotErr = perr
			break
		}
	}
	if !errors.Is(gotErr, uhttp.ErrFieldTooLarge) {
		t.Fatalf("MaxFieldBytes err = %v, want ErrFieldTooLarge", gotErr)
	}

	// MaxFiles limit breach.
	twoFiles := "--b3\r\nContent-Disposition: form-data; name=\"f1\"; filename=\"1.txt\"\r\n\r\na\r\n--b3\r\nContent-Disposition: form-data; name=\"f2\"; filename=\"2.txt\"\r\n\r\nb\r\n--b3--\r\n"
	ms4, err := uhttp.NewMultipartStream("multipart/form-data; boundary=b3", strings.NewReader(twoFiles), uhttp.MultipartLimits{MaxFiles: 1})
	if err != nil {
		t.Fatal(err)
	}
	gotErr = nil
	for _, perr := range ms4.Files() {
		if perr != nil {
			gotErr = perr
			break
		}
	}
	if !errors.Is(gotErr, uhttp.ErrTooManyFiles) {
		t.Fatalf("MaxFiles err = %v, want ErrTooManyFiles", gotErr)
	}

	// MaxFileBytes exceeded while draining unread remainder on next iteration.
	ms5, err := uhttp.NewMultipartStream("multipart/form-data; boundary=b4", strings.NewReader(
		"--b4\r\nContent-Disposition: form-data; name=\"f1\"; filename=\"1.txt\"\r\n\r\n0123456789\r\n--b4--\r\n",
	), uhttp.MultipartLimits{MaxFileBytes: 4})
	if err != nil {
		t.Fatal(err)
	}
	gotErr = nil
	for _, perr := range ms5.Files() {
		if perr != nil {
			gotErr = perr
			break
		}
		// Intentionally do not read part; next iteration must drain and hit MaxFileBytes.
	}
	// MaxFileBytes exceeded while reading + repeat read returns ErrFileTooLarge + stale read returns ErrClosedPipe.
	ms6, err := uhttp.NewMultipartStream("multipart/form-data; boundary=b5", strings.NewReader(
		"--b5\r\nContent-Disposition: form-data; name=\"f1\"; filename=\"1.txt\"\r\n\r\n0123456789\r\n--b5--\r\n",
	), uhttp.MultipartLimits{MaxFileBytes: 4})
	if err != nil {
		t.Fatal(err)
	}
	var stalePart *uhttp.FilePart
	for part, perr := range ms6.Files() {
		if perr != nil {
			break
		}
		stalePart = part
		if _, rerr := io.ReadAll(part); !errors.Is(rerr, uhttp.ErrFileTooLarge) {
			t.Fatalf("ReadAll over MaxFileBytes = %v, want ErrFileTooLarge", rerr)
		}
		var b [4]byte
		if _, rerr := part.Read(b[:]); !errors.Is(rerr, uhttp.ErrFileTooLarge) {
			t.Fatalf("second Read after ErrFileTooLarge = %v, want ErrFileTooLarge", rerr)
		}
		break
	}
	if stalePart != nil {
		var b [4]byte
		if _, rerr := stalePart.Read(b[:]); !errors.Is(rerr, io.ErrClosedPipe) {
			t.Fatalf("Read on stale FilePart = %v, want io.ErrClosedPipe", rerr)
		}
	}
}

type rejectExecutor struct{}

func (rejectExecutor) Submit(uio.IOTask) bool         { return false }
func (rejectExecutor) SubmitBatch([]uio.IOTask) int   { return 0 }

// TestLowercaseHeadersAndLayeredSmallBodyPaths exercises case-insensitive
// framing/connection/expect/upgrade header parsing, zero-copy small body detach
// on layered connections (normal, panic, and executor-refusal 503), and
// SendFile gated piece-streaming fallback.
func TestLowercaseHeadersAndLayeredSmallBodyPaths(t *testing.T) {
	t.Run("lowercase-headers-and-parser-rejections", func(t *testing.T) {
		mux := uhttp.NewServeMux()
		mux.HandleFunc("POST /echo", func(w uhttp.ResponseWriter, r *uhttp.Request) {
			body, _ := io.ReadAll(r.Body)
			w.Header().Set("X-Upgrade", r.UpgradeProtocol)
			_, _ = w.Write(body)
		})
		url, _ := startUHTTPServer(t, mux, uhttp.Options{}, uio.WithLayers(uio.PassThroughLayer))
		addr := strings.TrimPrefix(url, "http://")

		sendRaw := func(raw string) *http.Response {
			c, err := net.DialTimeout("tcp", addr, 3*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(5 * time.Second))
			_, _ = io.WriteString(c, raw)
			resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: "POST"})
			if err != nil {
				t.Fatalf("ReadResponse for %q: %v", raw[:min(40, len(raw))], err)
			}
			_, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
			return resp
		}

		// 1. Lowercase host, content-length, connection, upgrade headers on layered small-body POST.
		resp := sendRaw("POST /echo HTTP/1.1\r\nhost: example.com\r\ncontent-length: 5\r\nconnection: close\r\nupgrade: h2c\r\n\r\nhello")
		if resp.StatusCode != 200 || resp.Header.Get("X-Upgrade") != "h2c" {
			t.Fatalf("lowercase CL POST = %d upgrade=%q", resp.StatusCode, resp.Header.Get("X-Upgrade"))
		}

		// 2. Lowercase transfer-encoding + expect: 100-continue.
		c, err := net.DialTimeout("tcp", addr, 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = io.WriteString(c, "POST /echo HTTP/1.1\r\nhost: example.com\r\ntransfer-encoding: chunked\r\nexpect: 100-continue\r\nconnection: close\r\n\r\n")
		br := bufio.NewReader(c)
		line, err := br.ReadString('\n')
		if err != nil || !strings.Contains(line, "100 Continue") {
			t.Fatalf("expected 100 Continue, got %q err=%v", line, err)
		}
		_, _ = br.ReadString('\n') // blank line after 100 Continue
		_, _ = io.WriteString(c, "4\r\nping\r\n0\r\n\r\n")
		resp2, err := http.ReadResponse(br, &http.Request{Method: "POST"})
		if err != nil {
			t.Fatal(err)
		}
		got2, _ := io.ReadAll(resp2.Body)
		resp2.Body.Close()
		_ = c.Close()
		if resp2.StatusCode != 200 || string(got2) != "ping" {
			t.Fatalf("lowercase chunked+expect = %d %q", resp2.StatusCode, got2)
		}

		// 3. Malformed HTTP requests rejected by parser.
		badCases := []struct {
			raw  string
			want int
		}{
			{"POST /echo HTTP/1.1\r\nhost: x\r\nexpect: bogus\r\n\r\n", 417},
			{"GET / HTTP/2.0\r\nHost: x\r\n\r\n", 505},
			{"GET / HTTP/1.1\r\nHost : x\r\n\r\n", 400},
			{"GET / HTTP/1.1\r\nHost: x\r\n obs-fold: y\r\n\r\n", 400},
			{"GET /" + strings.Repeat("a", 9000) + " HTTP/1.1\r\nHost: x\r\n\r\n", 414},
			{"BAD\x01METHOD / HTTP/1.1\r\nHost: x\r\n\r\n", 400},
			{"GET / HTTP/1.1\r\nHost: x\r\nX-Ctrl: a\x00b\r\n\r\n", 400},
		}
		for _, bc := range badCases {
			r := sendRaw(bc.raw)
			if r.StatusCode != bc.want {
				t.Fatalf("bad request %q: status = %d, want %d", bc.raw[:min(32, len(bc.raw))], r.StatusCode, bc.want)
			}
		}
	})

	t.Run("layered-small-body-panic-and-executor-503", func(t *testing.T) {
		// 1. Panic inside handler with detached small body on layered conn releases bodyBuf cleanly.
		urlPanic, _ := startUHTTPServer(t, uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			panic(uhttp.ErrAbortHandler)
		}), uhttp.Options{}, uio.WithLayers(uio.PassThroughLayer))
		c, err := net.DialTimeout("tcp", strings.TrimPrefix(urlPanic, "http://"), 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = io.WriteString(c, "POST /p HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\n0123456789")
		if _, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: "POST"}); err == nil {
			t.Fatal("expected aborted connection on ErrAbortHandler")
		}
		_ = c.Close()

		// 2. Executor refusing Submit answers 503 and releases detached bodyBuf.
		url503, cli503 := startUHTTPServer(t, uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			_, _ = w.WriteString("unreachable")
		}), uhttp.Options{Executor: rejectExecutor{}}, uio.WithLayers(uio.PassThroughLayer))
		resp, err := cli503.Post(url503+"/x", "text/plain", strings.NewReader("small-body"))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != uhttp.StatusServiceUnavailable {
			t.Fatalf("refused executor status = %d, want 503", resp.StatusCode)
		}
	})

	t.Run("sendfile-stream-pieces-fallback-and-gated-write", func(t *testing.T) {
		// Small MaxOutboundBuffered + layered connection + SendFile(f, -1, -1)
		// triggers sendFileStreamPieces when outbound already sits at limit, and
		// large Write triggers writeGated chunking under backpressure.
		fileData := bytes.Repeat([]byte("S"), 64<<10)
		fpath := filepath.Join(t.TempDir(), "stream.bin")
		if err := os.WriteFile(fpath, fileData, 0o600); err != nil {
			t.Fatal(err)
		}
		bigWrite := bytes.Repeat([]byte("W"), 128<<10)
		mux := uhttp.NewServeMux()
		mux.HandleFunc("GET /sf-pieces", func(w uhttp.ResponseWriter, r *uhttp.Request) {
			f, err := os.Open(fpath)
			if err != nil {
				return
			}
			defer f.Close()
			w.Header().Set("Content-Length", strconv.Itoa(len(fileData)+16))
			_, _ = w.Write(bytes.Repeat([]byte("H"), 16))
			_, _ = w.SendFile(f, -1, -1)
		})
		mux.HandleFunc("GET /gated-big", func(w uhttp.ResponseWriter, r *uhttp.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(bigWrite)))
			_, _ = w.Write(bigWrite)
		})
		url, cli := startUHTTPServer(t, mux, uhttp.Options{MaxOutboundBuffered: 4 << 10}, uio.WithLayers(uio.PassThroughLayer))

		resp, err := cli.Get(url + "/sf-pieces")
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		want := append(bytes.Repeat([]byte("H"), 16), fileData...)
		if resp.StatusCode != 200 || !bytes.Equal(got, want) {
			t.Fatalf("/sf-pieces = %d len=%d, want 200 len=%d", resp.StatusCode, len(got), len(want))
		}

		resp2, err := cli.Get(url + "/gated-big")
		if err != nil {
			t.Fatal(err)
		}
		got2, _ := io.ReadAll(resp2.Body)
		resp2.Body.Close()
		if resp2.StatusCode != 200 || !bytes.Equal(got2, bigWrite) {
			t.Fatalf("/gated-big = %d len=%d, want 200 len=%d", resp2.StatusCode, len(got2), len(bigWrite))
		}
	})

	t.Run("plain-large-headers-chunked-and-cl-gated", func(t *testing.T) {
		// On a plain native socket (asyncCoalesceCap = 4.5 KiB), response headers > 5 KiB
		// ensure the very first body Write exceeds coalesceCap while headPending is still
		// true, hitting both <=384B and >384B branches of writeChunkFrame and writeGated.
		mux := uhttp.NewServeMux()
		addBigHeaders := func(w uhttp.ResponseWriter) {
			for i := 0; i < 30; i++ {
				w.Header().Set(fmt.Sprintf("X-Big-%02d", i), strings.Repeat("h", 200))
			}
		}
		mux.HandleFunc("GET /chunk-small", func(w uhttp.ResponseWriter, r *uhttp.Request) {
			addBigHeaders(w)
			_, _ = w.WriteString("tiny-chunk") // <= 384B with headPending
			_, _ = w.Write(bytes.Repeat([]byte("M"), 512))
		})
		mux.HandleFunc("GET /chunk-big", func(w uhttp.ResponseWriter, r *uhttp.Request) {
			addBigHeaders(w)
			_, _ = w.Write(bytes.Repeat([]byte("B"), 1024)) // > 384B with headPending
		})
		mux.HandleFunc("GET /cl-small", func(w uhttp.ResponseWriter, r *uhttp.Request) {
			addBigHeaders(w)
			w.Header().Set("Content-Length", "10")
			_, _ = w.WriteString("0123456789") // <= 384B with headPending
		})
		mux.HandleFunc("GET /cl-big", func(w uhttp.ResponseWriter, r *uhttp.Request) {
			addBigHeaders(w)
			w.Header().Set("Content-Length", strconv.Itoa(1024+8192))
			_, _ = w.Write(bytes.Repeat([]byte("C"), 1024)) // > 384B with headPending
			_, _ = w.Write(bytes.Repeat([]byte("D"), 8192)) // subsequent writeSlice
		})
		mux.HandleFunc("GET /proc-sendfile", func(w uhttp.ResponseWriter, r *uhttp.Request) {
			f, err := os.Open("/proc/version")
			if err != nil {
				w.WriteHeader(uhttp.StatusNoContent)
				return
			}
			defer f.Close()
			_, _ = w.SendFile(f, -1, -1)
		})
		url, cli := startUHTTPServer(t, mux, uhttp.Options{MaxOutboundBuffered: 8 << 10})

		for _, tc := range []struct {
			path string
			want string
		}{
			{"/chunk-small", "tiny-chunk" + strings.Repeat("M", 512)},
			{"/chunk-big", strings.Repeat("B", 1024)},
			{"/cl-small", "0123456789"},
			{"/cl-big", strings.Repeat("C", 1024) + strings.Repeat("D", 8192)},
		} {
			resp, err := cli.Get(url + tc.path)
			if err != nil {
				t.Fatalf("%s: %v", tc.path, err)
			}
			got, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 || string(got) != tc.want {
				t.Fatalf("%s = %d len=%d, want 200 len=%d", tc.path, resp.StatusCode, len(got), len(tc.want))
			}
		}
		if resp, err := cli.Get(url + "/proc-sendfile"); err == nil {
			_, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
	})

	t.Run("connect-edges-and-idle-watchdog", func(t *testing.T) {
		// 1. No ConnectDial -> 501.
		urlNo, _ := startUHTTPServer(t, nil, uhttp.Options{})
		c, err := net.DialTimeout("tcp", strings.TrimPrefix(urlNo, "http://"), 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = io.WriteString(c, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
		resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: "CONNECT"})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		_ = c.Close()
		if resp.StatusCode != 501 {
			t.Fatalf("CONNECT without dial status = %d, want 501", resp.StatusCode)
		}

		// 2. With ConnectDial + short ConnectTimeout + short ConnectIdleTimeout:
		//    invalid authority -> 400, dial error -> 502, idle tunnel closed by watchdog.
		echoLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer echoLn.Close()
		go func() {
			for {
				tc, err := echoLn.Accept()
				if err != nil {
					return
				}
				go func(nc net.Conn) {
					defer nc.Close()
					_, _ = io.Copy(nc, nc)
				}(tc)
			}
		}()

		urlConn, _ := startUHTTPServer(t, nil, uhttp.Options{
			ConnectTimeout:     2 * time.Second,
			ConnectIdleTimeout: 120 * time.Millisecond,
			ConnectDial: func(ctx context.Context, target string) (net.Conn, error) {
				if target == "fail.local:443" {
					return nil, errors.New("dial failed")
				}
				return (&net.Dialer{}).DialContext(ctx, "tcp", target)
			},
		})
		addr := strings.TrimPrefix(urlConn, "http://")

		// Invalid authority (no port) -> 400.
		c1, _ := net.DialTimeout("tcp", addr, 3*time.Second)
		_ = c1.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = io.WriteString(c1, "CONNECT bad-host HTTP/1.1\r\nHost: bad-host\r\n\r\n")
		r1, err := http.ReadResponse(bufio.NewReader(c1), &http.Request{Method: "CONNECT"})
		if err != nil {
			t.Fatal(err)
		}
		r1.Body.Close()
		_ = c1.Close()
		if r1.StatusCode != 400 {
			t.Fatalf("bad CONNECT authority = %d, want 400", r1.StatusCode)
		}

		// Dial failure -> 502.
		c2, _ := net.DialTimeout("tcp", addr, 3*time.Second)
		_ = c2.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = io.WriteString(c2, "CONNECT fail.local:443 HTTP/1.1\r\nHost: fail.local:443\r\n\r\n")
		r2, err := http.ReadResponse(bufio.NewReader(c2), &http.Request{Method: "CONNECT"})
		if err != nil {
			t.Fatal(err)
		}
		r2.Body.Close()
		_ = c2.Close()
		if r2.StatusCode != 502 {
			t.Fatalf("failed CONNECT dial = %d, want 502", r2.StatusCode)
		}

		// Live tunnel closed by idle watchdog after 120ms.
		c3, _ := net.DialTimeout("tcp", addr, 3*time.Second)
		defer c3.Close()
		_ = c3.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = fmt.Fprintf(c3, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", echoLn.Addr().String(), echoLn.Addr().String())
		br3 := bufio.NewReader(c3)
		r3, err := http.ReadResponse(br3, &http.Request{Method: "CONNECT"})
		if err != nil || r3.StatusCode != 200 {
			t.Fatalf("live CONNECT = (%v, %v)", r3, err)
		}
		_, _ = c3.Write([]byte("hi"))
		var echoBuf [2]byte
		if _, err := io.ReadFull(br3, echoBuf[:]); err != nil || string(echoBuf[:]) != "hi" {
			t.Fatalf("tunnel echo = (%q, %v)", echoBuf[:], err)
		}
		// Stay silent until idle watchdog closes the tunnel.
		if _, err := br3.ReadByte(); err == nil {
			t.Fatal("expected idle CONNECT tunnel to close")
		}
	})

	t.Run("serve-addrs-hooks-and-bad-addr", func(t *testing.T) {
		// 1. Invalid listen address returns listen error from Serve.
		srvBad := uhttp.NewServer(uhttp.Options{})
		if err := srvBad.Serve("tcp://256.256.256.256:99999"); err == nil {
			t.Fatal("expected listen error from Serve on invalid addr")
		}

		// 2. Serve with addrs + existing Events().Hooks invokes both OnStart and OnStop.
		startedCh := make(chan struct{})
		stoppedCh := make(chan struct{})
		srv := uhttp.NewServer(uhttp.Options{})
		srv.Events().Hooks = uio.FuncHandler{
			Start: func(*uio.Events) { close(startedCh) },
			Stop:  func(*uio.Events) { close(stoppedCh) },
		}
		done := make(chan error, 1)
		go func() { done <- srv.Serve("", "127.0.0.1:0") }()
		select {
		case <-startedCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for prevHooks.OnStart")
		}
		_ = srv.Close()
		<-done
		select {
		case <-stoppedCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for prevHooks.OnStop")
		}
	})

	t.Run("write-timeout-progress-and-nil-base-context", func(t *testing.T) {
		big := bytes.Repeat([]byte("P"), 4<<20)
		closedCtxDone := make(chan bool, 1)
		mux := uhttp.NewServeMux()
		mux.HandleFunc("GET /slow-drain", func(w uhttp.ResponseWriter, r *uhttp.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(big)))
			_, _ = w.Write(big)
		})
		mux.HandleFunc("GET /closed-nil-base", func(w uhttp.ResponseWriter, r *uhttp.Request) {
			// Wait until peer closes, then call r.Context() to hit closedBaseContext returning closedReqCtx.
			time.Sleep(60 * time.Millisecond)
			closedCtxDone <- (r.Context().Err() != nil)
		})
		url, _ := startUHTTPServer(t, mux, uhttp.Options{
			WriteTimeout: 500 * time.Millisecond,
			BaseContext:  func() context.Context { return nil },
		})
		addr := strings.TrimPrefix(url, "http://")

		// 1. Slow reader pauses briefly so outbound buffers and arms WriteTimeout,
		//    then drains the full 4 MiB response so noteWriteProgress clears wdAt.
		c, err := net.DialTimeout("tcp", addr, 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		_, _ = io.WriteString(c, "GET /slow-drain HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
		time.Sleep(40 * time.Millisecond)
		resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: "GET"})
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		_ = c.Close()
		if err != nil || len(got) != len(big) {
			t.Fatalf("/slow-drain = (%d, %v), want %d", len(got), err, len(big))
		}

		// 2. Peer closes before handler calls r.Context() with nil-returning BaseContext.
		c2, err := net.DialTimeout("tcp", addr, 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(c2, "GET /closed-nil-base HTTP/1.1\r\nHost: x\r\n\r\n")
		_ = c2.Close()
		select {
		case canceled := <-closedCtxDone:
			if !canceled {
				t.Fatal("expected canceled context after peer close")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for /closed-nil-base")
		}

		// 3. Oversize Content-Length (> MaxBodyBytes) -> 413 Content Too Large.
		url413, _ := startUHTTPServer(t, mux, uhttp.Options{MaxBodyBytes: 16})
		c3, err := net.DialTimeout("tcp", strings.TrimPrefix(url413, "http://"), 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer c3.Close()
		_ = c3.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = io.WriteString(c3, "POST /slow-drain HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\n")
		r413, err := http.ReadResponse(bufio.NewReader(c3), &http.Request{Method: "POST"})
		if err != nil {
			t.Fatal(err)
		}
		r413.Body.Close()
		if r413.StatusCode != uhttp.StatusContentTooLarge {
			t.Fatalf("oversize CL status = %d, want 413", r413.StatusCode)
		}

		// 4. Pipelined GET requests in a single write + r.Body.Close() on noBody.
		muxPipe := uhttp.NewServeMux()
		muxPipe.HandleFunc("GET /p", func(w uhttp.ResponseWriter, r *uhttp.Request) {
			if rc, ok := r.Body.(io.Closer); ok {
				_ = rc.Close() // exercises noBody.Close()
			}
			_, _ = w.WriteString("ok")
		})
		urlPipe, _ := startUHTTPServer(t, muxPipe, uhttp.Options{})
		cp, err := net.DialTimeout("tcp", strings.TrimPrefix(urlPipe, "http://"), 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer cp.Close()
		_ = cp.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = io.WriteString(cp, "GET /p HTTP/1.1\r\nHost: x\r\n\r\nGET /p HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
		brp := bufio.NewReader(cp)
		for i := 0; i < 2; i++ {
			rp, err := http.ReadResponse(brp, &http.Request{Method: "GET"})
			if err != nil {
				t.Fatalf("pipeline resp #%d: %v", i, err)
			}
			b, _ := io.ReadAll(rp.Body)
			rp.Body.Close()
			if rp.StatusCode != 200 || string(b) != "ok" {
				t.Fatalf("pipeline resp #%d = (%d, %q)", i, rp.StatusCode, b)
			}
		}

		// 5. WriteTimeout firing on a completely stalled client closes the connection,
		//    and Server.Listen after Shutdown returns net.ErrClosed.
		bigStall := bytes.Repeat([]byte("Z"), 8<<20)
		writeErrCh := make(chan error, 1)
		srvWT := uhttp.NewServer(uhttp.Options{
			WriteTimeout: 80 * time.Millisecond,
			Handler: uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
				w.Header().Set("Content-Length", strconv.Itoa(len(bigStall)))
				_, err := w.Write(bigStall)
				writeErrCh <- err
			}),
		})
		wtDone := make(chan error, 1)
		go func() { wtDone <- srvWT.Serve() }()
		var lnWT uio.Listener
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			var lerr error
			lnWT, lerr = srvWT.Listen("127.0.0.1:0")
			if lerr == nil {
				break
			}
			time.Sleep(time.Millisecond)
		}
		stalledCli, err := net.DialTimeout("tcp", lnWT.Addr().String(), 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(stalledCli, "GET /stall HTTP/1.1\r\nHost: x\r\n\r\n")
		// Never read from stalledCli; WriteTimeout must abort the server write.
		select {
		case werr := <-writeErrCh:
			if werr == nil {
				t.Log("kernel absorbed 8 MiB without stalling")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("WriteTimeout did not abort stalled write")
		}
		_ = stalledCli.Close()
		sctx, scancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = srvWT.Shutdown(sctx)
		scancel()
		<-wtDone
		if _, err := srvWT.Listen("127.0.0.1:0"); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("Listen after Shutdown = %v, want net.ErrClosed", err)
		}
	})
}
