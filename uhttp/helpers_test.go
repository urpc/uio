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
	"log"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urpc/uio"
)

func TestPanicIsolationDefaultExecutor(t *testing.T) {
	// Capture standard log output to verify stack trace logging vs ErrAbortHandler silence.
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	origOut := log.Writer()
	log.SetOutput(&syncWriter{mu: &logMu, w: &logBuf})
	t.Cleanup(func() { log.SetOutput(origOut) })

	hijacked := make(chan uio.Conn, 1)

	mux := NewServeMux()
	mux.HandleFunc("GET /panic", func(w ResponseWriter, r *Request) {
		panic("boom-default-executor")
	})
	mux.HandleFunc("GET /partial-panic", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("half")
		_ = w.Flush()
		panic("boom-after-flush")
	})
	mux.HandleFunc("GET /abort", func(w ResponseWriter, r *Request) {
		panic(ErrAbortHandler)
	})
	mux.HandleFunc("GET /adapt-abort", AdaptHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic(http.ErrAbortHandler)
	})).ServeHTTP)
	mux.HandleFunc("GET /hijack-panic", func(w ResponseWriter, r *Request) {
		c, err := w.Hijack()
		if err != nil {
			t.Errorf("Hijack: %v", err)
			return
		}
		_, _ = c.Write([]byte("HTTP/1.1 101 Switching Protocols\r\n\r\n"))
		hijacked <- c
		panic("boom-after-hijack")
	})
	mux.HandleFunc("GET /ok", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("healthy")
	})

	srv, addr := startServerOf(t, mux, Options{})

	// 1. Plain panic closes only that connection and logs stack trace.
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET /panic HTTP/1.1\r\nHost: x\r\n\r\n")
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := br.ReadByte(); err != io.EOF {
		t.Fatalf("after /panic: err = %v, want io.EOF", err)
	}

	// 2. Partial write + flush followed by panic interrupts the connection cleanly.
	c2, br2 := dial(t, addr)
	fmt.Fprintf(c2, "GET /partial-panic HTTP/1.1\r\nHost: x\r\n\r\n")
	resp2 := readResp(t, br2, "GET")
	if _, err := io.ReadAll(resp2.Body); err == nil {
		t.Fatal("after /partial-panic: expected truncated body error, got nil")
	}

	// 3. Normal requests on the same server remain completely unaffected.
	respOK, err := http.Get("http://" + addr + "/ok")
	if err != nil {
		t.Fatalf("/ok after panics failed: %v", err)
	}
	bodyOK, _ := io.ReadAll(respOK.Body)
	_ = respOK.Body.Close()
	if respOK.StatusCode != 200 || string(bodyOK) != "healthy" {
		t.Fatalf("/ok = %d %q", respOK.StatusCode, bodyOK)
	}

	// Verify panic stack was logged.
	logMu.Lock()
	logged := logBuf.String()
	logBuf.Reset()
	logMu.Unlock()
	if !strings.Contains(logged, "uhttp: panic serving") || !strings.Contains(logged, "boom-default-executor") {
		t.Fatalf("missing panic log: %q", logged)
	}

	// 4. ErrAbortHandler (native and AdaptHandler) closes silently with zero log output.
	for _, p := range []string{"/abort", "/adapt-abort"} {
		ca, bra := dial(t, addr)
		fmt.Fprintf(ca, "GET %s HTTP/1.1\r\nHost: x\r\n\r\n", p)
		_ = ca.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, err := bra.ReadByte(); err != io.EOF {
			t.Fatalf("after %s: err = %v, want io.EOF", p, err)
		}
	}
	logMu.Lock()
	abortLogged := logBuf.String()
	logMu.Unlock()
	if abortLogged != "" {
		t.Fatalf("ErrAbortHandler logged unexpectedly: %q", abortLogged)
	}

	// 5. Panic after Hijack must NOT close the handed-off connection.
	ch, brh := dial(t, addr)
	fmt.Fprintf(ch, "GET /hijack-panic HTTP/1.1\r\nHost: x\r\n\r\n")
	raw := <-hijacked
	time.Sleep(30 * time.Millisecond)
	if _, err := raw.Write([]byte("still-open")); err != nil {
		t.Fatalf("hijacked conn closed after handler panic: %v", err)
	}
	buf := make([]byte, 36+len("still-open"))
	if _, err := io.ReadFull(brh, buf); err != nil || !strings.HasSuffix(string(buf), "still-open") {
		t.Fatalf("hijacked read = %q, %v", buf, err)
	}
	_ = raw.Close()

	// 6. Shutdown completes promptly with no leaked workerActive.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown after panics failed: %v", err)
	}
}

type syncWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func TestBaseContextPropagationAndCancellation(t *testing.T) {
	type ctxKey struct{}
	baseCtx, cancelBase := context.WithCancel(context.WithValue(context.Background(), ctxKey{}, "app-v1"))
	defer cancelBase()

	entered := make(chan struct{})
	doneCh := make(chan error, 1)
	valCh := make(chan string, 1)

	mux := NewServeMux()
	mux.HandleFunc("GET /val", func(w ResponseWriter, r *Request) {
		v, _ := r.Context().Value(ctxKey{}).(string)
		_, _ = w.WriteString(v)
	})
	mux.HandleFunc("GET /wait", func(w ResponseWriter, r *Request) {
		v, _ := r.Context().Value(ctxKey{}).(string)
		valCh <- v
		close(entered)
		<-r.Context().Done()
		doneCh <- r.Context().Err()
	})
	mux.HandleFunc("GET /disconnect", func(w ResponseWriter, r *Request) {
		close(entered)
		<-r.Context().Done()
		doneCh <- r.Context().Err()
	})

	addr := startServer(t, mux, Options{
		BaseContext: func() context.Context { return baseCtx },
	})

	// 1. Value inherited from BaseContext.
	resp, err := http.Get("http://" + addr + "/val")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "app-v1" {
		t.Fatalf("value = %q, want app-v1", body)
	}

	// 2. Client disconnect still cancels Request.Context while BaseContext is alive.
	c, _ := dial(t, addr)
	fmt.Fprintf(c, "GET /disconnect HTTP/1.1\r\nHost: x\r\n\r\n")
	<-entered
	_ = c.Close()
	select {
	case err := <-doneCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("disconnect ctx err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("client disconnect did not cancel Request.Context under BaseContext")
	}

	// 3. Canceling BaseContext immediately cancels in-flight handlers (e.g. SSE).
	entered = make(chan struct{})
	c2, _ := dial(t, addr)
	fmt.Fprintf(c2, "GET /wait HTTP/1.1\r\nHost: x\r\n\r\n")
	<-entered
	if got := <-valCh; got != "app-v1" {
		t.Fatalf("wait ctx value = %q, want app-v1", got)
	}
	cancelBase()
	select {
	case err := <-doneCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("BaseContext cancel err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("BaseContext cancellation did not cancel Request.Context")
	}
}

func TestStripPrefixErrorAndRedirect(t *testing.T) {
	mux := NewServeMux()
	mux.Handle("/api/v1/", StripPrefix("/api/v1/", HandlerFunc(func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("stripped:" + string(r.URI.Path))
	})))
	mux.HandleFunc("GET /err", func(w ResponseWriter, r *Request) {
		w.Header().Set("Content-Length", "999") // must be cleared by Error
		Error(w, "bad input", StatusBadRequest)
	})
	mux.HandleFunc("GET /old/page", func(w ResponseWriter, r *Request) {
		Redirect(w, r, "new?a=1", StatusFound)
	})
	mux.HandleFunc("GET /old/query/", func(w ResponseWriter, r *Request) {
		Redirect(w, r, "?k=v", StatusTemporaryRedirect)
	})
	mux.HandleFunc("POST /submit", func(w ResponseWriter, r *Request) {
		Redirect(w, r, "/done", StatusSeeOther)
	})
	mux.HandleFunc("GET /unicode", func(w ResponseWriter, r *Request) {
		Redirect(w, r, "/文件/<tag>", StatusMovedPermanently)
	})
	mux.HandleFunc("GET /clean-abs", func(w ResponseWriter, r *Request) {
		Redirect(w, r, "/a/b%2Fc/../d/?q=1", StatusFound)
	})

	addr := startServer(t, mux, Options{})
	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// 1. StripPrefix strips path and restores it on return.
	resp, err := client.Get("http://" + addr + "/api/v1/users/42")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "stripped:users/42" {
		t.Fatalf("StripPrefix = %d %q", resp.StatusCode, body)
	}

	// StripPrefix mismatch answers 404.
	mismatchSrv := startServer(t, StripPrefix("/only/", HandlerFunc(func(w ResponseWriter, _ *Request) {
		_, _ = w.WriteString("hit")
	})), Options{})
	resp, err = client.Get("http://" + mismatchSrv + "/other")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("StripPrefix mismatch status = %d, want 404", resp.StatusCode)
	}

	// 2. Error sets plain text, nosniff, clears stale Content-Length.
	resp, err = client.Get("http://" + addr + "/err")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 400 || string(body) != "bad input\n" ||
		resp.Header.Get("Content-Type") != "text/plain; charset=utf-8" ||
		resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("Error = %d %q ct=%q nosniff=%q", resp.StatusCode, body, resp.Header.Get("Content-Type"), resp.Header.Get("X-Content-Type-Options"))
	}

	// 3. Relative GET redirect resolves against request dir and emits HTML body.
	resp, err = client.Get("http://" + addr + "/old/page")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 302 || resp.Header.Get("Location") != "/old/new?a=1" ||
		!strings.Contains(string(body), `<a href="/old/new?a=1">Found</a>`) {
		t.Fatalf("GET redirect = %d loc=%q body=%q", resp.StatusCode, resp.Header.Get("Location"), body)
	}

	// 4. Query-only relative redirect preserves trailing slash on path.
	resp, err = client.Get("http://" + addr + "/old/query/")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 307 || resp.Header.Get("Location") != "/old/query/?k=v" {
		t.Fatalf("query redirect = %d loc=%q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// 5. POST redirect writes no HTML body.
	resp, err = client.Post("http://"+addr+"/submit", "text/plain", strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 303 || resp.Header.Get("Location") != "/done" || len(body) != 0 {
		t.Fatalf("POST redirect = %d loc=%q body=%q", resp.StatusCode, resp.Header.Get("Location"), body)
	}

	// 6. Non-ASCII Location is percent-escaped and HTML body escapes '<' '>'.
	resp, err = client.Get("http://" + addr + "/unicode")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 301 || !strings.HasPrefix(resp.Header.Get("Location"), "/%E6%96%87%E4%BB%B6/") ||
		strings.Contains(string(body), "<tag>") {
		t.Fatalf("unicode redirect = %d loc=%q body=%q", resp.StatusCode, resp.Header.Get("Location"), body)
	}

	// 7. Leading-slash Redirect cleans dot-segments while preserving %2F and trailing slash.
	resp, err = client.Get("http://" + addr + "/clean-abs")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 302 || resp.Header.Get("Location") != "/a/d/?q=1" {
		t.Fatalf("clean-abs redirect = %d loc=%q, want 302 /a/d/?q=1", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func TestHelperMuxAndAdapterEdges(t *testing.T) {
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("StripPrefix with nil handler did not panic")
			}
		}()
		StripPrefix("/p", nil)
	}()
	baseH := HandlerFunc(func(w ResponseWriter, r *Request) {})
	if StripPrefix("", baseH) == nil {
		t.Fatal("StripPrefix with empty prefix returned nil")
	}
	if AdaptHandler(nil) != nil {
		t.Fatal("AdaptHandler(nil) != nil")
	}

	mux := NewServeMux()
	mux.HandleFunc("GET /dir/sub", func(w ResponseWriter, r *Request) {
		w.Header().Set("X-Keep", "yes")
		w.Header().Set("X-Drop", "no")
		w.Header().Del("X-Drop")
		Redirect(w, r, "child/", 399)
	})
	mux.HandleFunc("POST /items/{id}/{$}", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString(r.PathValue("id"))
	})
	mux.Handle("/abs", AdaptHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(w, strings.NewReader(r.Host+"|"+r.URL.RawQuery))
	})))

	addr := startServer(t, mux, Options{})
	cli := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       5 * time.Second,
	}

	resp, err := cli.Get("http://" + addr + "/dir/sub")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 399 || resp.Header.Get("Location") != "/dir/child/" || resp.Header.Get("X-Keep") != "yes" || !strings.Contains(string(body), "Redirect") {
		t.Fatalf("trailing/399 redirect = (%d, loc=%q, keep=%q, body=%q)", resp.StatusCode, resp.Header.Get("Location"), resp.Header.Get("X-Keep"), body)
	}

	resp, err = cli.Get("http://" + addr + "/items/42/")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != StatusMethodNotAllowed {
		t.Fatalf("GET /items/42/ status = %d, want 405", resp.StatusCode)
	}

	resp, err = cli.Post("http://"+addr+"/items/42/", "text/plain", nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "42" {
		t.Fatalf("POST /items/42/ = (%d, %q), want (200, 42)", resp.StatusCode, body)
	}

	cAbs, brAbs := dial(t, addr)
	_, _ = io.WriteString(cAbs, "GET http://example.org/abs?k=v HTTP/1.1\r\nHost: example.org\r\nConnection: close\r\n\r\n")
	absResp, err := http.ReadResponse(bufio.NewReader(brAbs), &http.Request{Method: "GET"})
	if err != nil {
		t.Fatal(err)
	}
	absBody, _ := io.ReadAll(absResp.Body)
	absResp.Body.Close()
	if absResp.StatusCode != 200 || string(absBody) != "example.org|k=v" {
		t.Fatalf("absolute-form adapt = (%d, %q), want (200, example.org|k=v)", absResp.StatusCode, absBody)
	}

	// Absolute-form URI with no path has empty URI.Path, exercising Redirect's oldPath="/" fallback.
	optSrvAddr := startServer(t, HandlerFunc(func(w ResponseWriter, r *Request) {
		Redirect(w, r, "next", StatusFound)
	}), Options{})
	cOpt, brOpt := dial(t, optSrvAddr)
	_, _ = io.WriteString(cOpt, "GET http://example.org HTTP/1.1\r\nHost: example.org\r\nConnection: close\r\n\r\n")
	optResp, err := http.ReadResponse(bufio.NewReader(brOpt), &http.Request{Method: "GET"})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(optResp.Body)
	optResp.Body.Close()
	if optResp.StatusCode != StatusFound || optResp.Header.Get("Location") != "/next" {
		t.Fatalf("empty-path redirect = (%d, %q), want (302, /next)", optResp.StatusCode, optResp.Header.Get("Location"))
	}

	// StatusPermanentRedirect (308) exercises StatusText(308) == "Permanent Redirect".
	if got := statusText(StatusPermanentRedirect); got != "Permanent Redirect" {
		t.Fatalf("statusText(308) = %q, want Permanent Redirect", got)
	}
}
