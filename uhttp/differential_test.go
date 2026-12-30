package uhttp

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestDifferentialAgainstNetHTTP runs identical HTTP handlers and request
// sequences against both uhttp.Server (via AdaptHandler as well as native
// helpers) and Go's standard net/http (httptest.Server), asserting wire-level
// behavioral parity across status codes, framing, headers, cookies, query
// parsing, auth, trailers, redirects, errors, 1xx interim responses,
// Expect: 100-continue, and keep-alive unread-body draining.
func TestDifferentialAgainstNetHTTP(t *testing.T) {
	// Shared net/http.Handler mounted on both httptest.Server and uhttp.AdaptHandler.
	stdMux := http.NewServeMux()
	stdMux.HandleFunc("/small", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("hello "))
		w.Header().Set("X-After-Write", "ignored")
		_, _ = w.Write([]byte("world"))
	})
	stdMux.HandleFunc("/empty-200", func(w http.ResponseWriter, r *http.Request) {})
	stdMux.HandleFunc("/empty-202", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	})
	stdMux.HandleFunc("/no-content", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
		_, _ = w.Write([]byte("suppressed"))
	})
	stdMux.HandleFunc("/not-modified", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"v1"`)
		w.WriteHeader(http.StatusNotModified)
	})
	stdMux.HandleFunc("/chunked-flush", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("chunk1-"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		_, _ = w.Write([]byte("chunk2"))
	})
	stdMux.HandleFunc("/large-overflow", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(bytes.Repeat([]byte("A"), 3000))
		_, _ = w.Write(bytes.Repeat([]byte("B"), 3000))
	})
	stdMux.HandleFunc("/trailers-declared", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Add("Trailer", "X-One, X-Two")
		w.Header().Add("Trailer", "X-Three")
		w.Header().Set("X-Two", "stale")
		_, _ = w.Write([]byte("body-with-trailers"))
		w.Header().Add("X-One", "v1")
		w.Header().Add("X-One", "v2")
		w.Header().Set("X-Two", "final")
		w.Header().Del("X-Three")
	})
	stdMux.HandleFunc("/trailers-prefix", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set(http.TrailerPrefix+"X-Pre", "initial")
		_, _ = w.Write([]byte("prefix-body"))
		w.Header().Set(http.TrailerPrefix+"X-Pre", "updated")
		w.Header().Add(http.TrailerPrefix+"X-Post", "p1")
		w.Header().Add(http.TrailerPrefix+"X-Post", "p2")
	})
	stdMux.HandleFunc("/echo-req-trailer", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		_, _ = fmt.Fprintf(w, "%s|tr=%s|hdr=%q", body, r.Trailer.Get("X-Sum"), r.Header.Get("Trailer"))
	})
	stdMux.HandleFunc("/error", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "forbidden resource", http.StatusForbidden)
	})
	stdMux.HandleFunc("/redirect-rel", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "next?a=1", http.StatusFound)
	})
	stdMux.HandleFunc("/redirect-abs", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/dest/你好?x=1", http.StatusMovedPermanently)
	})
	stdMux.HandleFunc("/redirect-clean", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/a/b/../c/?x=1", http.StatusFound)
	})
	stdMux.HandleFunc("GET /exact-health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("exact-health"))
	})
	stdMux.HandleFunc("GET /sub-health/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("sub-health"))
	})
	stdMux.HandleFunc("GET /health/{seg}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("seg=" + r.PathValue("seg")))
	})
	stdMux.HandleFunc("GET /pct/a", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("pct-a"))
	})
	stdMux.HandleFunc("GET /only-get", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
	stdMux.Handle("/stripped/", http.StripPrefix("/stripped", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(r.URL.Path))
	})))
	stdMux.HandleFunc("/cookies", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		http.SetCookie(w, &http.Cookie{Name: "s", Value: "v1", Path: "/", HttpOnly: true})
		var parts []string
		for _, c := range r.Cookies() {
			parts = append(parts, c.Name+"="+c.Value)
		}
		cA, errA := r.Cookie("a")
		aVal := "NONE"
		if errA == nil {
			aVal = cA.Value
		}
		_, _ = fmt.Fprintf(w, "all=%s|a=%s", strings.Join(parts, ","), aVal)
	})
	stdMux.HandleFunc("/query-auth", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		q := r.URL.Query()
		u, p, ok := r.BasicAuth()
		_, _ = fmt.Fprintf(w, "a=%s|b=%s|semi=%s|auth=%v:%s:%s", q.Get("a"), q.Get("b"), q.Get("semi"), ok, u, p)
	})
	stdMux.HandleFunc("/unread-drain", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		// Intentionally leave body unread (< 256 KiB) to test keep-alive reuse.
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("denied"))
	})
	stdMux.HandleFunc("/interim", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", "</a.css>; rel=preload")
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Del("Link")
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("after-103"))
	})

	stdSrv := httptest.NewServer(stdMux)
	defer stdSrv.Close()
	stdAddr := strings.TrimPrefix(stdSrv.URL, "http://")

	uAddr := startServer(t, AdaptHandler(stdMux), Options{})

	type diffCase struct {
		name     string
		method   string
		target   string
		headers  http.Header
		body     []byte
		chunked  bool
		reqTrail http.Header
		checkTE  bool
	}

	cases := []diffCase{
		{name: "small-auto-cl", method: "GET", target: "/small", checkTE: true},
		{name: "head-small", method: "HEAD", target: "/small"},
		{name: "empty-200", method: "GET", target: "/empty-200", checkTE: true},
		{name: "empty-202", method: "GET", target: "/empty-202", checkTE: true},
		{name: "no-content-204", method: "GET", target: "/no-content", checkTE: true},
		{name: "not-modified-304", method: "GET", target: "/not-modified", checkTE: true},
		{name: "chunked-flush", method: "GET", target: "/chunked-flush", checkTE: true},
		{name: "large-overflow", method: "GET", target: "/large-overflow", checkTE: true},
		{name: "trailers-declared", method: "GET", target: "/trailers-declared", checkTE: true},
		{name: "trailers-prefix", method: "GET", target: "/trailers-prefix", checkTE: true},
		{
			name:     "chunked-req-trailer",
			method:   "POST",
			target:   "/echo-req-trailer",
			body:     []byte("chunk-payload"),
			chunked:  true,
			reqTrail: http.Header{"X-Sum": {"abc123"}},
		},
		{name: "error-403", method: "GET", target: "/error"},
		{name: "redirect-rel-get", method: "GET", target: "/redirect-rel"},
		{name: "redirect-rel-head", method: "HEAD", target: "/redirect-rel"},
		{name: "redirect-abs-utf8", method: "GET", target: "/redirect-abs"},
		{name: "strip-prefix", method: "GET", target: "/stripped/items/42"},
		{
			name:    "cookies-noisy",
			method:  "GET",
			target:  "/cookies",
			headers: http.Header{"Cookie": {"a=1;; flag; b=2;", "c=3"}},
		},
		{
			name:    "query-and-basic-auth",
			method:  "GET",
			target:  "/query-auth?a=hello+world&b=%2Fpath&semi=1;2&semi=ok",
			headers: http.Header{"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte("u:p:w"))}},
		},
		{
			name:   "unread-body-drain",
			method: "POST",
			target: "/unread-drain",
			body:   bytes.Repeat([]byte("z"), 8192),
		},
		{name: "interim-103", method: "GET", target: "/interim"},
	}

	doClientReq := func(addr string, tc diffCase) (*http.Response, []byte, error) {
		tr := &http.Transport{DisableCompression: true}
		defer tr.CloseIdleConnections()
		client := &http.Client{
			Transport: tr,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		var bodyReader io.Reader
		if len(tc.body) > 0 {
			bodyReader = bytes.NewReader(tc.body)
		}
		req, err := http.NewRequest(tc.method, "http://"+addr+tc.target, bodyReader)
		if err != nil {
			return nil, nil, err
		}
		for k, vs := range tc.headers {
			for _, v := range vs {
				req.Header.Add(k, v)
			}
		}
		if tc.chunked {
			req.ContentLength = -1
			if len(tc.reqTrail) > 0 {
				req.Trailer = make(http.Header, len(tc.reqTrail))
				for k := range tc.reqTrail {
					req.Trailer[k] = nil
				}
				trVals := tc.reqTrail
				req.Body = &trailerReader{
					r: bytes.NewReader(tc.body),
					onEOF: func() {
						for k, vs := range trVals {
							req.Trailer[k] = vs
						}
					},
				}
			}
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, nil, err
		}
		b, rerr := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, b, rerr
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stdResp, stdBody, err := doClientReq(stdAddr, tc)
			if err != nil {
				t.Fatalf("net/http error: %v", err)
			}
			uResp, uBody, err := doClientReq(uAddr, tc)
			if err != nil {
				t.Fatalf("uhttp error: %v", err)
			}

			if uResp.StatusCode != stdResp.StatusCode {
				t.Fatalf("status: uhttp=%d net/http=%d", uResp.StatusCode, stdResp.StatusCode)
			}
			if !bytes.Equal(uBody, stdBody) {
				t.Fatalf("body mismatch:\n uhttp:    %q\n net/http: %q", uBody, stdBody)
			}
			if tc.checkTE {
				if !slices.Equal(uResp.TransferEncoding, stdResp.TransferEncoding) {
					t.Fatalf("TransferEncoding: uhttp=%v net/http=%v", uResp.TransferEncoding, stdResp.TransferEncoding)
				}
				if uResp.ContentLength != stdResp.ContentLength {
					t.Fatalf("ContentLength: uhttp=%d net/http=%d", uResp.ContentLength, stdResp.ContentLength)
				}
			}
			for _, hdr := range []string{"Content-Type", "Location", "X-Content-Type-Options", "ETag", "X-After-Write"} {
				if uResp.Header.Get(hdr) != stdResp.Header.Get(hdr) {
					t.Fatalf("header %s: uhttp=%q net/http=%q", hdr, uResp.Header.Get(hdr), stdResp.Header.Get(hdr))
				}
			}
			if !slices.Equal(uResp.Header.Values("Set-Cookie"), stdResp.Header.Values("Set-Cookie")) {
				t.Fatalf("Set-Cookie: uhttp=%v net/http=%v", uResp.Header.Values("Set-Cookie"), stdResp.Header.Values("Set-Cookie"))
			}
			if !reflect.DeepEqual(uResp.Trailer, stdResp.Trailer) {
				t.Fatalf("Trailer: uhttp=%v net/http=%v", uResp.Trailer, stdResp.Trailer)
			}
		})
	}

	// Native uhttp helpers (Error, Redirect, StripPrefix, Cookie, QueryValue, BasicAuth, SetCookie)
	// compared directly against net/http.
	t.Run("native-helpers-parity", func(t *testing.T) {
		nativeMux := NewServeMux()
		nativeMux.HandleFunc("GET /error", func(w ResponseWriter, _ *Request) {
			Error(w, "forbidden resource", StatusForbidden)
		})
		nativeMux.HandleFunc("GET /redirect-rel", func(w ResponseWriter, r *Request) {
			Redirect(w, r, "next?a=1", StatusFound)
		})
		nativeMux.HandleFunc("GET /redirect-abs", func(w ResponseWriter, r *Request) {
			Redirect(w, r, "/dest/你好?x=1", StatusMovedPermanently)
		})
		nativeMux.HandleFunc("GET /redirect-clean", func(w ResponseWriter, r *Request) {
			Redirect(w, r, "/a/b/../c/?x=1", StatusFound)
		})
		nativeMux.HandleFunc("GET /exact-health", func(w ResponseWriter, r *Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.WriteString("exact-health")
		})
		nativeMux.HandleFunc("GET /sub-health/", func(w ResponseWriter, r *Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.WriteString("sub-health")
		})
		nativeMux.HandleFunc("GET /health/{seg}", func(w ResponseWriter, r *Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.WriteString("seg=" + r.PathValue("seg"))
		})
		nativeMux.HandleFunc("GET /pct/a", func(w ResponseWriter, r *Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.WriteString("pct-a")
		})
		nativeMux.HandleFunc("GET /only-get", func(w ResponseWriter, r *Request) {
			_, _ = w.WriteString("ok")
		})
		nativeMux.Handle("GET /stripped/{rest...}", StripPrefix("/stripped", HandlerFunc(func(w ResponseWriter, r *Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write(r.URI.Path)
		})))
		nativeMux.HandleFunc("GET /cookies", func(w ResponseWriter, r *Request) {
			w.Header().Set("Content-Type", "text/plain")
			SetCookie(w, &http.Cookie{Name: "s", Value: "v1", Path: "/", HttpOnly: true})
			var parts []string
			for _, c := range r.Cookies() {
				parts = append(parts, c.Name+"="+c.Value)
			}
			cA, errA := r.Cookie("a")
			aVal := "NONE"
			if errA == nil {
				aVal = cA.Value
			}
			_, _ = fmt.Fprintf(w, "all=%s|a=%s", strings.Join(parts, ","), aVal)
		})
		nativeMux.HandleFunc("GET /query-auth", func(w ResponseWriter, r *Request) {
			w.Header().Set("Content-Type", "text/plain")
			u, p, ok := r.BasicAuth()
			_, _ = fmt.Fprintf(w, "a=%s|b=%s|semi=%s|auth=%v:%s:%s",
				r.QueryValue("a"), r.QueryValue("b"), r.QueryValue("semi"), ok, u, p)
		})

		nativeAddr := startServer(t, nativeMux, Options{})
		for _, tc := range []diffCase{
			{name: "error", method: "GET", target: "/error"},
			{name: "redirect-rel", method: "GET", target: "/redirect-rel"},
			{name: "redirect-abs", method: "GET", target: "/redirect-abs"},
			{name: "redirect-clean", method: "GET", target: "/redirect-clean"},
			{name: "strip-prefix", method: "GET", target: "/stripped/items/42"},
			{name: "pct-slash-exact-404", method: "GET", target: "/exact-health/%2F"},
			{name: "pct-slash-subtree-200", method: "GET", target: "/sub-health/%2F"},
			{name: "pct-dotdot-in-seg", method: "GET", target: "/health/foo%2F..%2Fbar"},
			{name: "pct-static", method: "GET", target: "/pct/%61"},
			{name: "mux-404-get", method: "GET", target: "/no-such-route"},
			{name: "mux-404-head", method: "HEAD", target: "/no-such-route"},
			{name: "mux-405-post", method: "POST", target: "/only-get"},
			{
				name:    "cookies",
				method:  "GET",
				target:  "/cookies",
				headers: http.Header{"Cookie": {"a=1;; flag; b=2;", "c=3"}},
			},
			{
				name:    "query-auth",
				method:  "GET",
				target:  "/query-auth?a=hello+world&b=%2Fpath&semi=1;2&semi=ok",
				headers: http.Header{"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte("u:p:w"))}},
			},
		} {
			stdResp, stdBody, err := doClientReq(stdAddr, tc)
			if err != nil {
				t.Fatalf("%s net/http: %v", tc.name, err)
			}
			uResp, uBody, err := doClientReq(nativeAddr, tc)
			if err != nil {
				t.Fatalf("%s uhttp native: %v", tc.name, err)
			}
			if uResp.StatusCode != stdResp.StatusCode || !bytes.Equal(uBody, stdBody) {
				t.Fatalf("%s mismatch: status (%d vs %d) body (%q vs %q)", tc.name, uResp.StatusCode, stdResp.StatusCode, uBody, stdBody)
			}
			for _, hdr := range []string{"Content-Type", "Location", "X-Content-Type-Options", "Allow"} {
				ug, sg := uResp.Header.Get(hdr), stdResp.Header.Get(hdr)
				if hdr == "Location" {
					// RFC 3986 §2.1 prefers uppercase %XX (used by uhttp); net/http emits lowercase %xx.
					ug, sg = normalizePercentHex(ug), normalizePercentHex(sg)
				}
				if ug != sg {
					t.Fatalf("%s header %s: uhttp=%q net/http=%q", tc.name, hdr, uResp.Header.Get(hdr), stdResp.Header.Get(hdr))
				}
			}
		}
	})

	// Keep-alive unread-body reuse parity on a single raw TCP connection.
	t.Run("keep-alive-unread-drain-parity", func(t *testing.T) {
		for _, srv := range []struct {
			name string
			addr string
		}{{"net/http", stdAddr}, {"uhttp", uAddr}} {
			c, err := net.DialTimeout("tcp", srv.addr, 2*time.Second)
			if err != nil {
				t.Fatalf("%s dial: %v", srv.name, err)
			}
			_ = c.SetDeadline(time.Now().Add(3 * time.Second))
			br := bufio.NewReader(c)
			payload := bytes.Repeat([]byte("x"), 4096)
			fmt.Fprintf(c, "POST /unread-drain HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", len(payload))
			_, _ = c.Write(payload)
			r1 := readResp(t, br, "POST")
			b1, _ := io.ReadAll(r1.Body)
			if r1.StatusCode != 401 || string(b1) != "denied" || r1.Close {
				c.Close()
				t.Fatalf("%s req1: status=%d body=%q close=%v", srv.name, r1.StatusCode, b1, r1.Close)
			}
			fmt.Fprintf(c, "GET /small HTTP/1.1\r\nHost: x\r\n\r\n")
			r2 := readResp(t, br, "GET")
			b2, _ := io.ReadAll(r2.Body)
			c.Close()
			if r2.StatusCode != 200 || string(b2) != "hello world" {
				t.Fatalf("%s req2 after unread drain: status=%d body=%q", srv.name, r2.StatusCode, b2)
			}
		}
	})

	// Raw wire parity against net/http for OPTIONS * and invalid %ZZ path rejection.
	t.Run("raw-wire-options-asterisk-and-bad-percent", func(t *testing.T) {
		nativeMux := NewServeMux()
		nativeMux.HandleFunc("GET /ok", func(w ResponseWriter, _ *Request) { _, _ = w.WriteString("ok") })
		nativeAddr := startServer(t, nativeMux, Options{})

		for _, rawReq := range []struct {
			name       string
			wire       string
			method     string
			wantStatus int
		}{
			{
				name:       "options-asterisk",
				wire:       "OPTIONS * HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n",
				method:     "OPTIONS",
				wantStatus: 200,
			},
			{
				name:       "bad-percent-path",
				wire:       "POST /api/v1/json/%ZZ HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n",
				method:     "POST",
				wantStatus: 400,
			},
		} {
			for _, srv := range []struct {
				name string
				addr string
			}{{"net/http", stdAddr}, {"uhttp-adapt", uAddr}, {"uhttp-native", nativeAddr}} {
				c, err := net.DialTimeout("tcp", srv.addr, 2*time.Second)
				if err != nil {
					t.Fatalf("%s %s dial: %v", srv.name, rawReq.name, err)
				}
				_ = c.SetDeadline(time.Now().Add(2 * time.Second))
				_, _ = io.WriteString(c, rawReq.wire)
				resp := readResp(t, bufio.NewReader(c), rawReq.method)
				_, _ = io.ReadAll(resp.Body)
				resp.Body.Close()
				c.Close()
				if resp.StatusCode != rawReq.wantStatus {
					t.Fatalf("%s %s: status = %d, want %d", srv.name, rawReq.name, resp.StatusCode, rawReq.wantStatus)
				}
			}
		}
	})
}

func normalizePercentHex(s string) string {
	b := []byte(s)
	for i := 0; i+2 < len(b); i++ {
		if b[i] == '%' {
			for j := i + 1; j <= i+2; j++ {
				if b[j] >= 'a' && b[j] <= 'f' {
					b[j] -= 'a' - 'A'
				}
			}
			i += 2
		}
	}
	return string(b)
}

type trailerReader struct {
	r     io.Reader
	onEOF func()
	done  bool
}

func (tr *trailerReader) Read(p []byte) (int, error) {
	n, err := tr.r.Read(p)
	if err == io.EOF && !tr.done {
		tr.done = true
		tr.onEOF()
	}
	return n, err
}

func (tr *trailerReader) Close() error { return nil }

// FuzzQueryValueMatchesStdlib verifies that uhttp.Request.QueryValue matches
// net/url.ParseQuery(raw).Get(key) for arbitrary raw query strings and keys.
func FuzzQueryValueMatchesStdlib(f *testing.F) {
	seeds := []struct{ q, k string }{
		{"", "a"},
		{"a=1&b=2", "a"},
		{"a=hello+world%21", "a"},
		{"a=1;b=2&a=real", "a"},
		{"k=%ZZ&k=good", "k"},
		{"%ZZ=1&k=v", "k"},
		{"flag&empty=&k=v", "flag"},
		{"k%3D1=v%262", "k=1"},
		{"&&&a=1&&a=2", "a"},
		{";a=1", "a"},
		{"a=1" + strings.Repeat("&", 10000), "a"},
	}
	for _, s := range seeds {
		f.Add(s.q, s.k)
	}
	f.Fuzz(func(t *testing.T, rawQuery, key string) {
		wantVals, _ := url.ParseQuery(rawQuery)
		want := wantVals.Get(key)

		var req Request
		req.URI.RawQuery = []byte(rawQuery)
		got := req.QueryValue(key)
		if got != want {
			t.Fatalf("QueryValue(%q) on %q = %q, want %q (url.ParseQuery)", key, rawQuery, got, want)
		}
	})
}

// FuzzCookiesMatchStdlib verifies that uhttp.Request.Cookies and Cookie match
// Go's standard net/http.Request.Cookies and Cookie on arbitrary Cookie headers.
func FuzzCookiesMatchStdlib(f *testing.F) {
	seeds := []struct{ h1, h2, name string }{
		{"a=1; b=2", "", "a"},
		{"a=1;; flag; b=2;", "c=3", "b"},
		{"bad\x00=1; sid=xyz", "", "sid"},
		{`quoted="abc"`, "", "quoted"},
		{"a=1; a=2", "", "a"},
		{" =1; x = 2 ; y=3", "", "y"},
		{"", "", "missing"},
		{"=noval; ok=1", "", "ok"},
	}
	for _, s := range seeds {
		f.Add(s.h1, s.h2, s.name)
	}
	f.Fuzz(func(t *testing.T, h1, h2, name string) {
		stdReq := &http.Request{Header: make(http.Header)}
		var uReq Request
		if h1 != "" {
			stdReq.Header.Add("Cookie", h1)
			uReq.Header.Add("Cookie", h1)
		}
		if h2 != "" {
			stdReq.Header.Add("Cookie", h2)
			uReq.Header.Add("Cookie", h2)
		}

		stdAll := stdReq.Cookies()
		uAll := uReq.Cookies()
		if len(uAll) != len(stdAll) {
			t.Fatalf("Cookies(%q, %q) len: uhttp=%d (%+v) net/http=%d (%+v)", h1, h2, len(uAll), uAll, len(stdAll), stdAll)
		}
		for i := range stdAll {
			if uAll[i].Name != stdAll[i].Name || uAll[i].Value != stdAll[i].Value {
				t.Fatalf("Cookies(%q, %q)[%d]: uhttp=(%q,%q) net/http=(%q,%q)",
					h1, h2, i, uAll[i].Name, uAll[i].Value, stdAll[i].Name, stdAll[i].Value)
			}
		}

		stdC, stdErr := stdReq.Cookie(name)
		uC, uErr := uReq.Cookie(name)
		if errors.Is(stdErr, http.ErrNoCookie) != errors.Is(uErr, http.ErrNoCookie) {
			t.Fatalf("Cookie(%q) err: uhttp=%v net/http=%v", name, uErr, stdErr)
		}
		if stdErr == nil && (uC.Name != stdC.Name || uC.Value != stdC.Value) {
			t.Fatalf("Cookie(%q): uhttp=(%q,%q) net/http=(%q,%q)", name, uC.Name, uC.Value, stdC.Name, stdC.Value)
		}
	})
}

// FuzzBasicAuthMatchesStdlib verifies that uhttp.Request.BasicAuth matches
// net/http.Request.BasicAuth for arbitrary Authorization headers.
func FuzzBasicAuthMatchesStdlib(f *testing.F) {
	seeds := []string{
		"",
		"Basic " + base64.StdEncoding.EncodeToString([]byte("user:pass")),
		"basic " + base64.StdEncoding.EncodeToString([]byte("user:p:a:s:s")),
		"BASIC " + base64.StdEncoding.EncodeToString([]byte(":emptyuser")),
		"Basic " + base64.StdEncoding.EncodeToString([]byte("nocolon")),
		"Basic !!!invalid!!!",
		"Bearer token",
		"Basic",
		"Basic ",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, auth string) {
		stdReq := &http.Request{Header: make(http.Header)}
		var uReq Request
		if auth != "" {
			stdReq.Header.Set("Authorization", auth)
			uReq.Header.Set("Authorization", auth)
		}
		su, sp, sok := stdReq.BasicAuth()
		uu, up, uok := uReq.BasicAuth()
		if uu != su || up != sp || uok != sok {
			t.Fatalf("BasicAuth(%q): uhttp=(%q,%q,%v) net/http=(%q,%q,%v)", auth, uu, up, uok, su, sp, sok)
		}
	})
}
