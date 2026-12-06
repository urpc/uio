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
	"io"
	"net/http"
	"net/url"
	"strings"
)

// httpAdapter runs a net/http.Handler on the native engine. This is the
// compatibility path: it allocates (http.Header map, url.URL, string copies)
// to reuse the net/http ecosystem. The native Handler is the zero-alloc fast
// path; prefer it for hot routes.
type httpAdapter struct {
	h http.Handler
}

// AdaptHandler converts a net/http.Handler into a native Handler, for reusing
// the net/http ecosystem (a http.ServeMux, an existing framework) on uhttp:
//
//	srv := uhttp.NewServer(uhttp.Options{Handler: uhttp.AdaptHandler(mux)})
//
// The adapter rebuilds a net/http.Request and adapts the ResponseWriter, so it
// allocates per request; prefer a native Handler for hot routes. A nil h yields
// a Handler that answers 404.
func AdaptHandler(h http.Handler) Handler {
	if h == nil {
		return nil
	}
	return &httpAdapter{h: h}
}

func (a *httpAdapter) ServeHTTP(w ResponseWriter, r *Request) {
	proto := Version11
	if r.ProtoMajor == 1 && r.ProtoMinor == 0 {
		proto = Version10
	}
	hr := (&http.Request{
		Method:        r.Method,
		URL:           adapterURL(r),
		Proto:         proto,
		ProtoMajor:    r.ProtoMajor,
		ProtoMinor:    r.ProtoMinor,
		Header:        make(http.Header),
		Body:          io.NopCloser(r.Body),
		ContentLength: r.ContentLength,
		Host:          adapterHost(r),
		RequestURI:    string(r.URI.Raw),
		RemoteAddr:    r.RemoteAddr.String(),
	}).WithContext(r.Context())
	r.Header.Range(func(key, value []byte) bool {
		hr.Header.Add(string(key), string(value))
		return true
	})
	if r.Chunked {
		hr.TransferEncoding = []string{"chunked"}
	}
	hw := &httpRWAdapter{w: w, header: make(http.Header)}
	a.h.ServeHTTP(hw, hr)
	hw.finish()
}

func adapterURL(r *Request) *url.URL {
	rawPath := string(r.URI.Path)
	u := &url.URL{
		Path:     rawPath,
		RawQuery: string(r.URI.RawQuery),
	}
	if bytes.IndexByte(r.URI.Path, '%') >= 0 {
		if decoded, err := url.PathUnescape(rawPath); err == nil {
			u.Path = decoded
			if u.EscapedPath() != rawPath {
				u.RawPath = rawPath
			}
		}
	}
	if len(r.URI.Scheme) > 0 {
		u.Scheme = string(r.URI.Scheme)
		u.Host = string(r.URI.Host)
	}
	return u
}

// adapterHost resolves the request host: for absolute-form the target-URI
// authority wins over the Host field (RFC 9112 §3.3); otherwise the Host field.
func adapterHost(r *Request) string {
	if len(r.URI.Scheme) > 0 {
		return string(r.URI.Host)
	}
	if h := r.Header.Get("Host"); h != "" {
		return strings.Clone(h)
	}
	return string(r.URI.Host)
}

// httpRWAdapter adapts the native ResponseWriter to http.ResponseWriter.
type httpRWAdapter struct {
	w              ResponseWriter
	header         http.Header
	wroteHeader    bool
	headersFlushed bool
	status         int
}

func (a *httpRWAdapter) Header() http.Header { return a.header }

func (a *httpRWAdapter) WriteHeader(code int) {
	if a.wroteHeader {
		return
	}
	if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols {
		// An interim 1xx: snapshot the current headers, send it, then clear the
		// native header so the final response starts fresh. The adapter stays
		// open for the final status.
		a.copyHeaders()
		a.w.WriteHeader(code)
		a.w.Header().reset()
		return
	}
	a.wroteHeader = true
	a.status = code
	a.flushHeader()
	a.w.WriteHeader(code)
}

func (a *httpRWAdapter) Write(p []byte) (int, error) {
	if !a.wroteHeader {
		a.WriteHeader(http.StatusOK)
	}
	return a.w.Write(p)
}

func (a *httpRWAdapter) Flush() {
	if !a.wroteHeader {
		a.WriteHeader(http.StatusOK)
	}
	_ = a.w.Flush()
}

// ReadFrom forwards to the underlying responseWriter's io.ReaderFrom so
// net/http.ServeContent and http.FileServer fast-path regular files through
// SendFile (sendfile(2) on plain native streams).
func (a *httpRWAdapter) ReadFrom(r io.Reader) (int64, error) {
	if !a.wroteHeader {
		a.WriteHeader(http.StatusOK)
	}
	if rf, ok := a.w.(io.ReaderFrom); ok {
		return rf.ReadFrom(r)
	}
	return io.Copy(responseWriterOnly{a}, r)
}

var _ io.ReaderFrom = (*httpRWAdapter)(nil)

// copyHeaders adds the accumulated http.Header into the native writer.
func (a *httpRWAdapter) copyHeaders() {
	for k, vs := range a.header {
		for _, v := range vs {
			a.w.Header().Add(k, v)
		}
	}
}

// flushHeader copies the accumulated http.Header into the native writer once.
// a.header stays non-nil so post-commit Header() writes remain harmless no-ops,
// matching net/http.ResponseWriter instead of panicking on a nil map.
func (a *httpRWAdapter) flushHeader() {
	if a.headersFlushed {
		return
	}
	a.headersFlushed = true
	a.copyHeaders()
}

// finish ensures headers are flushed when the handler never wrote a body, or
// forwards any post-header trailers (pre-declared Trailer keys and
// TrailerPrefix entries) into the underlying ResponseWriter.
func (a *httpRWAdapter) finish() {
	if !a.headersFlushed {
		a.flushHeader()
		return
	}
	a.flushTrailers()
}

func (a *httpRWAdapter) flushTrailers() {
	dst := a.w.Header()
	// Sync pre-declared Trailer keys (snapshot from the committed response
	// header so post-WriteHeader mutations of the Trailer header itself do not
	// alter the declared set).
	for _, decl := range dst.Values("Trailer") {
		for elem := range strings.SplitSeq(decl, ",") {
			key := strings.TrimSpace(elem)
			if key == "" {
				continue
			}
			dst.Del(key)
			for _, v := range a.header.Values(key) {
				dst.Add(key, v)
			}
		}
	}
	// Replace any TrailerPrefix entries with the handler's final values.
	var oldPrefixed []string
	for i := range dst.kv {
		if strings.HasPrefix(dst.kv[i].key, TrailerPrefix) {
			oldPrefixed = append(oldPrefixed, dst.kv[i].key)
		}
	}
	for _, k := range oldPrefixed {
		dst.Del(k)
	}
	for k, vs := range a.header {
		if !strings.HasPrefix(k, TrailerPrefix) {
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}
