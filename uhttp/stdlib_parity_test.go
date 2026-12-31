package uhttp

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urpc/uio"
)

func TestAutoContentLengthSmallEmptyOverflowAndHTTP10KeepAlive(t *testing.T) {
	mux := NewServeMux()
	mux.HandleFunc("GET /small", func(w ResponseWriter, _ *Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.WriteString("part1")
		// Post-Write non-trailer header mutation must be ignored.
		w.Header().Set("X-After-Write", "ignored")
		_, _ = w.WriteString("-part2")
	})
	mux.HandleFunc("GET /empty", func(w ResponseWriter, _ *Request) {
		w.WriteHeader(202)
	})
	mux.HandleFunc("GET /overflow", func(w ResponseWriter, _ *Request) {
		// First write stays within autoCLMax, second overflows to chunked.
		_, _ = w.Write(bytes.Repeat([]byte("a"), 2048))
		_, _ = w.Write(bytes.Repeat([]byte("b"), 3072))
	})
	mux.HandleFunc("GET /http10-overflow", func(w ResponseWriter, _ *Request) {
		_, _ = w.Write(bytes.Repeat([]byte("c"), 2048))
		// Post-Write mutations must NOT leak when HTTP/1.0 overflows autoCL.
		w.Header().Set("X-After-Write", "leaked")
		w.Header().Set("Transfer-Encoding", "chunked")
		_, _ = w.Write(bytes.Repeat([]byte("d"), 3072))
	})
	mux.HandleFunc("GET /http10-trailerprefix", func(w ResponseWriter, _ *Request) {
		_, _ = w.WriteString("keep10")
		w.Header().Set(TrailerPrefix+"X-Ignored", "1")
	})

	addr := startServer(t, mux, Options{})

	// 1. Small multi-write response gets automatic Content-Length, not chunked.
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET /small HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	body, _ := io.ReadAll(resp.Body)
	if resp.ContentLength != 11 || len(resp.TransferEncoding) != 0 || string(body) != "part1-part2" {
		t.Fatalf("small: cl=%d te=%v body=%q", resp.ContentLength, resp.TransferEncoding, body)
	}
	if resp.Header.Get("X-After-Write") != "" {
		t.Fatalf("post-Write header leaked: %q", resp.Header.Get("X-After-Write"))
	}

	// 2. Empty response (WriteHeader only) gets Content-Length: 0.
	fmt.Fprintf(c, "GET /empty HTTP/1.1\r\nHost: x\r\n\r\n")
	resp = readResp(t, br, "GET")
	body, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != 202 || resp.ContentLength != 0 || len(resp.TransferEncoding) != 0 || len(body) != 0 {
		t.Fatalf("empty: status=%d cl=%d te=%v body=%q", resp.StatusCode, resp.ContentLength, resp.TransferEncoding, body)
	}

	// 3. Overflowing autoCLMax transitions cleanly to chunked.
	fmt.Fprintf(c, "GET /overflow HTTP/1.1\r\nHost: x\r\n\r\n")
	resp = readResp(t, br, "GET")
	body, _ = io.ReadAll(resp.Body)
	if len(resp.TransferEncoding) == 0 || resp.TransferEncoding[0] != "chunked" || len(body) != 5120 {
		t.Fatalf("overflow: te=%v len=%d", resp.TransferEncoding, len(body))
	}
	if !bytes.Equal(body[:2048], bytes.Repeat([]byte("a"), 2048)) || !bytes.Equal(body[2048:], bytes.Repeat([]byte("b"), 3072)) {
		t.Fatal("overflow body corrupted")
	}

	// 4. HTTP/1.0 with Connection: keep-alive reuses connection thanks to auto Content-Length.
	c10, br10 := dial(t, addr)
	fmt.Fprintf(c10, "GET /small HTTP/1.0\r\nConnection: keep-alive\r\n\r\n")
	resp = readResp(t, br10, "GET")
	body, _ = io.ReadAll(resp.Body)
	if resp.ContentLength != 11 || resp.Close || string(body) != "part1-part2" {
		t.Fatalf("http1.0 small: cl=%d close=%v body=%q", resp.ContentLength, resp.Close, body)
	}
	// Second request on HTTP/1.0 with post-Write TrailerPrefix must stay keep-alive.
	fmt.Fprintf(c10, "GET /http10-trailerprefix HTTP/1.0\r\nConnection: keep-alive\r\n\r\n")
	resp = readResp(t, br10, "GET")
	body, _ = io.ReadAll(resp.Body)
	if resp.ContentLength != 6 || resp.Close || string(body) != "keep10" {
		t.Fatalf("http1.0 trailerprefix: cl=%d close=%v body=%q", resp.ContentLength, resp.Close, body)
	}
	// Third request overflows HTTP/1.0 -> close-delimited, no leaked post-Write headers, no chunked.
	fmt.Fprintf(c10, "GET /http10-overflow HTTP/1.0\r\nConnection: keep-alive\r\n\r\n")
	resp = readResp(t, br10, "GET")
	body, _ = io.ReadAll(resp.Body)
	if !resp.Close || len(resp.TransferEncoding) != 0 || resp.Header.Get("X-After-Write") != "" || len(body) != 5120 {
		t.Fatalf("http1.0 overflow: close=%v te=%v after=%q len=%d", resp.Close, resp.TransferEncoding, resp.Header.Get("X-After-Write"), len(body))
	}
}

func TestRequestCookiesQueryBasicAuthAndSetCookie(t *testing.T) {
	mux := NewServeMux()
	mux.HandleFunc("GET /inspect", func(w ResponseWriter, r *Request) {
		SetCookie(w, &http.Cookie{Name: "sid", Value: "xyz", Path: "/", HttpOnly: true})
		SetCookie(w, nil) // nil cookie is a no-op

		if r.TLS() != nil {
			t.Errorf("plain TCP r.TLS() = %v, want nil", r.TLS())
		}
		all := r.Cookies()
		c1, err1 := r.Cookie("a")
		_, errMissing := r.Cookie("missing")
		_, errEmpty := r.Cookie("")
		if err1 != nil || c1.Value != "1" {
			t.Errorf("Cookie(a) = (%v, %v)", c1, err1)
		}
		if !errors.Is(errMissing, http.ErrNoCookie) || !errors.Is(errEmpty, http.ErrNoCookie) {
			t.Errorf("missing/empty cookie errs = (%v, %v)", errMissing, errEmpty)
		}

		q := r.Query()
		qvName := r.QueryValue("name")
		qvSpace := r.QueryValue("msg")
		qvEscKey := r.QueryValue("k=1")
		qvMissing := r.QueryValue("absent")

		user, pass, ok := r.BasicAuth()
		fmt.Fprintf(w, "cookies=%d|q=%s|name=%s|msg=%s|k1=%s|abs=%q|auth=%v:%s:%s",
			len(all), q.Get("name"), qvName, qvSpace, qvEscKey, qvMissing, ok, user, pass)
	})

	addr := startServer(t, mux, Options{})
	req, err := http.NewRequest("GET", "http://"+addr+"/inspect?name=alice&msg=hello+world%21&k%3D1=v1&empty=", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Add("Cookie", "a=1; b=2")
	req.Header.Add("Cookie", "c=3")
	req.Header.Set("Authorization", "basic "+base64.StdEncoding.EncodeToString([]byte("admin:p:ass")))

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	want := `cookies=3|q=alice|name=alice|msg=hello world!|k1=v1|abs=""|auth=true:admin:p:ass`
	if string(body) != want {
		t.Fatalf("got %q, want %q", body, want)
	}
	cookies := resp.Cookies()
	if len(cookies) != 1 || cookies[0].Name != "sid" || cookies[0].Value != "xyz" || !cookies[0].HttpOnly {
		t.Fatalf("Set-Cookie parsed = %+v", cookies)
	}

	// Negative BasicAuth cases directly on synthetic Request.
	for _, hdr := range []string{"", "Bearer tok", "Basic !!!", "Basic " + base64.StdEncoding.EncodeToString([]byte("nocolon"))} {
		var sr Request
		if hdr != "" {
			sr.Header.Set("Authorization", hdr)
		}
		if u, p, ok := sr.BasicAuth(); ok || u != "" || p != "" {
			t.Fatalf("BasicAuth(%q) = (%q, %q, %v), want false", hdr, u, p, ok)
		}
	}

	// Edge cases on synthetic Request: TLS nil, empty/malformed query & cookies.
	var sr Request
	if sr.TLS() != nil {
		t.Fatal("zero Request TLS must be nil")
	}
	if q := sr.Query(); len(q) != 0 {
		t.Fatalf("empty Query() = %v", q)
	}
	sr.URI.RawQuery = []byte("&&flag&%ZZ=bad&badval=%ZZ&badval=good&semi=1;2&semi=real&empty=&ok=1")
	if sr.QueryValue("flag") != "" || sr.QueryValue("badval") != "good" || sr.QueryValue("semi") != "real" || sr.QueryValue("empty") != "" || sr.QueryValue("ok") != "1" {
		t.Fatalf("QueryValue edge mismatch: badval=%q semi=%q ok=%q", sr.QueryValue("badval"), sr.QueryValue("semi"), sr.QueryValue("ok"))
	}
	sr.URI.RawQuery = []byte("%ZZ")
	_ = sr.Query()
	sr.Header.Add("Cookie", "bad\x00cookie; flag; a=1;; b=2;")
	sr.Header.Add("Cookie", "good=yes")
	if cs := sr.Cookies(); len(cs) != 4 || cs[0].Name != "flag" || cs[1].Name != "a" || cs[2].Name != "b" || cs[3].Name != "good" {
		t.Fatalf("Cookies with noisy segments = %+v", cs)
	}
	if c, err := sr.Cookie("b"); err != nil || c.Value != "2" {
		t.Fatalf("Cookie(b) after noisy segments = (%v, %v)", c, err)
	}
}

// mockTLSStateLayer is a minimal passthrough layer exposing State() tls.ConnectionState
// to verify Request.TLS() and AdaptHandler hr.TLS without importing utls.
type mockTLSStateLayer struct {
	state tls.ConnectionState
}

func (m mockTLSStateLayer) Attach(ctx uio.LayerContext) uio.LayerHandler {
	return &mockTLSHandler{
		LayerHandler: uio.PassThroughLayer.Attach(ctx),
		state:        m.state,
	}
}

type mockTLSHandler struct {
	uio.LayerHandler
	state tls.ConnectionState
}

func (h *mockTLSHandler) State() tls.ConnectionState { return h.state }

func TestRequestTLSAndAdaptHandlerTrailersTLSResponseController(t *testing.T) {
	wantTLS := tls.ConnectionState{
		Version:            tls.VersionTLS13,
		HandshakeComplete:  true,
		ServerName:         "api.example.com",
		NegotiatedProtocol: "http/1.1",
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/echo-trailer", func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || r.TLS.ServerName != wantTLS.ServerName || r.TLS.Version != tls.VersionTLS13 {
			t.Errorf("adapted r.TLS = %+v, want ServerName=%q", r.TLS, wantTLS.ServerName)
		}
		// Pre-declared Trailer key should be visible before reading Body, Trailer
		// header removed from r.Header, and forbidden trailer keys omitted.
		if _, declared := r.Trailer["X-Req-Sum"]; !declared {
			t.Errorf("expected X-Req-Sum pre-declared in r.Trailer, got %v", r.Trailer)
		}
		if _, bad := r.Trailer["Content-Length"]; bad {
			t.Errorf("forbidden Content-Length leaked into r.Trailer: %v", r.Trailer)
		}
		if r.Header.Get("Trailer") != "" {
			t.Errorf("Trailer header should be removed from adapted r.Header: %q", r.Header.Get("Trailer"))
		}
		body, err := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		rc := http.NewResponseController(w)
		if err := rc.Flush(); err != nil {
			t.Errorf("ResponseController.Flush before write = %v", err)
		}
		if err := rc.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Errorf("ResponseController.SetWriteDeadline = %v", err)
		}
		if err := rc.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Errorf("ResponseController.SetReadDeadline = %v", err)
		}
		_, _ = w.Write([]byte(fmt.Sprintf("%s|%s|%s", body, r.Trailer.Get("X-Req-Sum"), r.TLS.ServerName)))
		if err := rc.Flush(); err != nil {
			t.Errorf("ResponseController.Flush = %v", err)
		}
	})

	srv := NewServer(Options{Handler: AdaptHandler(mux)})
	started := make(chan struct{})
	prev := srv.Events().Hooks
	srv.Events().Hooks = uio.FuncHandler{
		Start: func(ev *uio.Events) {
			if prev != nil {
				prev.OnStart(ev)
			}
			close(started)
		},
		Stop: func(ev *uio.Events) {
			if prev != nil {
				prev.OnStop(ev)
			}
		},
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve() }()
	<-started
	t.Cleanup(func() {
		_ = srv.Close()
		<-serveDone
	})

	ln, err := srv.Listen("tcp4://127.0.0.1:0", uio.WithLayers(mockTLSStateLayer{state: wantTLS}))
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()

	c, br := dial(t, addr)
	fmt.Fprintf(c, "POST /echo-trailer HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\nTrailer: X-Req-Sum, Content-Length\r\n\r\n5\r\nhello\r\n0\r\nX-Req-Sum: deadbeef\r\n\r\n")
	resp := readResp(t, br, "POST")
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if want := "hello|deadbeef|api.example.com"; string(body) != want {
		t.Fatalf("got %q, want %q", body, want)
	}
}

func TestConnContextAndRegisterOnShutdown(t *testing.T) {
	type ctxKey string
	const (
		baseKey ctxKey = "base"
		connKey ctxKey = "conn"
	)

	var connCalls atomic.Int32
	srv := NewServer(Options{
		BaseContext: func() context.Context {
			return context.WithValue(context.Background(), baseKey, "bval")
		},
		ConnContext: func(ctx context.Context, c uio.Conn) context.Context {
			id := connCalls.Add(1)
			return context.WithValue(ctx, connKey, fmt.Sprintf("c%d:%s", id, c.RemoteAddr().Network()))
		},
		Handler: HandlerFunc(func(w ResponseWriter, r *Request) {
			ctx := r.Context()
			fmt.Fprintf(w, "%v|%v", ctx.Value(baseKey), ctx.Value(connKey))
		}),
	})

	var shutdownFired atomic.Int32
	hookDone := make(chan struct{}, 2)
	srv.RegisterOnShutdown(nil) // ignored
	srv.RegisterOnShutdown(func() {
		shutdownFired.Add(1)
		hookDone <- struct{}{}
	})
	srv.RegisterOnShutdown(func() {
		shutdownFired.Add(1)
		hookDone <- struct{}{}
	})

	started := make(chan struct{})
	prev := srv.Events().Hooks
	srv.Events().Hooks = uio.FuncHandler{
		Start: func(ev *uio.Events) {
			if prev != nil {
				prev.OnStart(ev)
			}
			close(started)
		},
		Stop: func(ev *uio.Events) {
			if prev != nil {
				prev.OnStop(ev)
			}
		},
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve() }()
	<-started

	ln, err := srv.Listen("tcp4://127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()

	// Two keep-alive requests on one connection share the same ConnContext.
	c, br := dial(t, addr)
	for i := 0; i < 2; i++ {
		fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		resp := readResp(t, br, "GET")
		body, _ := io.ReadAll(resp.Body)
		if string(body) != "bval|c1:tcp" {
			t.Fatalf("req %d: got %q, want bval|c1:tcp", i, body)
		}
	}
	_ = c.Close()

	// Shutdown runs both registered hooks once; a second Shutdown does not re-fire them.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	for i := 0; i < 2; i++ {
		select {
		case <-hookDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for RegisterOnShutdown hook")
		}
	}
	_ = srv.Shutdown(ctx)
	<-serveDone
	if got := shutdownFired.Load(); got != 2 {
		t.Fatalf("shutdownFired = %d, want 2", got)
	}
}

func TestAutoCLTransitionsAndConnContextNilFallback(t *testing.T) {
	shared := uio.NewSharedBuffer([]byte("shared"))
	mux := NewServeMux()
	mux.HandleFunc("GET /after-write-shared", func(w ResponseWriter, _ *Request) {
		_, _ = w.WriteString("prefix")
		if _, err := w.WriteShared(shared); !errors.Is(err, ErrUnsupported) {
			t.Errorf("WriteShared after autoCL write = %v, want ErrUnsupported", err)
		}
		if _, err := w.SendFile(nil, 0, 0); !errors.Is(err, ErrUnsupported) {
			t.Errorf("SendFile after autoCL write = %v, want ErrUnsupported", err)
		}
	})
	mux.HandleFunc("GET /empty-trailer", func(w ResponseWriter, _ *Request) {
		w.Header().Set("Trailer", "X-Empty")
		w.Header().Add("Trailer", "Content-Length") // forbidden only -> stripped completely
		w.Header().Set("X-Empty", "val")
	})
	mux.HandleFunc("GET /empty-prefix-trailer", func(w ResponseWriter, _ *Request) {
		w.Header().Set(TrailerPrefix+"X-Dyn", "v")
	})
	mux.HandleFunc("GET /ctx-nil", func(w ResponseWriter, r *Request) {
		fmt.Fprintf(w, "%v", r.Context().Value("base"))
	})

	addr := startServer(t, mux, Options{
		BaseContext: func() context.Context {
			return context.WithValue(context.Background(), "base", "ok")
		},
		ConnContext: func(context.Context, uio.Conn) context.Context {
			return nil // must fall back to base context
		},
	})

	resp, err := http.Get("http://" + addr + "/after-write-shared")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "prefix" {
		t.Fatalf("after-write-shared body = %q", body)
	}

	resp, err = http.Get("http://" + addr + "/empty-trailer")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.Trailer.Get("X-Empty") != "val" {
		t.Fatalf("empty-trailer X-Empty = %q", resp.Trailer.Get("X-Empty"))
	}

	resp, err = http.Get("http://" + addr + "/empty-prefix-trailer")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.Trailer.Get("X-Dyn") != "v" {
		t.Fatalf("empty-prefix-trailer X-Dyn = %q", resp.Trailer.Get("X-Dyn"))
	}

	resp, err = http.Get("http://" + addr + "/ctx-nil")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "ok" {
		t.Fatalf("ctx-nil body = %q, want ok", body)
	}

	// httpRWAdapter deadlines on a non-*responseWriter return http.ErrNotSupported.
	adapter := &httpRWAdapter{w: nil, header: make(http.Header)}
	if err := adapter.SetWriteDeadline(time.Now()); !errors.Is(err, http.ErrNotSupported) {
		t.Fatalf("SetWriteDeadline(nil) = %v, want http.ErrNotSupported", err)
	}
	if err := adapter.SetReadDeadline(time.Now()); !errors.Is(err, http.ErrNotSupported) {
		t.Fatalf("SetReadDeadline(nil) = %v, want http.ErrNotSupported", err)
	}
}

func TestResponseControllerDeadlinesClearedOnKeepAliveAndSmallFileAutoCL(t *testing.T) {
	dir := t.TempDir()
	smallFile := filepath.Join(dir, "small.txt")
	if err := os.WriteFile(smallFile, []byte("small-file"), 0o600); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/short-dl", func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		if err := rc.SetReadDeadline(time.Now().Add(40 * time.Millisecond)); err != nil {
			t.Errorf("SetReadDeadline: %v", err)
		}
		if err := rc.SetWriteDeadline(time.Now().Add(40 * time.Millisecond)); err != nil {
			t.Errorf("SetWriteDeadline: %v", err)
		}
		// Reading a streamed/chunked body AFTER SetWriteDeadline must still make
		// progress (customWD must not block hc.onRead).
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		_, _ = w.Write(append([]byte("first:"), body...))
	})
	mux.HandleFunc("/small-file", func(w http.ResponseWriter, _ *http.Request) {
		f, err := os.Open(smallFile)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		defer f.Close()
		_, _ = io.Copy(w, f)
	})

	addr := startServer(t, AdaptHandler(mux), Options{})
	c, br := dial(t, addr)

	// Request 1 sets 40ms read & write deadlines BEFORE reading a streamed chunked body.
	fmt.Fprintf(c, "POST /short-dl HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
	time.Sleep(5 * time.Millisecond)
	fmt.Fprintf(c, "3\r\nabc\r\n0\r\n\r\n")
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "first:abc" {
		t.Fatalf("req 1 body = %q, want first:abc", body)
	}

	// Wait past the 40ms deadline; keep-alive connection must NOT have been poisoned.
	time.Sleep(80 * time.Millisecond)

	// Request 2 copies a small *os.File without explicit Content-Length -> autoCL.
	fmt.Fprintf(c, "GET /small-file HTTP/1.1\r\nHost: x\r\n\r\n")
	resp = readResp(t, br, "GET")
	body, _ = io.ReadAll(resp.Body)
	if resp.ContentLength != 10 || len(resp.TransferEncoding) != 0 || string(body) != "small-file" {
		t.Fatalf("req 2 small-file: cl=%d te=%v body=%q", resp.ContentLength, resp.TransferEncoding, body)
	}

	// Hijacked responseWriter must refuse ResponseController deadline setters.
	rw := &responseWriter{hijacked: true}
	rwAdapter := &httpRWAdapter{w: rw, header: make(http.Header)}
	if err := rwAdapter.SetWriteDeadline(time.Now()); !errors.Is(err, http.ErrNotSupported) {
		t.Fatalf("hijacked SetWriteDeadline = %v, want http.ErrNotSupported", err)
	}
	if err := rwAdapter.SetReadDeadline(time.Now()); !errors.Is(err, http.ErrNotSupported) {
		t.Fatalf("hijacked SetReadDeadline = %v, want http.ErrNotSupported", err)
	}
	rw.clearCustomDeadlines()
}

func TestQueryValueZeroAllocAndInlineBodyCoalesced(t *testing.T) {
	// 1. QueryValue zero-allocation check for multi-byte unescaped values.
	var sr Request
	sr.URI.RawQuery = []byte("a=1345&b=4299&empty=&c=hello_world")
	var sink string
	allocs := testing.AllocsPerRun(1000, func() {
		sink = sr.QueryValue("a")
		sink = sr.QueryValue("b")
		sink = sr.QueryValue("c")
	})
	if allocs != 0 {
		t.Fatalf("QueryValue unescaped allocs = %.2f, want 0 (sink=%q)", allocs, sink)
	}
	if sr.QueryValue("a") != "1345" || sr.QueryValue("b") != "4299" || sr.QueryValue("empty") != "" || sr.QueryValue("c") != "hello_world" {
		t.Fatalf("QueryValue unexpected result")
	}

	// 2. Single-chunk inline fixed-length & chunked POST bodies coexisting with:
	//    - %-escaped wildcard PathValue (unescapeToScratch in a.head tail must not clobber smallReader),
	//    - r.RawHead() exact header boundary (excluding body bytes),
	//    - pipelined GET / POST-CL / POST-chunked in one TCP write,
	//    - autoCL fast-OK responses across 1-digit, 2-digit, and 3-digit body lengths.
	mux := NewServeMux()
	mux.HandleFunc("POST /items/{name}", func(w ResponseWriter, r *Request) {
		name := r.PathValue("name")
		q := r.QueryValue("tag")
		body, err := io.ReadAll(r.Body)
		if err != nil {
			Error(w, err.Error(), StatusBadRequest)
			return
		}
		if !bytes.HasSuffix(r.RawHead(), []byte("\r\n\r\n")) || bytes.Count(r.RawHead(), []byte("\r\n\r\n")) != 1 {
			t.Errorf("RawHead did not stop at exact header CRLFCRLF: %q", r.RawHead())
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.WriteString(name + "|" + q + "|" + string(body))
	})
	mux.HandleFunc("GET /sized/{n}", func(w ResponseWriter, r *Request) {
		n := 0
		fmt.Sscanf(r.PathValue("n"), "%d", &n)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.QueryValue("customDate") == "1" {
			w.Header().Set("date", "Wed, 30 Dec 2026 00:00:00 GMT")
		}
		_, _ = w.Write(bytes.Repeat([]byte("x"), n))
	})

	addr := startServer(t, mux, Options{})
	c, br := dial(t, addr)
	defer c.Close()

	// Send 5 pipelined requests (POST-CL + POST-chunked + 1-digit/2-digit/3-digit GET autoCL) in one write.
	wire := strings.Join([]string{
		"POST /items/foo%20bar?tag=alpha1 HTTP/1.1\r\nHost: x\r\nContent-Length: 7\r\n\r\npayload",
		"POST /items/baz%2Fqux?tag=beta22 HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nchunk\r\n4\r\n-end\r\n0\r\n\r\n",
		"GET /sized/5 HTTP/1.1\r\nHost: x\r\n\r\n",
		"GET /sized/42 HTTP/1.1\r\nHost: x\r\n\r\n",
		"GET /sized/300?customDate=1 HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n",
	}, "")
	if _, err := io.WriteString(c, wire); err != nil {
		t.Fatal(err)
	}

	wants := []struct {
		method string
		body   string
		cl     int64
	}{
		{"POST", "foo bar|alpha1|payload", 22},
		{"POST", "baz/qux|beta22|chunk-end", 24},
		{"GET", strings.Repeat("x", 5), 5},
		{"GET", strings.Repeat("x", 42), 42},
		{"GET", strings.Repeat("x", 300), 300},
	}
	for i, w := range wants {
		resp := readResp(t, br, w.method)
		b, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || resp.StatusCode != 200 || string(b) != w.body || resp.ContentLength != w.cl {
			t.Fatalf("resp %d: status=%d cl=%d body=%q err=%v, want (200, %d, %q)",
				i, resp.StatusCode, resp.ContentLength, b, err, w.cl, w.body)
		}
		if i == 4 && resp.Header.Get("Date") != "Wed, 30 Dec 2026 00:00:00 GMT" {
			t.Fatalf("resp 4 custom Date = %q", resp.Header.Get("Date"))
		}
	}
}

func TestInlineBodyReaderDrainUnreadInvariants(t *testing.T) {
	arena := []byte("0123456789TRAILING")
	var r inlineBodyReader
	if got := r.DrainUnread(); got != nil {
		t.Fatalf("zero inlineBodyReader DrainUnread = %q, want nil", got)
	}

	r.Reset(arena[:10])
	var pre [3]byte
	if n, err := io.ReadFull(&r, pre[:]); err != nil || string(pre[:n]) != "012" {
		t.Fatalf("ReadFull = (%d, %v) %q", n, err, pre[:n])
	}
	if err := r.UnreadByte(); err != nil {
		t.Fatalf("UnreadByte: %v", err)
	}
	rem := r.DrainUnread()
	if string(rem) != "23456789" || cap(rem) != len(rem) {
		t.Fatalf("DrainUnread = %q (len=%d cap=%d), want \"23456789\" cap=8", rem, len(rem), cap(rem))
	}
	_ = append(rem, 'X', 'Y')
	if string(arena[10:]) != "TRAILING" {
		t.Fatalf("trailing arena bytes clobbered: %q", arena[10:])
	}
	if n, err := r.Read(pre[:]); n != 0 || err != io.EOF {
		t.Fatalf("Read after DrainUnread = (%d, %v), want (0, EOF)", n, err)
	}
	if got := r.DrainUnread(); got != nil {
		t.Fatalf("second DrainUnread = %q, want nil", got)
	}

	// Seeking past EOF must also yield nil from DrainUnread.
	r.Reset(arena[:5])
	if _, err := r.Seek(100, io.SeekStart); err != nil {
		t.Fatalf("Seek past end: %v", err)
	}
	if got := r.DrainUnread(); got != nil {
		t.Fatalf("DrainUnread past EOF = %q, want nil", got)
	}
}
