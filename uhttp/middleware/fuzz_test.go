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

package middleware

import (
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/urpc/uio"
	"github.com/urpc/uio/uhttp"
)

type fuzzRecorder struct {
	header uhttp.Header
	status int
	body   bytes.Buffer
}

func (r *fuzzRecorder) Header() *uhttp.Header           { return &r.header }
func (r *fuzzRecorder) WriteHeader(code int)            { if r.status == 0 { r.status = code } }
func (r *fuzzRecorder) Status() int                     { return r.status }
func (r *fuzzRecorder) Flush() error                    { return nil }
func (r *fuzzRecorder) Hijack() (uio.Conn, error)       { return nil, uhttp.ErrUnsupported }
func (r *fuzzRecorder) SwitchProtocols(string) (uio.Conn, error) {
	return nil, uhttp.ErrUnsupported
}
func (r *fuzzRecorder) SendFile(*os.File, int64, int64) (int64, error) {
	return 0, uhttp.ErrUnsupported
}
func (r *fuzzRecorder) WriteShared(*uio.SharedBuffer) (int, error) {
	return 0, uhttp.ErrUnsupported
}
func (r *fuzzRecorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = uhttp.StatusOK
	}
	return r.body.Write(p)
}
func (r *fuzzRecorder) WriteString(s string) (int, error) {
	if r.status == 0 {
		r.status = uhttp.StatusOK
	}
	return r.body.WriteString(s)
}

func FuzzAcceptsGzipAndHelpers(f *testing.F) {
	seeds := []struct {
		ae  string
		ct  string
		rid string
	}{
		{"gzip", "text/plain", "req-123"},
		{"gzip, deflate, br", "application/json; charset=utf-8", "abc_DEF.01"},
		{"gzip;q=0, *;q=1", "image/png", "bad\r\nid"},
		{"gzip;q=0.000, deflate;q=1.0", "application/gzip", ""},
		{"*;q=0.5", "text/event-stream; charset=utf-8", strings.Repeat("x", 200)},
		{"x-gzip; q=0.1; foo=bar", "VIDEO/MP4", "has space"},
		{", , , gzip ; Q=NaN , gzip;q=-1, gzip;q=2", "text/html", "\x00\x7f"},
		{strings.Repeat("br;q=0.5,", 64) + "gzip;q=0.1", "application/octet-stream", "ok-id"},
	}
	for _, s := range seeds {
		f.Add([]byte(s.ae), s.ct, []byte(s.rid))
	}

	f.Fuzz(func(t *testing.T, ae []byte, ct string, rid []byte) {
		_ = acceptsGzip(ae)
		_ = isExcludedType(ct, defaultExcludedContentTypes)
		if validRequestID(rid) {
			if len(rid) == 0 || len(rid) > maxIncomingRequestIDLen {
				t.Fatalf("validRequestID accepted invalid length %d", len(rid))
			}
			for _, c := range rid {
				if c < 0x21 || c > 0x7e {
					t.Fatalf("validRequestID accepted unsafe byte 0x%02x", c)
				}
			}
		}
		var h uhttp.Header
		h.Set("Vary", ct)
		appendVary(&h, "Accept-Encoding")
		appendVary(&h, "Origin")
		appendVary(&h, "Accept-Encoding")
	})
}

func FuzzMiddlewareStack(f *testing.F) {
	allowedOrigin := "https://trusted.example"
	base := uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		if r.Header.Get("X-Panic") == "1" {
			panic("fuzz-panic")
		}
		w.Header().Set("Content-Type", "text/plain")
		if payload, ok := r.Header.Lookup("X-Payload"); ok && len(payload) > 0 {
			_, _ = w.Write(payload)
			return
		}
		_, _ = w.WriteString("ok")
	})

	stack := Chain(
		base,
		RequestID(),
		Recover(),
		Logger(func(LogEntry) {}),
		CORSWith(CORSConfig{
			AllowOrigins:     []string{allowedOrigin},
			AllowCredentials: true,
		}),
		CompressWith(CompressConfig{MinSize: 32}),
	)

	f.Add("GET", "/hello", allowedOrigin, "gzip", "req-1", "", "", []byte(strings.Repeat("compressible-data-", 8)), false)
	f.Add("OPTIONS", "/hello", allowedOrigin, "gzip", "bad\r\nid", "POST", "X-Custom, Content-Type", []byte("hi"), false)
	f.Add("OPTIONS", "/hello", "https://evil.example", "gzip", "", "DELETE", "X-Evil", []byte("hi"), false)
	f.Add("POST", "/boom", "https://evil.example", "gzip;q=0", "req-2", "", "", []byte("payload"), true)
	f.Add("HEAD", "/hello", allowedOrigin, "gzip", "req-3", "", "", []byte(strings.Repeat("a", 128)), false)

	f.Fuzz(func(t *testing.T, method, path, origin, acceptEnc, reqID, acrm, acrh string, payload []byte, doPanic bool) {
		if len(payload) > 4096 {
			payload = payload[:4096]
		}
		req := &uhttp.Request{
			Method:     method,
			URI:        uhttp.URI{Raw: []byte(path), Path: []byte(path)},
			ProtoMajor: 1,
			ProtoMinor: 1,
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if acceptEnc != "" {
			req.Header.Set("Accept-Encoding", acceptEnc)
		}
		if reqID != "" {
			req.Header.Set(DefaultRequestIDHeader, reqID)
		}
		if acrm != "" {
			req.Header.Set("Access-Control-Request-Method", acrm)
		}
		if acrh != "" {
			req.Header.Set("Access-Control-Request-Headers", acrh)
		}
		if len(payload) > 0 {
			req.Header.Set("X-Payload", string(payload))
		}
		if doPanic {
			req.Header.Set("X-Panic", "1")
		}

		var rec fuzzRecorder
		stack.ServeHTTP(&rec, req)

		// Request ID must always be present and contain no CR/LF or control chars.
		gotID := rec.header.Get(DefaultRequestIDHeader)
		if gotID == "" || !validRequestID([]byte(gotID)) {
			t.Fatalf("invalid echoed request ID %q", gotID)
		}

		// Disallowed origin must never receive Access-Control-Allow-Origin.
		if origin != "" && origin != allowedOrigin {
			if acao := rec.header.Get("Access-Control-Allow-Origin"); acao != "" {
				t.Fatalf("leaked ACAO=%q for disallowed origin %q", acao, origin)
			}
		}

		// Whenever Content-Encoding: gzip is set, the body must be valid gzip
		// decompressing to the exact payload written by the handler.
		if rec.header.Get("Content-Encoding") == "gzip" {
			gr, err := gzip.NewReader(bytes.NewReader(rec.body.Bytes()))
			if err != nil {
				t.Fatalf("gzip.NewReader failed: %v", err)
			}
			got, err := io.ReadAll(gr)
			if err != nil {
				t.Fatalf("gzip read failed: %v", err)
			}
			if err := gr.Close(); err != nil {
				t.Fatalf("gzip close failed: %v", err)
			}
			if !bytes.Equal(got, payload) {
				t.Fatalf("gzip payload mismatch: got %d bytes want %d", len(got), len(payload))
			}
		}
	})
}
