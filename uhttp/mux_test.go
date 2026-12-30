package uhttp

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/urpc/uio"
)

// muxRecorder is a lightweight in-memory ResponseWriter for unit and alloc tests.
type muxRecorder struct {
	header Header
	status int
	body   bytes.Buffer
}

func (r *muxRecorder) reset() {
	r.header.reset()
	r.status = 0
	r.body.Reset()
}

func (r *muxRecorder) Header() *Header           { return &r.header }
func (r *muxRecorder) WriteHeader(code int)      { if r.status == 0 { r.status = code } }
func (r *muxRecorder) Status() int               { return r.status }
func (r *muxRecorder) Flush() error              { return nil }
func (r *muxRecorder) Hijack() (uio.Conn, error) { return nil, ErrUnsupported }
func (r *muxRecorder) SwitchProtocols(string) (uio.Conn, error) {
	return nil, ErrUnsupported
}
func (r *muxRecorder) SendFile(*os.File, int64, int64) (int64, error) { return 0, ErrUnsupported }
func (r *muxRecorder) WriteShared(*uio.SharedBuffer) (int, error)     { return 0, ErrUnsupported }
func (r *muxRecorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = StatusOK
	}
	return r.body.Write(p)
}
func (r *muxRecorder) WriteString(s string) (int, error) {
	if r.status == 0 {
		r.status = StatusOK
	}
	return r.body.WriteString(s)
}

func newTestRequest(method, target string) *Request {
	return &Request{
		Method:     method,
		URI:        parseURI([]byte(target), method),
		ProtoMajor: 1,
		ProtoMinor: 1,
		Body:       noBody,
	}
}

func newBenchRequest(b *testing.B, method, target string) *Request {
	b.Helper()
	raw := method + " " + target + " HTTP/1.1\r\nHost: x\r\n\r\n"
	a := &asyncState{head: make([]byte, len(raw), 1024)}
	copy(a.head, raw)
	a.req.async = a
	if err := parseHead(a.head, &a.req, defaultLimits()); err != nil {
		b.Fatalf("parseHead(%q %q): %v", method, target, err)
	}
	a.req.head = a.head
	return &a.req
}

func TestServeMuxStaticAndMethods(t *testing.T) {
	mux := NewServeMux()
	mux.HandleFunc("GET /{$}", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("root")
	})
	mux.HandleFunc("GET /items", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("get-items")
	})
	mux.HandleFunc("POST /items", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("post-items")
	})
	mux.HandleFunc("HEAD /explicit-head", func(w ResponseWriter, r *Request) {
		w.Header().Set("X-Head", "explicit")
		w.WriteHeader(StatusNoContent)
	})
	mux.HandleFunc("GET /explicit-head", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("get-explicit")
	})
	mux.HandleFunc("/any", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("any:" + r.Method)
	})
	mux.HandleFunc("PURGE /cache", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("purged")
	})

	cases := []struct {
		method     string
		target     string
		wantStatus int
		wantBody   string
		wantAllow  string
		wantHeader string
	}{
		{MethodGet, "/", StatusOK, "root", "", ""},
		{MethodHead, "/", StatusOK, "root", "", ""},
		{MethodPost, "/", StatusMethodNotAllowed, "Method Not Allowed\n", "GET, HEAD", ""},
		{MethodGet, "/items", StatusOK, "get-items", "", ""},
		{MethodHead, "/items", StatusOK, "get-items", "", ""},
		{MethodPost, "/items", StatusOK, "post-items", "", ""},
		{MethodDelete, "/items", StatusMethodNotAllowed, "Method Not Allowed\n", "GET, HEAD, POST", ""},
		{MethodHead, "/explicit-head", StatusNoContent, "", "", "explicit"},
		{MethodGet, "/explicit-head", StatusOK, "get-explicit", "", ""},
		{MethodPatch, "/any", StatusOK, "any:PATCH", "", ""},
		{"PURGE", "/cache", StatusOK, "purged", "", ""},
		{MethodGet, "/cache", StatusMethodNotAllowed, "Method Not Allowed\n", "PURGE", ""},
		{MethodGet, "/missing", StatusNotFound, "404 page not found\n", "", ""},
	}

	for _, tc := range cases {
		var rec muxRecorder
		req := newTestRequest(tc.method, tc.target)
		mux.ServeHTTP(&rec, req)
		if rec.status != tc.wantStatus {
			t.Errorf("%s %s: status = %d, want %d", tc.method, tc.target, rec.status, tc.wantStatus)
		}
		if rec.body.String() != tc.wantBody {
			t.Errorf("%s %s: body = %q, want %q", tc.method, tc.target, rec.body.String(), tc.wantBody)
		}
		if got := rec.header.Get("Allow"); got != tc.wantAllow {
			t.Errorf("%s %s: Allow = %q, want %q", tc.method, tc.target, got, tc.wantAllow)
		}
		if tc.wantHeader != "" && rec.header.Get("X-Head") != tc.wantHeader {
			t.Errorf("%s %s: X-Head = %q, want %q", tc.method, tc.target, rec.header.Get("X-Head"), tc.wantHeader)
		}
	}
}

func TestServeMuxDynamicPrecedenceAndBacktracking(t *testing.T) {
	mux := NewServeMux()
	mux.HandleFunc("GET /users/me", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("static-me")
	})
	mux.HandleFunc("GET /users/{id}", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("get-user:" + r.PathValue("id"))
	})
	mux.HandleFunc("POST /users/{id}", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("post-user:" + string(r.PathValueBytes("id")))
	})
	// Sibling routes sharing the same wildcard depth with different param names.
	mux.HandleFunc("GET /items/{id}/detail", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("detail:" + r.PathValue("id"))
	})
	mux.HandleFunc("POST /items/{item_id}/tags", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("tags:" + r.PathValue("item_id"))
	})
	// Backtracking: literal child /a/b/d misses /a/b/c, must backtrack to /a/{x}/c.
	mux.HandleFunc("GET /a/b/d", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("abd")
	})
	mux.HandleFunc("GET /a/{x}/c", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("axc:" + r.PathValue("x"))
	})
	// Catch-all and exact-end on the same prefix.
	mux.HandleFunc("GET /static/{$}", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("static-index")
	})
	mux.HandleFunc("GET /static/{path...}", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("static-file:" + r.PathValue("path"))
	})
	// Dynamic prefix + exact end.
	mux.HandleFunc("GET /t/{tenant}/{$}", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("tenant-root:" + r.PathValue("tenant"))
	})
	// Dynamic prefix + catch-all.
	mux.HandleFunc("GET /raw/{ns}/{rest...}", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString(r.PathValue("ns") + "|" + r.PathValue("rest"))
	})
	// Overflow (>8 params).
	mux.HandleFunc("GET /p/{p1}/{p2}/{p3}/{p4}/{p5}/{p6}/{p7}/{p8}/{p9}/{p10}", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString(r.PathValue("p1") + "-" + r.PathValue("p8") + "-" + r.PathValue("p9") + "-" + r.PathValue("p10"))
	})

	cases := []struct {
		method     string
		target     string
		wantStatus int
		wantBody   string
		wantAllow  string
	}{
		{MethodGet, "/users/me", StatusOK, "static-me", ""},
		{MethodPost, "/users/me", StatusOK, "post-user:me", ""}, // static GET misses POST, falls back to dynamic POST /users/{id}
		{MethodDelete, "/users/me", StatusMethodNotAllowed, "Method Not Allowed\n", "GET, HEAD, POST"},
		{MethodGet, "/users/42", StatusOK, "get-user:42", ""},
		{MethodGet, "/items/7/detail", StatusOK, "detail:7", ""},
		{MethodPost, "/items/9/tags", StatusOK, "tags:9", ""},
		{MethodGet, "/a/b/d", StatusOK, "abd", ""},
		{MethodGet, "/a/b/c", StatusOK, "axc:b", ""},
		{MethodGet, "/static/", StatusOK, "static-index", ""},
		{MethodGet, "/static/css/app.css", StatusOK, "static-file:css/app.css", ""},
		{MethodGet, "/t/acme/", StatusOK, "tenant-root:acme", ""},
		{MethodGet, "/t/acme", StatusNotFound, "404 page not found\n", ""}, // /{$} does not trigger slash redirect
		{MethodGet, "/raw/v1/a/b/c", StatusOK, "v1|a/b/c", ""},
		{MethodGet, "/raw/v1/", StatusOK, "v1|", ""},
		{MethodGet, "/p/1/2/3/4/5/6/7/8/9/10", StatusOK, "1-8-9-10", ""},
	}

	for _, tc := range cases {
		var rec muxRecorder
		req := newTestRequest(tc.method, tc.target)
		mux.ServeHTTP(&rec, req)
		if rec.status != tc.wantStatus {
			t.Errorf("%s %s: status = %d, want %d", tc.method, tc.target, rec.status, tc.wantStatus)
		}
		if rec.body.String() != tc.wantBody {
			t.Errorf("%s %s: body = %q, want %q", tc.method, tc.target, rec.body.String(), tc.wantBody)
		}
		if got := rec.header.Get("Allow"); got != tc.wantAllow {
			t.Errorf("%s %s: Allow = %q, want %q", tc.method, tc.target, got, tc.wantAllow)
		}
	}
}

func TestServeMuxRedirectsAndCanonicalPaths(t *testing.T) {
	mux := NewServeMux()
	mux.HandleFunc("GET /files/", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("files-get")
	})
	mux.HandleFunc("POST /upload/", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("upload-post")
	})
	mux.HandleFunc("GET /.well-known/health", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("ok")
	})
	mux.HandleFunc("GET /exact/{$}", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("exact")
	})

	cases := []struct {
		method     string
		target     string
		wantStatus int
		wantLoc    string
		wantBody   string
	}{
		// Non-canonical path cleaning: 301 for GET/HEAD, 307 for others.
		{MethodGet, "//files/", StatusMovedPermanently, "/files/", "<a href=\"/files/\">Moved Permanently</a>.\n\n"},
		{MethodGet, "//files?q=1", StatusMovedPermanently, "/files/?q=1", "<a href=\"/files/?q=1\">Moved Permanently</a>.\n\n"}, // single-hop clean + trailing-slash redirect
		{MethodHead, "/a/../files/?k=1", StatusMovedPermanently, "/files/?k=1", ""},
		{MethodPost, "/a/./upload/?x=2", StatusTemporaryRedirect, "/a/upload/?x=2", ""},
		{MethodPut, "/x//y?z=3", StatusTemporaryRedirect, "/x/y?z=3", ""},
		{MethodGet, "/a/..", StatusMovedPermanently, "/", "<a href=\"/\">Moved Permanently</a>.\n\n"},
		{MethodGet, "/a/.", StatusMovedPermanently, "/a", "<a href=\"/a\">Moved Permanently</a>.\n\n"},
		// Trailing-slash subtree redirect.
		{MethodGet, "/files", StatusMovedPermanently, "/files/", "<a href=\"/files/\">Moved Permanently</a>.\n\n"},
		{MethodGet, "/files?v=1", StatusMovedPermanently, "/files/?v=1", "<a href=\"/files/?v=1\">Moved Permanently</a>.\n\n"},
		{MethodPost, "/upload?v=2", StatusTemporaryRedirect, "/upload/?v=2", ""},
		// Wrong method on subtree prefix does not redirect.
		{MethodPost, "/files", StatusNotFound, "", "404 page not found\n"},
		// Exact-end /{$} does not trigger trailing-slash redirect.
		{MethodGet, "/exact", StatusNotFound, "", "404 page not found\n"},
		// Dotfile segments are canonical (no false-positive redirect).
		{MethodGet, "/.well-known/health", StatusOK, "", "ok"},
		// Empty and missing-leading-slash paths are canonicalized.
		{MethodGet, "", StatusMovedPermanently, "/", "<a href=\"/\">Moved Permanently</a>.\n\n"},
		{MethodGet, "users/42", StatusMovedPermanently, "/users/42", "<a href=\"/users/42\">Moved Permanently</a>.\n\n"},
		{MethodGet, "files/", StatusMovedPermanently, "/files/", "<a href=\"/files/\">Moved Permanently</a>.\n\n"},
		// Non-canonical dot or double-slash segments must never bind wildcards or catch-alls.
		{MethodGet, "/users/.", StatusMovedPermanently, "/users", "<a href=\"/users\">Moved Permanently</a>.\n\n"},
		{MethodGet, "/users/..", StatusMovedPermanently, "/", "<a href=\"/\">Moved Permanently</a>.\n\n"},
		{MethodGet, "/files/sub/..", StatusMovedPermanently, "/files/", "<a href=\"/files/\">Moved Permanently</a>.\n\n"},
		{MethodGet, "/files//sub", StatusMovedPermanently, "/files/sub", "<a href=\"/files/sub\">Moved Permanently</a>.\n\n"},
		// OPTIONS * answers 200 OK (RFC 9110 §9.3.7); CONNECT is not canonicalized.
		{MethodOptions, "*", StatusOK, "", ""},
		{MethodConnect, "example.com:443", StatusNotFound, "", "404 page not found\n"},
	}

	for _, tc := range cases {
		var rec muxRecorder
		req := newTestRequest(tc.method, tc.target)
		mux.ServeHTTP(&rec, req)
		if rec.status != tc.wantStatus {
			t.Errorf("%s %s: status = %d, want %d", tc.method, tc.target, rec.status, tc.wantStatus)
		}
		if got := rec.header.Get("Location"); got != tc.wantLoc {
			t.Errorf("%s %s: Location = %q, want %q", tc.method, tc.target, got, tc.wantLoc)
		}
		if rec.body.String() != tc.wantBody {
			t.Errorf("%s %s: body = %q, want %q", tc.method, tc.target, rec.body.String(), tc.wantBody)
		}
	}
}

func TestServeMuxCustomNotFoundAndMethodNotAllowed(t *testing.T) {
	mux := NewServeMux()
	mux.NotFound = HandlerFunc(func(w ResponseWriter, r *Request) {
		w.WriteHeader(StatusNotFound)
		_, _ = w.WriteString("custom-404:" + string(r.URI.Path))
	})
	mux.MethodNotAllowed = HandlerFunc(func(w ResponseWriter, r *Request) {
		allow := w.Header().Get("Allow")
		w.WriteHeader(StatusMethodNotAllowed)
		_, _ = w.WriteString("custom-405:" + allow)
	})
	mux.HandleFunc("GET /only-get", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("ok")
	})

	var rec muxRecorder
	mux.ServeHTTP(&rec, newTestRequest(MethodGet, "/nope"))
	if rec.status != StatusNotFound || rec.body.String() != "custom-404:/nope" {
		t.Fatalf("custom 404 = %d %q", rec.status, rec.body.String())
	}

	rec.reset()
	mux.ServeHTTP(&rec, newTestRequest(MethodPost, "/only-get"))
	if rec.status != StatusMethodNotAllowed || rec.header.Get("Allow") != "GET, HEAD" || rec.body.String() != "custom-405:GET, HEAD" {
		t.Fatalf("custom 405 = %d Allow=%q body=%q", rec.status, rec.header.Get("Allow"), rec.body.String())
	}
}

func TestServeMuxInvalidAndConflictingPatternsPanic(t *testing.T) {
	noop := HandlerFunc(func(ResponseWriter, *Request) {})

	invalid := []string{
		"",
		"no-leading-slash",
		"BAD/METHOD /a",
		"GET /a//b",
		"GET /a/./b",
		"GET /a/../b",
		"GET /a/%2e/b",
		"GET /a/%2E%2e/b",
		"GET /a/%ZZ/b",
		"GET /a/%2",
		"GET /a ",
		"GET /a /b",
		"GET /a\r\nb",
		"GET /a/{unclosed",
		"GET /a/bad}brace",
		"GET /a/{}",
		"GET /a/{$}/more",
		"GET /a/{rest...}/more",
		"GET /a/{id}/{id}",
		"GET /a/{id}/{id...}",
		"GET /a/{b{c}}",
		"GET /a/{bad!name}",
		"GET /a/{bad name}",
		"GET /a/{...}",
		"GET /items?a=1",
		"GET /items#frag",
		"GET /\xff",
		"*",
		"GET *",
	}
	for _, pat := range invalid {
		t.Run("invalid:"+pat, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatalf("expected panic for invalid pattern %q", pat)
				}
			}()
			mux := NewServeMux()
			mux.Handle(pat, noop)
		})
	}

	t.Run("nil-handler", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic for nil Handler")
			}
		}()
		NewServeMux().Handle("GET /a", nil)
	})
	t.Run("nil-handler-func", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic for nil HandleFunc")
			}
		}()
		NewServeMux().HandleFunc("GET /a", nil)
	})

	conflicts := [][2]string{
		{"GET /a", "GET /a"},
		{"/a", "/a"},
		{"GET /a/{x}", "GET /a/{y}"},
		{"GET /a/{x}", "GET /{y}/b"},
		{"/users/me", "POST /users/{id}"},
		{"GET /users/me", "HEAD /users/{id}"},
		{"GET /files/", "GET /files/{rest...}"},
		{"GET /files/", "/files/sub"},
		{"GET /{tenant}/{$}", "GET /static/{path...}"},
		{"GET /pct/%61", "GET /pct/a"},
		{"GET /dest/你好", "GET /dest/%E4%BD%A0%E5%A5%BD"},
		{"OPTIONS *", "OPTIONS *"},
	}
	for _, pair := range conflicts {
		t.Run("conflict:"+pair[0]+"_vs_"+pair[1], func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatalf("expected panic for conflict %q vs %q", pair[0], pair[1])
				}
			}()
			mux := NewServeMux()
			mux.Handle(pair[0], noop)
			mux.Handle(pair[1], noop)
		})
	}

	// Non-conflicting pairs must succeed.
	validPairs := [][2]string{
		{"GET /users/me", "GET /users/{id}"},
		{"GET /users/me", "POST /users/{id}"},
		{"GET /files/", "GET /files/{$}"},
		{"GET /files/", "GET /files/{name}"},
		{"GET /files/", "HEAD /files/"},
		{"GET /a", "GET /a/"},
		{"GET /a/{x}", "GET /a/{$}"},
		{"GET /a/{$}", "GET /a/{x}"},
		{"/files/", "GET /files/sub"},
		{"GET /a%2fb", "GET /a/b"},
		{"OPTIONS *", "OPTIONS /"},
		{"OPTIONS *", "/"},
	}
	for _, pair := range validPairs {
		mux := NewServeMux()
		mux.Handle(pair[0], noop)
		mux.Handle(pair[1], noop)
	}
}

func TestServeMuxEndToEndLiveServer(t *testing.T) {
	mux := NewServeMux()
	mux.HandleFunc("GET /ping", func(w ResponseWriter, r *Request) {
		if r.PathValue("id") != "" {
			t.Errorf("stale PathValue leaked across keep-alive: %q", r.PathValue("id"))
		}
		_, _ = w.WriteString("pong")
	})
	mux.HandleFunc("GET /users/{id}", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("user=" + r.PathValue("id"))
	})
	mux.HandleFunc("POST /users/{id}", func(w ResponseWriter, r *Request) {
		body, _ := io.ReadAll(r.Body)
		_, _ = w.WriteString("update=" + r.PathValue("id") + ":" + string(body))
	})

	addr := startServer(t, mux, Options{})
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// Send 6 pipelined/keep-alive requests on one connection to verify routing,
	// parameter isolation, non-canonical redirects (with and without query),
	// and 405 over real HTTP/1.1 framing.
	raw := strings.Join([]string{
		"GET /users/42 HTTP/1.1\r\nHost: localhost\r\n\r\n",
		"GET /ping HTTP/1.1\r\nHost: localhost\r\n\r\n",
		"POST /users/99 HTTP/1.1\r\nHost: localhost\r\nContent-Length: 5\r\n\r\nhello",
		"GET //users/42?a=1 HTTP/1.1\r\nHost: localhost\r\n\r\n",
		"GET /users/42/.. HTTP/1.1\r\nHost: localhost\r\n\r\n",
		"DELETE /users/42 HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n",
	}, "")
	if _, err := conn.Write([]byte(raw)); err != nil {
		t.Fatal(err)
	}

	br := bufio.NewReader(conn)
	wants := []struct {
		code  int
		body  string
		loc   string
		allow string
	}{
		{http.StatusOK, "user=42", "", ""},
		{http.StatusOK, "pong", "", ""},
		{http.StatusOK, "update=99:hello", "", ""},
		{http.StatusMovedPermanently, "<a href=\"/users/42?a=1\">Moved Permanently</a>.\n\n", "/users/42?a=1", ""},
		{http.StatusMovedPermanently, "<a href=\"/users\">Moved Permanently</a>.\n\n", "/users", ""},
		{http.StatusMethodNotAllowed, "Method Not Allowed\n", "", "GET, HEAD, POST"},
	}
	for i, want := range wants {
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("req %d: ReadResponse: %v", i, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != want.code {
			t.Fatalf("req %d: status = %d, want %d", i, resp.StatusCode, want.code)
		}
		if string(body) != want.body {
			t.Fatalf("req %d: body = %q, want %q", i, string(body), want.body)
		}
		if got := resp.Header.Get("Location"); got != want.loc {
			t.Fatalf("req %d: Location = %q, want %q", i, got, want.loc)
		}
		if got := resp.Header.Get("Allow"); got != want.allow {
			t.Fatalf("req %d: Allow = %q, want %q", i, got, want.allow)
		}
	}
}

func TestServeMuxRedirectPrecedenceAndEdgeCases(t *testing.T) {
	// 1. Ancestor catch-all ("GET /") must not shadow trailing-slash redirect for "GET /files/".
	t.Run("ancestor-catchall-vs-subtree-redirect", func(t *testing.T) {
		mux := NewServeMux()
		mux.HandleFunc("GET /", func(w ResponseWriter, r *Request) {
			_, _ = w.WriteString("root")
		})
		mux.HandleFunc("GET /files/", func(w ResponseWriter, r *Request) {
			_, _ = w.WriteString("files")
		})
		var rec muxRecorder
		mux.ServeHTTP(&rec, newTestRequest(MethodGet, "/files"))
		if rec.status != StatusMovedPermanently || rec.header.Get("Location") != "/files/" {
			t.Fatalf("GET /files = %d Location=%q, want 301 /files/", rec.status, rec.header.Get("Location"))
		}
		rec.reset()
		mux.ServeHTTP(&rec, newTestRequest(MethodGet, "/other"))
		if rec.status != StatusOK || rec.body.String() != "root" {
			t.Fatalf("GET /other = %d %q, want 200 root", rec.status, rec.body.String())
		}
	})

	// 2. Non-canonical redirect must not hijack an exact dynamic match ("GET /{name}")
	//    to a sibling subtree ("GET /files/"), and must single-hop redirect when only
	//    a different method ("POST /files") is static.
	t.Run("non-canonical-vs-dynamic-and-method-static", func(t *testing.T) {
		mux := NewServeMux()
		mux.HandleFunc("GET /{name}", func(w ResponseWriter, r *Request) {
			_, _ = w.WriteString("dyn:" + r.PathValue("name"))
		})
		mux.HandleFunc("GET /files/", func(w ResponseWriter, r *Request) {
			_, _ = w.WriteString("files")
		})
		var rec muxRecorder
		mux.ServeHTTP(&rec, newTestRequest(MethodGet, "//files"))
		if rec.status != StatusMovedPermanently || rec.header.Get("Location") != "/files" {
			t.Fatalf("GET //files = %d Location=%q, want 301 /files", rec.status, rec.header.Get("Location"))
		}

		mux2 := NewServeMux()
		mux2.HandleFunc("POST /files", func(w ResponseWriter, r *Request) {
			_, _ = w.WriteString("post-files")
		})
		mux2.HandleFunc("GET /files/", func(w ResponseWriter, r *Request) {
			_, _ = w.WriteString("get-files")
		})
		rec.reset()
		mux2.ServeHTTP(&rec, newTestRequest(MethodGet, "//files"))
		if rec.status != StatusMovedPermanently || rec.header.Get("Location") != "/files/" {
			t.Fatalf("GET //files with POST /files = %d Location=%q, want 301 /files/", rec.status, rec.header.Get("Location"))
		}

		// Static exact GET /files beats sibling subtree GET /files/ on non-canonical GET //files.
		mux3 := NewServeMux()
		mux3.HandleFunc("GET /files", func(w ResponseWriter, r *Request) { _, _ = w.WriteString("exact") })
		mux3.HandleFunc("GET /files/", func(w ResponseWriter, r *Request) { _, _ = w.WriteString("sub") })
		rec.reset()
		mux3.ServeHTTP(&rec, newTestRequest(MethodGet, "//files"))
		if rec.status != StatusMovedPermanently || rec.header.Get("Location") != "/files" {
			t.Fatalf("GET //files with static GET /files = %d Location=%q, want 301 /files", rec.status, rec.header.Get("Location"))
		}

		// Deep literal under wildcard: exact route prevents appending '/', while
		// subtree-only route under wildcard redirects "/org/acme/files" -> "/org/acme/files/".
		mux4 := NewServeMux()
		mux4.HandleFunc("GET /org/{o}/files", func(w ResponseWriter, r *Request) { _, _ = w.WriteString("exact") })
		mux4.HandleFunc("GET /org/{o}/files/", func(w ResponseWriter, r *Request) { _, _ = w.WriteString("sub") })
		rec.reset()
		mux4.ServeHTTP(&rec, newTestRequest(MethodGet, "//org/acme/files"))
		if rec.status != StatusMovedPermanently || rec.header.Get("Location") != "/org/acme/files" {
			t.Fatalf("GET //org/acme/files = %d Location=%q, want 301 /org/acme/files", rec.status, rec.header.Get("Location"))
		}

		mux5 := NewServeMux()
		mux5.HandleFunc("GET /org/{o}/files/", func(w ResponseWriter, r *Request) { _, _ = w.WriteString("sub") })
		rec.reset()
		mux5.ServeHTTP(&rec, newTestRequest(MethodGet, "/org/acme/files"))
		if rec.status != StatusMovedPermanently || rec.header.Get("Location") != "/org/acme/files/" {
			t.Fatalf("GET /org/acme/files = %d Location=%q, want 301 /org/acme/files/", rec.status, rec.header.Get("Location"))
		}
		rec.reset()
		mux5.ServeHTTP(&rec, newTestRequest(MethodGet, "//org/acme/files"))
		if rec.status != StatusMovedPermanently || rec.header.Get("Location") != "/org/acme/files/" {
			t.Fatalf("GET //org/acme/files subtree-only = %d Location=%q, want 301 /org/acme/files/", rec.status, rec.header.Get("Location"))
		}
	})

	// 2b. Literal child under a node that also has catch-all/wildcard.
	t.Run("literal-under-multi-and-param", func(t *testing.T) {
		mux := NewServeMux()
		mux.HandleFunc("GET /", func(w ResponseWriter, r *Request) { _, _ = w.WriteString("root") })
		mux.HandleFunc("GET /api/v1/health", func(w ResponseWriter, r *Request) { _, _ = w.WriteString("health") })
		mux.HandleFunc("GET /api/{id}", func(w ResponseWriter, r *Request) { _, _ = w.WriteString("id:" + r.PathValue("id")) })
		mux.HandleFunc("GET /api/items/{id}", func(w ResponseWriter, r *Request) { _, _ = w.WriteString("item:" + r.PathValue("id")) })
		mux.HandleFunc("GET /api/top", func(w ResponseWriter, r *Request) { _, _ = w.WriteString("top") })

		var rec muxRecorder
		for _, tc := range []struct {
			method, target string
			wantCode       int
			wantBody       string
		}{
			{MethodGet, "/api/items/9", StatusOK, "item:9"},
			{MethodGet, "/api/top", StatusOK, "top"},
			{MethodGet, "/api/v1/health", StatusOK, "health"},
			{MethodGet, "/api/42", StatusOK, "id:42"},
			{MethodPost, "/api/", StatusMethodNotAllowed, "Method Not Allowed\n"},
		} {
			rec.reset()
			mux.ServeHTTP(&rec, newTestRequest(tc.method, tc.target))
			if rec.status != tc.wantCode || rec.body.String() != tc.wantBody {
				t.Errorf("%s %s = %d %q, want %d %q", tc.method, tc.target, rec.status, rec.body.String(), tc.wantCode, tc.wantBody)
			}
		}
	})

	// 3. Empty ServeMux (default and custom NotFound).
	t.Run("empty-mux", func(t *testing.T) {
		mux := NewServeMux()
		var rec muxRecorder
		mux.ServeHTTP(&rec, newTestRequest(MethodGet, "/"))
		if rec.status != StatusNotFound {
			t.Fatalf("empty default = %d, want 404", rec.status)
		}
		mux.NotFound = HandlerFunc(func(w ResponseWriter, r *Request) {
			w.WriteHeader(StatusNotFound)
			_, _ = w.WriteString("empty-custom")
		})
		rec.reset()
		mux.ServeHTTP(&rec, newTestRequest(MethodGet, "/"))
		if rec.status != StatusNotFound || rec.body.String() != "empty-custom" {
			t.Fatalf("empty custom = %d %q", rec.status, rec.body.String())
		}
	})

	// 4. >8 params with backtracking into extraParams + fan-out >8 literal children (childMap).
	t.Run("overflow-backtrack-and-childmap", func(t *testing.T) {
		mux := NewServeMux()
		for i := 0; i < 10; i++ {
			seg := fmt.Sprintf("k%d", i)
			mux.HandleFunc("GET /fan/"+seg+"/{id}", func(w ResponseWriter, r *Request) {
				_, _ = w.WriteString(seg + ":" + r.PathValue("id"))
			})
		}
		// 10-param route that fails on last literal "end", forcing backtrack to 9-param + catch-all.
		mux.HandleFunc("GET /bt/{p1}/{p2}/{p3}/{p4}/{p5}/{p6}/{p7}/{p8}/{p9}/end", func(w ResponseWriter, r *Request) {
			_, _ = w.WriteString("end")
		})
		mux.HandleFunc("GET /bt/{a1}/{a2}/{a3}/{a4}/{a5}/{a6}/{a7}/{a8}/{rest...}", func(w ResponseWriter, r *Request) {
			_, _ = w.WriteString(r.PathValue("a1") + ":" + r.PathValue("a8") + ":" + r.PathValue("rest"))
		})

		var rec muxRecorder
		mux.ServeHTTP(&rec, newTestRequest(MethodGet, "/fan/k9/77"))
		if rec.status != StatusOK || rec.body.String() != "k9:77" {
			t.Fatalf("childMap lookup = %d %q", rec.status, rec.body.String())
		}
		rec.reset()
		mux.ServeHTTP(&rec, newTestRequest(MethodGet, "/bt/1/2/3/4/5/6/7/8/9/other"))
		if rec.status != StatusOK || rec.body.String() != "1:8:9/other" {
			t.Fatalf("overflow backtrack = %d %q, want 1:8:9/other", rec.status, rec.body.String())
		}
	})
}

func TestServeMuxMethodAllowMatrixAndParamIsolation(t *testing.T) {
	mux := NewServeMux()
	// Static path with all standard methods + custom PURGE.
	for _, m := range []string{MethodGet, MethodPost, MethodPut, MethodPatch, MethodDelete, MethodOptions, "PURGE"} {
		method := m
		mux.HandleFunc(method+" /all", func(w ResponseWriter, r *Request) {
			_, _ = w.WriteString("all:" + method)
		})
	}
	// Dynamic routes with exact, exactEnd, param, and subtree methods for 405 collection.
	mux.HandleFunc("PUT /res/{id}", func(w ResponseWriter, r *Request) { _, _ = w.WriteString("put") })
	mux.HandleFunc("PATCH /res/{id}", func(w ResponseWriter, r *Request) { _, _ = w.WriteString("patch") })
	mux.HandleFunc("DELETE /res/{id}", func(w ResponseWriter, r *Request) { _, _ = w.WriteString("del") })
	mux.HandleFunc("OPTIONS /res/{id}", func(w ResponseWriter, r *Request) { _, _ = w.WriteString("opt") })
	mux.HandleFunc("PURGE /res/{id}", func(w ResponseWriter, r *Request) { _, _ = w.WriteString("purge") })
	mux.HandleFunc("GET /res/special", func(w ResponseWriter, r *Request) { _, _ = w.WriteString("special") })
	mux.HandleFunc("POST /res/only/{$}", func(w ResponseWriter, r *Request) { _, _ = w.WriteString("only") })
	mux.HandleFunc("GET /res/{id}/sub", func(w ResponseWriter, r *Request) { _, _ = w.WriteString("sub") })
	mux.HandleFunc("DELETE /tree/", func(w ResponseWriter, r *Request) { _, _ = w.WriteString("tree") })
	mux.HandleFunc("PUT /tree/{$}", func(w ResponseWriter, r *Request) { _, _ = w.WriteString("tree-exact") })

	// Custom 405 verifies no partial wildcard values leaked from failed match.
	mux.MethodNotAllowed = HandlerFunc(func(w ResponseWriter, r *Request) {
		if r.PathValue("id") != "" {
			t.Errorf("405 handler saw leaked PathValue(id) = %q", r.PathValue("id"))
		}
		w.WriteHeader(StatusMethodNotAllowed)
	})

	var rec muxRecorder
	// 405 on static /all for unregistered method TRACE.
	mux.ServeHTTP(&rec, newTestRequest("TRACE", "/all"))
	wantAll := "DELETE, GET, HEAD, OPTIONS, PATCH, POST, PURGE, PUT"
	if rec.status != StatusMethodNotAllowed || rec.header.Get("Allow") != wantAll {
		t.Fatalf("TRACE /all = %d Allow=%q, want 405 %q", rec.status, rec.header.Get("Allow"), wantAll)
	}

	// 405 on /res/special combines static GET/HEAD + dynamic /res/{id} methods.
	rec.reset()
	mux.ServeHTTP(&rec, newTestRequest(MethodPost, "/res/special"))
	wantSpecial := "DELETE, GET, HEAD, OPTIONS, PATCH, PURGE, PUT"
	if rec.status != StatusMethodNotAllowed || rec.header.Get("Allow") != wantSpecial {
		t.Fatalf("POST /res/special = %d Allow=%q, want 405 %q", rec.status, rec.header.Get("Allow"), wantSpecial)
	}

	// 405 on trailing-slash exactEnd (/res/only/) and exactEnd+multi (/tree/).
	rec.reset()
	mux.ServeHTTP(&rec, newTestRequest(MethodGet, "/res/only/"))
	if rec.status != StatusMethodNotAllowed || rec.header.Get("Allow") != "POST" {
		t.Fatalf("GET /res/only/ = %d Allow=%q, want 405 POST", rec.status, rec.header.Get("Allow"))
	}
	rec.reset()
	mux.ServeHTTP(&rec, newTestRequest(MethodPost, "/tree/"))
	if rec.status != StatusMethodNotAllowed || rec.header.Get("Allow") != "DELETE, PUT" {
		t.Fatalf("POST /tree/ = %d Allow=%q, want 405 DELETE, PUT", rec.status, rec.header.Get("Allow"))
	}

	// 405 on deep param route (/res/{id}/sub) and ancestor subtree (/tree/a/b).
	rec.reset()
	mux.ServeHTTP(&rec, newTestRequest(MethodPost, "/res/42/sub"))
	if rec.status != StatusMethodNotAllowed || rec.header.Get("Allow") != "GET, HEAD" {
		t.Fatalf("POST /res/42/sub = %d Allow=%q, want 405 GET, HEAD", rec.status, rec.header.Get("Allow"))
	}
	rec.reset()
	mux.ServeHTTP(&rec, newTestRequest(MethodGet, "/tree/a/b"))
	if rec.status != StatusMethodNotAllowed || rec.header.Get("Allow") != "DELETE" {
		t.Fatalf("GET /tree/a/b = %d Allow=%q, want 405 DELETE", rec.status, rec.header.Get("Allow"))
	}
}

func TestRequestPathValueAndSetPathValue(t *testing.T) {
	req := newTestRequest(MethodGet, "/ping")
	if req.PathValue("missing") != "" || req.PathValueBytes("missing") != nil {
		t.Fatal("expected empty/nil for missing param")
	}

	// Populate 10 params (8 inline + 2 overflow in extraParams).
	for i := 0; i < 10; i++ {
		req.SetPathValue(fmt.Sprintf("k%d", i), fmt.Sprintf("v%d", i))
	}
	for i := 0; i < 10; i++ {
		k := fmt.Sprintf("k%d", i)
		want := fmt.Sprintf("v%d", i)
		if got := req.PathValue(k); got != want {
			t.Fatalf("PathValue(%q) = %q, want %q", k, got, want)
		}
		if got := string(req.PathValueBytes(k)); got != want {
			t.Fatalf("PathValueBytes(%q) = %q, want %q", k, got, want)
		}
	}

	// Override both an inline param and an overflow param in place.
	req.SetPathValue("k2", "inline-override")
	req.SetPathValue("k9", "extra-override")
	if req.PathValue("k2") != "inline-override" || req.PathValue("k9") != "extra-override" {
		t.Fatalf("override failed: k2=%q k9=%q", req.PathValue("k2"), req.PathValue("k9"))
	}

	// Dispatching through ServeMux resets both inline params and extraParams.
	mux := NewServeMux()
	mux.HandleFunc("GET /ping", func(w ResponseWriter, r *Request) {
		if r.PathValue("k0") != "" || r.PathValue("k9") != "" {
			t.Errorf("stale params after reset: k0=%q k9=%q", r.PathValue("k0"), r.PathValue("k9"))
		}
		w.WriteHeader(StatusOK)
	})
	var rec muxRecorder
	mux.ServeHTTP(&rec, req)
	if rec.status != StatusOK {
		t.Fatalf("status = %d, want 200", rec.status)
	}
}

func TestServeMuxHijackAndAsyncPreservesPathValue(t *testing.T) {
	t.Run("hijack-preserves-pathvalue", func(t *testing.T) {
		mux := NewServeMux()
		gotCh := make(chan string, 1)
		mux.HandleFunc("GET /ws/{room}", func(w ResponseWriter, r *Request) {
			r.SetPathValue("custom", "meta")
			conn, err := w.Hijack()
			if err != nil {
				gotCh <- "err:" + err.Error()
				return
			}
			val := r.PathValue("room") + ":" + r.PathValue("custom")
			_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: " + fmt.Sprintf("%d", len(val)) + "\r\nConnection: close\r\n\r\n" + val))
			_ = conn.Close()
			gotCh <- val
		})

		addr := startServer(t, mux, Options{})
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_, _ = conn.Write([]byte("GET /ws/lobby HTTP/1.1\r\nHost: localhost\r\n\r\n"))
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if got := <-gotCh; got != "lobby:meta" || string(body) != "lobby:meta" {
			t.Fatalf("after Hijack PathValue = %q, wire body = %q, want lobby:meta", got, string(body))
		}
	})

	t.Run("async-executor", func(t *testing.T) {
		mux := NewServeMux()
		mux.HandleFunc("PATCH /items/{id}", func(w ResponseWriter, r *Request) {
			body, _ := io.ReadAll(r.Body)
			_, _ = w.WriteString(r.Method + ":" + r.PathValue("id") + ":" + string(body))
		})
		addr := startServer(t, mux, Options{Handler: mux, Executor: testExec})
		req, err := http.NewRequest(MethodPatch, "http://"+addr+"/items/abc", strings.NewReader("val"))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(body) != "PATCH:abc:val" {
			t.Fatalf("async PATCH = %d %q", resp.StatusCode, string(body))
		}
	})
}

func TestServeMuxConcurrentReadAndRegister(t *testing.T) {
	mux := NewServeMux()
	mux.HandleFunc("GET /base", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("ok")
	})

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var rec muxRecorder
			req := newTestRequest(MethodGet, "/base")
			for i := 0; i < 2000; i++ {
				rec.reset()
				mux.ServeHTTP(&rec, req)
				if rec.status != StatusOK {
					t.Errorf("status = %d, want 200", rec.status)
					return
				}
			}
		}()
	}
	for i := 0; i < 32; i++ {
		mux.HandleFunc(fmt.Sprintf("GET /extra/%d/{id}", i), func(w ResponseWriter, r *Request) {
			_, _ = w.WriteString(r.PathValue("id"))
		})
	}
	wg.Wait()
}

func TestServeMuxZeroAllocHotPath(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping alloc test in short mode")
	}
	mux := NewServeMux()
	mux.HandleFunc("GET /baseline11", func(w ResponseWriter, r *Request) {
		w.WriteHeader(StatusOK)
	})
	mux.HandleFunc("GET /json/{count}", func(w ResponseWriter, r *Request) {
		if len(r.PathValueBytes("count")) == 0 || r.PathValue("count") == "" {
			panic("missing count")
		}
		w.WriteHeader(StatusOK)
	})
	mux.HandleFunc("GET /static/{path...}", func(w ResponseWriter, r *Request) {
		if len(r.PathValueBytes("path")) == 0 {
			panic("missing path")
		}
		w.WriteHeader(StatusOK)
	})

	cases := []struct {
		name   string
		method string
		target string
	}{
		{"static", MethodGet, "/baseline11"},
		{"static-pct", MethodGet, "/%62aseline11"},
		{"param", MethodGet, "/json/40"},
		{"catchall", MethodGet, "/static/js/bundle.js"},
		{"notfound", MethodGet, "/missing/route"},
		{"options-asterisk", MethodOptions, "*"},
	}

	for _, tc := range cases {
		var rec muxRecorder
		req := newTestRequest(tc.method, tc.target)
		allocs := testing.AllocsPerRun(1000, func() {
			rec.reset()
			mux.ServeHTTP(&rec, req)
		})
		if allocs != 0 {
			t.Errorf("%s: allocs = %.2f, want 0", tc.name, allocs)
		}
	}

	// Verify percent-escaped wildcard and catch-all bindings (including >128B
	// catch-all URLs exceeding serveHTTPPct's stack buffer) allocate 0 bytes
	// when backed by a live request's pooled asyncState.head tail capacity.
	longCatchAll := "GET /static/" + strings.Repeat("dir%20sub/", 16) + "app%20v2.js HTTP/1.1\r\nHost: x\r\n\r\n"
	for _, rawLine := range []string{
		"GET /json/4%30 HTTP/1.1\r\nHost: x\r\n\r\n",
		"GET /static/dir%2F1/app%20v2.js HTTP/1.1\r\nHost: x\r\n\r\n",
		longCatchAll,
	} {
		a := &asyncState{head: make([]byte, len(rawLine), 1024)}
		copy(a.head, rawLine)
		a.req.async = a
		if err := parseHead(a.head, &a.req, defaultLimits()); err != nil {
			t.Fatal(err)
		}
		a.req.head = a.head
		var rec muxRecorder
		allocs := testing.AllocsPerRun(1000, func() {
			rec.reset()
			a.req.unescUsed = 0
			mux.ServeHTTP(&rec, &a.req)
		})
		if allocs != 0 {
			t.Errorf("live head-scratch %q: allocs = %.2f, want 0", rawLine, allocs)
		}
		if string(a.req.RawHead()) != rawLine {
			t.Fatalf("RawHead mutated by tail scratch: got %q, want %q", a.req.RawHead(), rawLine)
		}
	}
}

func TestServeMuxPercentEncodingAndRFC3986Parity(t *testing.T) {
	mux := NewServeMux()
	mux.HandleFunc("GET /health", func(w ResponseWriter, _ *Request) {
		_, _ = w.WriteString("exact-health")
	})
	mux.HandleFunc("GET /health/{seg}", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("seg=" + r.PathValue("seg") + "|raw=" + string(r.URI.Path))
	})
	mux.HandleFunc("GET /files/{path...}", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("file=" + r.PathValue("path") + "|raw=" + string(r.URI.Path))
	})
	mux.HandleFunc("GET /pct/a", func(w ResponseWriter, _ *Request) {
		_, _ = w.WriteString("pct-a")
	})
	mux.HandleFunc("GET /esc-pat/%62/{$}", func(w ResponseWriter, _ *Request) {
		_, _ = w.WriteString("esc-b")
	})
	mux.HandleFunc("GET /brace/%7b", func(w ResponseWriter, _ *Request) {
		_, _ = w.WriteString("lit-brace")
	})
	mux.HandleFunc("GET /100%25", func(w ResponseWriter, _ *Request) {
		_, _ = w.WriteString("hundred-pct")
	})
	// 1-segment "/a%2fb" and 2-segment "/a/b" coexist without colliding.
	mux.HandleFunc("GET /a%2fb", func(w ResponseWriter, _ *Request) {
		_, _ = w.WriteString("one-seg-ab")
	})
	mux.HandleFunc("GET /a/b", func(w ResponseWriter, _ *Request) {
		_, _ = w.WriteString("two-seg-ab")
	})
	mux.HandleFunc("GET /sub/", func(w ResponseWriter, _ *Request) {
		_, _ = w.WriteString("sub-tree")
	})

	addr := startServer(t, mux, Options{})

	sendRaw := func(method, target string) (int, http.Header, string) {
		t.Helper()
		c, br := dial(t, addr)
		defer c.Close()
		fmt.Fprintf(c, "%s %s HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n", method, target)
		resp := readResp(t, br, method)
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, resp.Header, string(body)
	}

	// 1. %2F stays inside its segment (RFC 3986 §2.2 & Go 1.22+): no 301 to /health/,
	//    no cross-segment ".." cleaning across %2F, and RawHead/URI.Path stay intact.
	code, _, body := sendRaw("GET", "/health/%2F")
	if code != 200 || body != "seg=/|raw=/health/%2F" {
		t.Fatalf("GET /health/%%2F = %d %q", code, body)
	}
	code, _, body = sendRaw("GET", "/health/foo%2F..%2Fbar")
	if code != 200 || body != "seg=foo/../bar|raw=/health/foo%2F..%2Fbar" {
		t.Fatalf("GET /health/foo%%2F..%%2Fbar = %d %q", code, body)
	}
	code, _, body = sendRaw("GET", "/files/dir%2F1/my%20doc.txt")
	if code != 200 || body != "file=dir/1/my doc.txt|raw=/files/dir%2F1/my%20doc.txt" {
		t.Fatalf("GET /files/... = %d %q", code, body)
	}

	// When only exact "GET /only-health" is registered (no subtree/wildcard),
	// "GET /only-health/%2F" returns 404 (never 301).
	onlyExact := NewServeMux()
	onlyExact.HandleFunc("GET /only-health", func(w ResponseWriter, _ *Request) { _, _ = w.WriteString("ok") })
	var rec muxRecorder
	onlyExact.ServeHTTP(&rec, newTestRequest(MethodGet, "/only-health/%2F"))
	if rec.status != StatusNotFound {
		t.Fatalf("exact-only /only-health/%%2F = %d, want 404", rec.status)
	}

	// 2. Unreserved %2e / %2E dot-segments redirect cleanly while preserving %2F in surviving segments.
	code, hdr, _ := sendRaw("GET", "/a%2Fb/%2e%2e/health")
	if code != 301 || hdr.Get("Location") != "/health" {
		t.Fatalf("GET /a%%2Fb/%%2e%%2e/health = %d loc=%q, want 301 /health", code, hdr.Get("Location"))
	}
	code, hdr, _ = sendRaw("GET", "/files/a%2Fb/%2e/c?k=1")
	if code != 301 || hdr.Get("Location") != "/files/a%2Fb/c?k=1" {
		t.Fatalf("GET /files/a%%2Fb/%%2e/c = %d loc=%q, want 301 /files/a%%2Fb/c?k=1", code, hdr.Get("Location"))
	}
	code, hdr, _ = sendRaw("GET", "/sub/leaf/.%2E")
	if code != 301 || hdr.Get("Location") != "/sub/" {
		t.Fatalf("GET /sub/leaf/.%%2E = %d loc=%q, want single-hop 301 /sub/", code, hdr.Get("Location"))
	}

	// 3. Percent-escaped static routes & 1-segment %2f vs 2-segment /a/b separation.
	for _, tc := range []struct {
		method, target string
		wantCode       int
		wantBody       string
	}{
		{"GET", "/pct/%61", 200, "pct-a"},
		{"GET", "/esc-pat/b/", 200, "esc-b"},
		{"GET", "/brace/%7B", 200, "lit-brace"},
		{"GET", "/100%25", 200, "hundred-pct"},
		{"GET", "/a%2Fb", 200, "one-seg-ab"},
		{"GET", "/a/b", 200, "two-seg-ab"},
		{"GET", "/%61/%62", 200, "two-seg-ab"},
		{"POST", "/a%2Fb", 405, "Method Not Allowed\n"},
		{"OPTIONS", "*", 200, ""},
	} {
		c, h, b := sendRaw(tc.method, tc.target)
		if c != tc.wantCode || b != tc.wantBody {
			t.Fatalf("%s %s = (%d, %q), want (%d, %q)", tc.method, tc.target, c, b, tc.wantCode, tc.wantBody)
		}
		if tc.wantCode == 405 && h.Get("Allow") != "GET, HEAD" {
			t.Fatalf("%s %s Allow = %q, want GET, HEAD", tc.method, tc.target, h.Get("Allow"))
		}
	}

	// 4. Invalid %ZZ in path is rejected at the HTTP parser layer with 400 Bad Request,
	//    whereas malformed %ZZ in query passes parsing.
	code, _, _ = sendRaw("POST", "/api/v1/json/%ZZ")
	if code != 400 {
		t.Fatalf("POST /api/v1/json/%%ZZ = %d, want 400", code)
	}
	code, _, _ = sendRaw("GET", "/pct/a?bad=%ZZ")
	if code != 200 {
		t.Fatalf("GET /pct/a?bad=%%ZZ = %d, want 200", code)
	}

	// 5. Pipelined batch with unescaped PathValues preserves RawHead and zero cross-request overwrite.
	pc, pbr := dial(t, addr)
	defer pc.Close()
	pipe := "GET /health/one%201 HTTP/1.1\r\nHost: x\r\n\r\n" +
		"GET /health/two%2F2 HTTP/1.1\r\nHost: x\r\n\r\n" +
		"HEAD /missing HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n"
	if _, err := io.WriteString(pc, pipe); err != nil {
		t.Fatal(err)
	}
	r1 := readResp(t, pbr, "GET")
	b1, _ := io.ReadAll(r1.Body)
	r2 := readResp(t, pbr, "GET")
	b2, _ := io.ReadAll(r2.Body)
	r3 := readResp(t, pbr, "HEAD")
	b3, _ := io.ReadAll(r3.Body)
	if string(b1) != "seg=one 1|raw=/health/one%201" || string(b2) != "seg=two/2|raw=/health/two%2F2" {
		t.Fatalf("pipelined unescape = %q / %q", b1, b2)
	}
	if r3.StatusCode != 404 || len(b3) != 0 || r3.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("HEAD 404 = %d body=%q ct=%q", r3.StatusCode, b3, r3.Header.Get("Content-Type"))
	}

	// 6. Deferred handler (Defer) and Hijack preserve unescaped PathValue stored in a.head tail.
	deferMux := NewServeMux()
	hijackGot := make(chan string, 1)
	deferMux.HandleFunc("GET /defer/{name}", func(w ResponseWriter, r *Request) {
		d, err := Defer(w)
		if err != nil {
			Error(w, err.Error(), StatusInternalError)
			return
		}
		go func() {
			defer d.Complete()
			_, _ = w.WriteString(r.PathValue("name") + "|" + string(r.URI.Path))
		}()
	})
	deferMux.HandleFunc("GET /hj/{room}", func(w ResponseWriter, r *Request) {
		c, err := w.Hijack()
		if err != nil {
			hijackGot <- "err:" + err.Error()
			return
		}
		val := fmt.Sprintf("%s|%d", r.PathValue("room"), len(r.RawHead()))
		_, _ = c.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok"))
		_ = c.Close()
		hijackGot <- val
	})
	dAddr := startServer(t, deferMux, Options{})
	resp, err := http.Get("http://" + dAddr + "/defer/hello%2Fworld%201")
	if err != nil {
		t.Fatal(err)
	}
	dBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(dBody) != "hello/world 1|/defer/hello%2Fworld%201" {
		t.Fatalf("deferred unescaped PathValue = %q", dBody)
	}

	hc, hbr := dial(t, dAddr)
	defer hc.Close()
	rawHJ := "GET /hj/room%2F42 HTTP/1.1\r\nHost: localhost\r\n\r\n"
	_, _ = io.WriteString(hc, rawHJ)
	hResp := readResp(t, hbr, "GET")
	_, _ = io.ReadAll(hResp.Body)
	hResp.Body.Close()
	if got := <-hijackGot; got != fmt.Sprintf("room/42|%d", len(rawHJ)) {
		t.Fatalf("hijacked unescaped PathValue = %q", got)
	}

	// 7. Unicode UTF-8 pattern literals, custom "OPTIONS *", non-OPTIONS "*" 400,
	//    nested ServeMux scratch preservation, header-rewritten URI.Path unescaping,
	//    and CONNECT dot-segment 404 (not false 405).
	t.Run("utf8-patterns-options-asterisk-nested-and-rewritten-path", func(t *testing.T) {
		inner := NewServeMux()
		var outerSnap string
		inner.HandleFunc("GET /items/{item}", func(w ResponseWriter, r *Request) {
			_, _ = w.WriteString("outer=" + outerSnap + "|inner=" + r.PathValue("item"))
		})

		outer := NewServeMux()
		outer.HandleFunc("OPTIONS *", func(w ResponseWriter, _ *Request) {
			w.Header().Set("Allow", "GET, HEAD, OPTIONS")
			w.WriteHeader(StatusNoContent)
		})
		outer.HandleFunc("GET /dest/你好", func(w ResponseWriter, _ *Request) {
			_, _ = w.WriteString("utf8-static")
		})
		outer.HandleFunc("GET /文档/{id}", func(w ResponseWriter, r *Request) {
			_, _ = w.WriteString("doc=" + r.PathValue("id"))
		})
		outer.HandleFunc("GET /orgs/{org}/{rest...}", func(w ResponseWriter, r *Request) {
			outerSnap = r.PathValue("org")
			r.URI.Path = []byte("/" + r.PathValue("rest"))
			inner.ServeHTTP(w, r)
		})

		// Empty mux still answers OPTIONS * with 200 OK, and synthetic GET * with 400.
		emptyMux := NewServeMux()
		var rec muxRecorder
		emptyMux.ServeHTTP(&rec, newTestRequest(MethodOptions, "*"))
		if rec.status != StatusOK {
			t.Fatalf("empty mux OPTIONS * = %d, want 200", rec.status)
		}
		rec.reset()
		outer.ServeHTTP(&rec, newTestRequest(MethodGet, "*"))
		if rec.status != StatusBadRequest || rec.header.Get("Connection") != "close" {
			t.Fatalf("synthetic GET * = %d conn=%q, want 400 close", rec.status, rec.header.Get("Connection"))
		}

		// CONNECT with non-canonical dot-segments must not falsely report 405 from wildcard/catch-all routes.
		dotMux := NewServeMux()
		dotMux.HandleFunc("GET /users/{id}", func(w ResponseWriter, _ *Request) {})
		dotMux.HandleFunc("GET /files/{rest...}", func(w ResponseWriter, _ *Request) {})
		for _, target := range []string{"/users/..", "/files/a/.."} {
			rec.reset()
			req := &Request{Method: MethodConnect, URI: URI{Raw: []byte(target), Path: []byte(target)}, ProtoMajor: 1, ProtoMinor: 1}
			dotMux.ServeHTTP(&rec, req)
			if rec.status != StatusNotFound {
				t.Fatalf("CONNECT %s = %d (Allow=%q), want 404", target, rec.status, rec.header.Get("Allow"))
			}
		}

		// Middleware rewriting URI.Path (or the whole URI struct) to a %-encoded
		// Header slice inside r.head when the original request-target had
		// pathHasPct == false must still unescape.
		wrapped := HandlerFunc(func(w ResponseWriter, r *Request) {
			if rawURI, ok := r.Header.Lookup("X-Original-URI"); ok && len(rawURI) > 0 {
				p, q, _ := bytes.Cut(rawURI, []byte("?"))
				r.URI = URI{Raw: rawURI, Path: p, RawQuery: q}
			} else if fwd, ok := r.Header.Lookup("X-Forwarded-Path"); ok && len(fwd) > 0 {
				r.URI.Path = fwd
			}
			outer.ServeHTTP(w, r)
		})
		uAddr := startServer(t, wrapped, Options{})
		dialSend := func(wire, method string) (int, http.Header, string) {
			t.Helper()
			c, br := dial(t, uAddr)
			defer c.Close()
			if _, err := io.WriteString(c, wire); err != nil {
				t.Fatal(err)
			}
			resp := readResp(t, br, method)
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			return resp.StatusCode, resp.Header, string(b)
		}

		sc, sh, sb := dialSend("OPTIONS * HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n", "OPTIONS")
		if sc != StatusNoContent || sh.Get("Allow") != "GET, HEAD, OPTIONS" {
			t.Fatalf("custom OPTIONS * = %d Allow=%q, want 204", sc, sh.Get("Allow"))
		}
		sc, _, sb = dialSend("GET /dest/%E4%BD%A0%E5%A5%BD HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n", "GET")
		if sc != StatusOK || sb != "utf8-static" {
			t.Fatalf("UTF-8 static = %d %q", sc, sb)
		}
		sc, _, sb = dialSend("GET /%E6%96%87%E6%A1%A3/readme%201 HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n", "GET")
		if sc != StatusOK || sb != "doc=readme 1" {
			t.Fatalf("UTF-8 param = %d %q", sc, sb)
		}
		sc, _, sb = dialSend("GET /orgs/acme%20corp/items/widget%209 HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n", "GET")
		if sc != StatusOK || sb != "outer=acme corp|inner=widget 9" {
			t.Fatalf("nested ServeMux scratch = %d %q, want outer=acme corp|inner=widget 9", sc, sb)
		}
		sc, _, sb = dialSend("GET /gw HTTP/1.1\r\nHost: x\r\nX-Forwarded-Path: /dest/%E4%BD%A0%E5%A5%BD\r\nConnection: close\r\n\r\n", "GET")
		if sc != StatusOK || sb != "utf8-static" {
			t.Fatalf("header-rewritten path = %d %q, want 200 utf8-static", sc, sb)
		}
		sc, _, sb = dialSend("GET /gw HTTP/1.1\r\nHost: x\r\nX-Original-URI: /dest/%E4%BD%A0%E5%A5%BD?a=1\r\nConnection: close\r\n\r\n", "GET")
		if sc != StatusOK || sb != "utf8-static" {
			t.Fatalf("header-rewritten URI = %d %q, want 200 utf8-static", sc, sb)
		}

		// Zero-alloc nested ServeMux dispatch when both outer and inner wildcards percent-decode.
		nestedInner := NewServeMux()
		var gotOuter, gotInner string
		nestedInner.HandleFunc("GET /items/{item}", func(_ ResponseWriter, r *Request) {
			gotInner = r.PathValue("item")
		})
		nestedOuter := NewServeMux()
		nestedOuter.HandleFunc("GET /orgs/{org}/{rest...}", func(w ResponseWriter, r *Request) {
			gotOuter = r.PathValue("org")
			orig := r.URI.Path
			// Slice "/items/widget%209" directly inside r.head without allocating.
			idx := bytes.Index(orig, []byte("/items/"))
			r.URI.Path = orig[idx:]
			nestedInner.ServeHTTP(w, r)
			r.URI.Path = orig
		})
		rawNested := "GET /orgs/acme%20corp/items/widget%209 HTTP/1.1\r\nHost: x\r\n\r\n"
		na := &asyncState{head: make([]byte, len(rawNested), 1024)}
		copy(na.head, rawNested)
		na.req.async = na
		if err := parseHead(na.head, &na.req, defaultLimits()); err != nil {
			t.Fatal(err)
		}
		na.req.head = na.head
		allocs := testing.AllocsPerRun(1000, func() {
			rec.reset()
			na.req.unescUsed = 0
			nestedOuter.ServeHTTP(&rec, &na.req)
		})
		if allocs != 0 {
			t.Fatalf("nested ServeMux percent-unescape allocs = %.2f, want 0", allocs)
		}
		if gotOuter != "acme corp" || gotInner != "widget 9" {
			t.Fatalf("nested ServeMux bindings = (%q, %q), want (\"acme corp\", \"widget 9\")", gotOuter, gotInner)
		}
	})
}

func BenchmarkServeMuxStatic(b *testing.B) {
	mux := NewServeMux()
	mux.HandleFunc("GET /baseline11", func(w ResponseWriter, r *Request) {})
	mux.HandleFunc("GET /pipeline", func(w ResponseWriter, r *Request) {})
	mux.HandleFunc("POST /echo", func(w ResponseWriter, r *Request) {})
	mux.HandleFunc("GET /json/{count}", func(w ResponseWriter, r *Request) {})
	mux.HandleFunc("GET /delay/{ms}", func(w ResponseWriter, r *Request) {})
	var rec muxRecorder
	req := newBenchRequest(b, MethodGet, "/baseline11")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		mux.ServeHTTP(&rec, req)
	}
}

func BenchmarkServeMuxParam(b *testing.B) {
	mux := NewServeMux()
	mux.HandleFunc("GET /baseline11", func(w ResponseWriter, r *Request) {})
	mux.HandleFunc("GET /json/{count}", func(w ResponseWriter, r *Request) {
		_ = r.PathValueBytes("count")
	})
	mux.HandleFunc("GET /delay/{ms}", func(w ResponseWriter, r *Request) {
		_ = r.PathValueBytes("ms")
	})
	mux.HandleFunc("GET /crud/items/{id}", func(w ResponseWriter, r *Request) {
		_ = r.PathValueBytes("id")
	})
	var rec muxRecorder
	req := newBenchRequest(b, MethodGet, "/crud/items/12345")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		mux.ServeHTTP(&rec, req)
	}
}

func newBenchAPI50Mux() *ServeMux {
	mux := NewServeMux()
	noop := func(w ResponseWriter, r *Request) {}
	staticPaths := []string{
		"/health", "/ready", "/metrics", "/version", "/baseline11",
		"/api/v1/status", "/api/v1/config", "/api/v1/users", "/api/v1/orgs",
		"/api/v1/projects", "/api/v1/teams", "/api/v1/tokens", "/api/v1/sessions",
		"/api/v1/events", "/api/v1/webhooks", "/api/v1/audit/logs", "/api/v1/billing/plan",
		"/api/v1/billing/invoices", "/api/v1/search/code", "/api/v1/search/issues",
		"/api/v1/notifications", "/api/v1/feeds", "/api/v1/keys", "/api/v1/settings",
		"/api/v1/features",
	}
	for _, p := range staticPaths {
		mux.HandleFunc("GET "+p, noop)
	}
	dynPaths := []string{
		"GET /api/v1/users/{id}",
		"PUT /api/v1/users/{id}",
		"DELETE /api/v1/users/{id}",
		"GET /api/v1/users/{id}/repos",
		"GET /api/v1/users/{id}/followers",
		"GET /api/v1/orgs/{org}",
		"GET /api/v1/orgs/{org}/members",
		"GET /api/v1/orgs/{org}/teams/{team}",
		"GET /api/v1/orgs/{org}/repos/{repo}",
		"GET /api/v1/repos/{owner}/{repo}/issues",
		"POST /api/v1/repos/{owner}/{repo}/issues",
		"GET /api/v1/repos/{owner}/{repo}/issues/{number}",
		"PATCH /api/v1/repos/{owner}/{repo}/issues/{number}",
		"GET /api/v1/repos/{owner}/{repo}/pulls/{number}",
		"GET /api/v1/repos/{owner}/{repo}/commits/{sha}",
		"GET /api/v1/repos/{owner}/{repo}/releases/{tag}",
		"GET /api/v1/projects/{id}/columns",
		"GET /api/v1/projects/{id}/cards/{card}",
		"GET /api/v1/teams/{id}/members/{user}",
		"GET /api/v1/webhooks/{id}/deliveries/{delivery}",
		"GET /api/v1/gists/{id}",
		"GET /api/v1/gists/{id}/comments/{comment}",
		"GET /api/v1/deployments/{env}/statuses/{id}",
		"GET /api/v1/assets/{path...}",
		"GET /static/{path...}",
	}
	for _, p := range dynPaths {
		mux.HandleFunc(p, noop)
	}
	return mux
}

func BenchmarkServeMuxAPI50(b *testing.B) {
	mux := newBenchAPI50Mux()
	cases := []struct {
		name   string
		method string
		target string
	}{
		{"Static", MethodGet, "/api/v1/billing/invoices"},
		{"Param1", MethodGet, "/api/v1/users/42918"},
		{"Param3", MethodGet, "/api/v1/repos/urpc/uio/issues/128"},
		{"CatchAll", MethodGet, "/static/assets/js/app.bundle.js"},
		{"NotFound", MethodGet, "/api/v1/unknown/path"},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			var rec muxRecorder
			req := newBenchRequest(b, tc.method, tc.target)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rec.reset()
				mux.ServeHTTP(&rec, req)
			}
		})
	}
}

func FuzzServeMux(f *testing.F) {
	mux := NewServeMux()
	okHandler := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.WriteHeader(StatusOK)
	})
	mux.Handle("GET /{$}", okHandler)
	mux.Handle("GET /health", okHandler)
	mux.Handle("POST /items", okHandler)
	mux.Handle("GET /users/{id}", okHandler)
	mux.Handle("PUT /users/{id}", okHandler)
	mux.Handle("GET /users/{id}/files/{path...}", okHandler)
	mux.Handle("GET /files/", okHandler)
	mux.Handle("GET /exact/{$}", okHandler)
	mux.Handle("/any/{seg}", okHandler)

	seeds := []struct {
		method string
		target string
	}{
		{MethodGet, "/"},
		{MethodGet, "/health"},
		{MethodPost, "/health"},
		{MethodGet, "/files"},
		{MethodGet, "/files/"},
		{MethodGet, "/files/a/b"},
		{MethodGet, "/users/42/files/a/b/c"},
		{MethodGet, "//evil.com"},
		{MethodGet, "//evil.com/"},
		{MethodGet, "///evil.com/foo?x=1"},
		{MethodGet, "/files/../secret"},
		{MethodGet, "/users/./../files"},
		{MethodGet, "/./"},
		{MethodGet, "/.."},
		{MethodGet, ""},
		{MethodGet, "relative/path"},
		{MethodPost, "//evil.com?next=1"},
		{MethodOptions, "*"},
		{"0", "*/.?"},
		{MethodGet, "http://example.com?a=1/b"},
		{MethodConnect, "example.com:443"},
		{"CUSTOM", "/any/hello"},
		{MethodGet, "/health/%2F"},
		{MethodGet, "/users/foo%2F..%2Fbar"},
		{MethodGet, "/a%2Fb/%2e%2e/health"},
		{MethodGet, "/files/a%2Fb/%2e/c"},
		{MethodGet, "//%66iles"},
		{MethodGet, "/%252e/%2e"},
		{MethodGet, "/any/%ZZ"},
	}
	for _, s := range seeds {
		f.Add(s.method, s.target)
	}

	f.Fuzz(func(t *testing.T, method, target string) {
		var rec muxRecorder
		req := newTestRequest(method, target)
		mux.ServeHTTP(&rec, req)

		if rec.status == 0 {
			t.Fatalf("ServeHTTP wrote status 0 for %q %q", method, target)
		}
		if rec.status == StatusMovedPermanently || rec.status == StatusTemporaryRedirect {
			loc := rec.header.Get("Location")
			if loc == "" {
				t.Fatalf("redirect %d without Location for %q %q", rec.status, method, target)
			}
			// Guard against protocol-relative open redirects ("//evil.com").
			pathPart := loc
			if q := strings.IndexByte(pathPart, '?'); q >= 0 {
				pathPart = pathPart[:q]
			}
			if !strings.HasPrefix(pathPart, "/") || strings.HasPrefix(pathPart, "//") {
				t.Fatalf("unsafe redirect Location %q for %q %q", loc, method, target)
			}
			// Following the redirect once must not produce a second redirect.
			var rec2 muxRecorder
			req2 := newTestRequest(method, loc)
			mux.ServeHTTP(&rec2, req2)
			if rec2.status == StatusMovedPermanently || rec2.status == StatusTemporaryRedirect {
				t.Fatalf("redirect chain/loop: %q %q -> %q -> %q", method, target, loc, rec2.header.Get("Location"))
			}
		}
		if rec.status == StatusMethodNotAllowed {
			if rec.header.Get("Allow") == "" {
				t.Fatalf("405 without Allow header for %q %q", method, target)
			}
		}
	})
}

func TestServeMuxLongPercentEncodedMissZeroAlloc(t *testing.T) {
	mux := NewServeMux()
	mux.HandleFunc("GET /baseline11", func(w ResponseWriter, _ *Request) { w.WriteHeader(StatusOK) })
	mux.HandleFunc("GET /delay/{ms}", func(w ResponseWriter, _ *Request) { w.WriteHeader(StatusOK) })
	mux.HandleFunc("GET /static/{name}", func(w ResponseWriter, _ *Request) { w.WriteHeader(StatusOK) })

	// 2000 percent-encoded tokens ("/%41%41..." = 6001 bytes), matching the
	// percent-decode-quadratic resilience probe on a router with dynamic routes.
	longPct := "/" + strings.Repeat("%41", 2000)
	req := newTestRequest(MethodGet, longPct)
	var rec muxRecorder
	rec.header.kv = make([]headerKV, 0, 4)

	allocs := testing.AllocsPerRun(200, func() {
		rec.status = 0
		rec.header.reset()
		rec.body.Reset()
		mux.ServeHTTP(&rec, req)
		if rec.status != StatusNotFound {
			t.Fatalf("status = %d, want 404", rec.status)
		}
	})
	if allocs != 0 {
		t.Fatalf("long percent-encoded miss allocated %.1f allocs/op, want 0", allocs)
	}
}
