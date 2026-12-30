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
)

func newBufio(c net.Conn) *bufio.Reader { return bufio.NewReader(c) }

func TestHTTPHandlerGet(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/hello", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Path", r.URL.Path)
		fmt.Fprintf(w, "hi %s", r.URL.Query().Get("name"))
	})
	addr := startServer(t, AdaptHandler(mux), Options{})
	resp, err := http.Get("http://" + addr + "/hello?name=bob")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "hi bob" || resp.Header.Get("X-Path") != "/hello" {
		t.Fatalf("body=%q path=%q", body, resp.Header.Get("X-Path"))
	}
}

func TestHTTPHandlerPostBody(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
		w.Write(body)
	})
	addr := startServer(t, AdaptHandler(h), Options{})
	resp, err := http.Post("http://"+addr+"/", "text/plain", strings.NewReader("payload-123"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "payload-123" {
		t.Fatalf("echo = %q", body)
	}
}

func TestHTTPHandlerChunked(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Write(body)
	})
	addr := startServer(t, AdaptHandler(h), Options{})
	// Send a chunked request via raw TCP.
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
	fmt.Fprintf(c, "4\r\nwiki\r\n5\r\npedia\r\n0\r\n\r\n")
	br := newBufio(c)
	req, _ := http.NewRequest("POST", "http://x/", nil)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "wikipedia" {
		t.Fatalf("chunked echo = %q", body)
	}
}

func TestShutdownGraceful(t *testing.T) {
	release := make(chan struct{})
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		<-release // hold the response until released
		w.Write([]byte("done"))
	})
	srv := NewServer(Options{Handler: h})
	go srv.Serve()
	defer srv.Close()
	var addr string
	deadline := time.Now().Add(5 * time.Second)
	for {
		ln, err := srv.Listen("tcp://127.0.0.1:0")
		if err == nil {
			addr = ln.Addr().String()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	// Start an in-flight request.
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	// Wait for the handler to be in flight.
	time.Sleep(50 * time.Millisecond)
	// Shutdown should wait for the in-flight request.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- srv.Shutdown(ctx) }()
	select {
	case <-shutdownDone:
		t.Fatal("Shutdown returned before the in-flight request finished")
	case <-time.After(100 * time.Millisecond):
	}
	close(release) // let the handler finish
	select {
	case err := <-shutdownDone:
		if err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Shutdown did not return after the request finished")
	}
	// The in-flight response should have been delivered.
	br := newBufio(c)
	req, _ := http.NewRequest("GET", "http://x/", nil)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		t.Fatalf("read in-flight response: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "done" {
		t.Fatalf("in-flight body = %q", body)
	}
}

// net/http handler Flush and absolute-form request URI.
func TestHTTPHandlerFlushAndAbsoluteURI(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Host", r.URL.Host)
		w.Header().Set("X-Scheme", r.URL.Scheme)
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		fmt.Fprintf(w, "path=%s", r.URL.Path)
	})
	addr := startServer(t, AdaptHandler(h), Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET http://example.com/abs HTTP/1.1\r\nHost: example.com\r\n\r\n")
	resp := readResp(t, br, "GET")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "path=/abs" || resp.Header.Get("X-Host") != "example.com" || resp.Header.Get("X-Scheme") != "http" {
		t.Fatalf("body=%q host=%q scheme=%q", body, resp.Header.Get("X-Host"), resp.Header.Get("X-Scheme"))
	}
}

// net/http handler double WriteHeader is ignored.
func TestHTTPHandlerDoubleWriteHeader(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(201)
		w.WriteHeader(500)
		w.Write([]byte("ok"))
	})
	addr := startServer(t, AdaptHandler(h), Options{})
	resp, err := http.Get("http://" + addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 201 || string(body) != "ok" {
		t.Fatalf("status=%d body=%q", resp.StatusCode, body)
	}
}

// net/http handler Flush before WriteHeader auto-sends 200.
func TestHTTPHandlerFlushFirst(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		w.Write([]byte("flushed"))
	})
	addr := startServer(t, AdaptHandler(h), Options{})
	resp, err := http.Get("http://" + addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != "flushed" {
		t.Fatalf("status=%d body=%q", resp.StatusCode, body)
	}
}

// absolute-form request without a Host header (HTTP/1.0, where Host is
// optional): URL.Host fills Request.Host.
func TestHTTPHandlerAbsoluteNoHost(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "host=%s", r.Host)
	})
	addr := startServer(t, AdaptHandler(h), Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET http://nohost.example/p HTTP/1.0\r\n\r\n")
	resp := readResp(t, br, "GET")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "host=nohost.example" {
		t.Fatalf("body = %q", body)
	}
}

// A net/http handler's interim 103 Early Hints does not poison the final 200.
func TestAdapterInterim1xx(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", "</s.css>; rel=preload")
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Del("Link")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "final")
	})
	addr := startServer(t, AdaptHandler(h), Options{})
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
	if final.Header.Get("Link") != "" {
		t.Fatalf("final response leaked the interim Link header")
	}
}

// For absolute-form, the target-URI authority wins over the Host field.
func TestAdapterAbsoluteFormHost(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Got-Host", r.Host)
		fmt.Fprint(w, "ok")
	})
	addr := startServer(t, AdaptHandler(h), Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET http://real.example/path HTTP/1.1\r\nHost: evil.example\r\n\r\n")
	resp := readResp(t, br, "GET")
	io.ReadAll(resp.Body)
	if resp.Header.Get("X-Got-Host") != "real.example" {
		t.Fatalf("Host=%q, want real.example (absolute-form authority wins)", resp.Header.Get("X-Got-Host"))
	}
}

// AdaptHandler(http.FileServer) exercises httpRWAdapter.ReadFrom ->
// responseWriter.ReadFrom -> SendFile for full files, Range 206, HEAD, empty
// files, and chunked fallback when Content-Length is unset.
func TestAdapterFileServerAndReadFrom(t *testing.T) {
	dir := t.TempDir()
	bigData := bytes.Repeat([]byte("uhttp-sendfile-readfrom-0123456789!"), 40000) // ~1.4 MiB
	bigPath := filepath.Join(dir, "big.bin")
	if err := os.WriteFile(bigPath, bigData, 0o600); err != nil {
		t.Fatal(err)
	}
	emptyPath := filepath.Join(dir, "empty.bin")
	if err := os.WriteFile(emptyPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.Handle("/files/", http.StripPrefix("/files/", http.FileServer(http.Dir(dir))))
	mux.HandleFunc("/chunked", func(w http.ResponseWriter, r *http.Request) {
		f, err := os.Open(bigPath)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		defer f.Close()
		// No Content-Length -> chunked framing; ReadFrom must fall back cleanly to Write.
		_, _ = io.CopyN(w, f, 4096)
	})
	mux.HandleFunc("/pipe", func(w http.ResponseWriter, r *http.Request) {
		pr, pw, err := os.Pipe()
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		defer pr.Close()
		go func() {
			_, _ = pw.Write([]byte("pipe-body"))
			_ = pw.Close()
		}()
		_, _ = io.Copy(w, pr)
	})

	addr := startServer(t, AdaptHandler(mux), Options{Executor: testExec})
	client := &http.Client{Timeout: 10 * time.Second}
	defer client.CloseIdleConnections()

	// 1) Full file via http.FileServer (io.CopyN -> ReadFrom -> SendFile).
	resp, err := client.Get("http://" + addr + "/files/big.bin")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != 200 || !bytes.Equal(got, bigData) {
		t.Fatalf("full file: status=%d len=%d err=%v", resp.StatusCode, len(got), err)
	}

	// 2) Range request (206 Partial Content).
	req, _ := http.NewRequest("GET", "http://"+addr+"/files/big.bin", nil)
	req.Header.Set("Range", "bytes=1000-5095")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	part, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusPartialContent || !bytes.Equal(part, bigData[1000:5096]) {
		t.Fatalf("range: status=%d len=%d err=%v", resp.StatusCode, len(part), err)
	}

	// 3) HEAD and empty file.
	resp, err = client.Head("http://" + addr + "/files/big.bin")
	if err != nil {
		t.Fatal(err)
	}
	headBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || len(headBody) != 0 || resp.ContentLength != int64(len(bigData)) {
		t.Fatalf("HEAD: status=%d cl=%d body=%d", resp.StatusCode, resp.ContentLength, len(headBody))
	}

	resp, err = client.Get("http://" + addr + "/files/empty.bin")
	if err != nil {
		t.Fatal(err)
	}
	emptyBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || len(emptyBody) != 0 {
		t.Fatalf("empty: status=%d len=%d", resp.StatusCode, len(emptyBody))
	}

	// 4) Chunked fallback & non-regular *os.File (pipe) fallback.
	resp, err = client.Get("http://" + addr + "/chunked")
	if err != nil {
		t.Fatal(err)
	}
	chBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !bytes.Equal(chBody, bigData[:4096]) {
		t.Fatalf("chunked fallback: status=%d len=%d", resp.StatusCode, len(chBody))
	}

	resp, err = client.Get("http://" + addr + "/pipe")
	if err != nil {
		t.Fatal(err)
	}
	pipeBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(pipeBody) != "pipe-body" {
		t.Fatalf("pipe fallback: status=%d body=%q", resp.StatusCode, pipeBody)
	}

	// 5) Native ResponseWriter concrete ReadFrom enforces Content-Length cap.
	clErrCh := make(chan error, 1)
	nativeAddr := startServer(t, HandlerFunc(func(w ResponseWriter, r *Request) {
		f, err := os.Open(bigPath)
		if err != nil {
			clErrCh <- err
			return
		}
		defer f.Close()
		w.Header().Set("Content-Length", strconv.Itoa(100))
		_, err = io.CopyN(w, f, 200)
		clErrCh <- err
	}), Options{})
	resp, err = client.Get("http://" + nativeAddr + "/")
	if err == nil {
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
	}
	if err := <-clErrCh; !errors.Is(err, ErrContentLength) {
		t.Fatalf("ReadFrom exceeding Content-Length = %v, want ErrContentLength", err)
	}
}

func TestAdaptHandlerPropagatesContextCancel(t *testing.T) {
	entered := make(chan struct{})
	doneErr := make(chan error, 1)
	type ctxKey struct{}
	valCh := make(chan string, 1)

	netHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if v, _ := r.Context().Value(ctxKey{}).(string); v != "" {
			valCh <- v
		}
		close(entered)
		<-r.Context().Done()
		doneErr <- r.Context().Err()
	})

	wrapped := HandlerFunc(func(w ResponseWriter, r *Request) {
		prev := r.Context()
		r.SetContext(context.WithValue(prev, ctxKey{}, "propagated"))
		defer r.SetContext(prev)
		AdaptHandler(netHandler).ServeHTTP(w, r)
	})

	srv, addr := startServerOf(t, wrapped, Options{})
	c, _ := dial(t, addr)
	_, _ = io.WriteString(c, "GET /adapt-wait HTTP/1.1\r\nHost: x\r\n\r\n")
	<-entered
	_ = c.Close()

	select {
	case err := <-doneErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("adapted ctx.Err() = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("adapted net/http.Handler did not observe disconnect cancellation")
	}
	if got := <-valCh; got != "propagated" {
		t.Fatalf("adapted ctx value = %q, want propagated", got)
	}
	waitConns(t, srv, 0)
}

func TestAdaptHandlerHeaderMutationAfterCommitDoesNotPanic(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Before", "1")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		// Post-commit Header mutation (e.g. middleware or recovery after flush)
		// must be a harmless no-op, matching net/http, never a nil-map panic.
		w.Header().Set("X-After", "ignored")
	})
	addr := startServer(t, AdaptHandler(h), Options{})
	resp, err := http.Get("http://" + addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "ok" || resp.Header.Get("X-Before") != "1" {
		t.Fatalf("status=%d body=%q X-Before=%q", resp.StatusCode, body, resp.Header.Get("X-Before"))
	}
	if got := resp.Header.Get("X-After"); got != "" {
		t.Fatalf("post-commit header leaked onto wire: X-After=%q", got)
	}
}

func TestAdaptHandlerPercentDecodesURLPath(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "path=%s|raw=%s|escaped=%s", r.URL.Path, r.URL.RawPath, r.URL.EscapedPath())
	})
	addr := startServer(t, AdaptHandler(h), Options{})
	resp, err := http.Get("http://" + addr + "/a%20b/c%2Fd")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	want := "path=/a b/c/d|raw=/a%20b/c%2Fd|escaped=/a%20b/c%2Fd"
	if string(body) != want {
		t.Fatalf("got %q, want %q", body, want)
	}
}

func TestAdaptHandlerPostCommit1xxDoesNotWipeHeaders(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Keep", "yes")
		w.WriteHeader(http.StatusOK)
		// Stray 1xx after final WriteHeader must be ignored without wiping X-Keep.
		w.WriteHeader(http.StatusEarlyHints)
		_, _ = w.Write([]byte("ok"))
	})
	addr := startServer(t, AdaptHandler(h), Options{})
	resp, err := http.Get("http://" + addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "ok" || resp.Header.Get("X-Keep") != "yes" {
		t.Fatalf("status=%d body=%q X-Keep=%q", resp.StatusCode, body, resp.Header.Get("X-Keep"))
	}
}

// AdaptHandler forwards both pre-declared Trailer updates and http.TrailerPrefix
// entries written after WriteHeader/Write, matching net/http.ResponseWriter.
func TestAdaptHandlerResponseTrailers(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Add("Trailer", "X-Digest, X-Drop")
		w.Header().Set("X-Digest", "stale")
		w.Header().Set("X-Drop", "will-be-deleted")
		w.Header().Set(http.TrailerPrefix+"X-Pre", "old")
		w.Header().Set(http.TrailerPrefix+"X-Pre-Del", "gone")
		_, _ = w.Write([]byte("payload"))
		w.Header().Set("X-Digest", "sha256-final")
		w.Header().Add("X-Digest", "sha256-alt")
		w.Header().Del("X-Drop")
		w.Header().Set(http.TrailerPrefix+"X-Pre", "updated")
		w.Header().Del(http.TrailerPrefix + "X-Pre-Del")
		w.Header().Set(http.TrailerPrefix+"X-Post", "dynamic")
	})
	addr := startServer(t, AdaptHandler(h), Options{})
	resp, err := http.Get("http://" + addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "payload" {
		t.Fatalf("body = %q, want payload", body)
	}
	if resp.Header.Get("X-Digest") != "" || resp.Header.Get("X-Drop") != "" {
		t.Fatalf("pre-declared trailers leaked into Header: %v", resp.Header)
	}
	if got := resp.Trailer.Values("X-Digest"); len(got) != 2 || got[0] != "sha256-final" || got[1] != "sha256-alt" {
		t.Fatalf("Trailer X-Digest = %v, want [sha256-final sha256-alt]", got)
	}
	if got := resp.Trailer.Get("X-Drop"); got != "" {
		t.Fatalf("deleted trailer X-Drop still present: %q", got)
	}
	if got := resp.Trailer.Get("X-Pre"); got != "updated" {
		t.Fatalf("Trailer X-Pre = %q, want updated", got)
	}
	if got := resp.Trailer.Get("X-Pre-Del"); got != "" {
		t.Fatalf("deleted prefixed trailer X-Pre-Del still present: %q", got)
	}
	if got := resp.Trailer.Get("X-Post"); got != "dynamic" {
		t.Fatalf("Trailer X-Post = %q, want dynamic", got)
	}
}

func TestAdaptHandlerStripsHostHeaderAndSupportsFullDuplex(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		if err := rc.EnableFullDuplex(); err != nil {
			t.Errorf("EnableFullDuplex() = %v, want nil", err)
		}
		fmt.Fprintf(w, "host=%s|hdrHost=%s", r.Host, r.Header.Get("Host"))
	})
	addr := startServer(t, AdaptHandler(h), Options{})
	resp, err := http.Get("http://" + addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	want := "host=" + addr + "|hdrHost="
	if string(body) != want {
		t.Fatalf("got %q, want %q", body, want)
	}

	// Unsupported when underlying ResponseWriter is absent or hijacked.
	badAdapter := &httpRWAdapter{w: nil, header: make(http.Header)}
	if err := badAdapter.EnableFullDuplex(); !errors.Is(err, http.ErrNotSupported) {
		t.Fatalf("EnableFullDuplex(nil) = %v, want http.ErrNotSupported", err)
	}
}
