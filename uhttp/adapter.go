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
	"time"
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
// allocates per request; prefer a native Handler for hot routes. A nil h
// returns nil (which answers 404 when used as Options.Handler).
func AdaptHandler(h http.Handler) Handler {
	if h == nil {
		return nil
	}
	return &httpAdapter{h: h}
}

func (a *httpAdapter) ServeHTTP(w ResponseWriter, r *Request) {
	if r.Method == MethodOptions && isAsteriskTarget(r, r.URI.Path) {
		w.WriteHeader(StatusOK)
		return
	}
	proto := Version11
	if r.ProtoMajor == 1 && r.ProtoMinor == 0 {
		proto = Version10
	}
	var remoteAddr string
	if r.RemoteAddr.IsValid() {
		remoteAddr = r.RemoteAddr.String()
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
		RemoteAddr:    remoteAddr,
		TLS:           r.TLS(),
	}).WithContext(r.Context())
	for key, value := range r.Header.All() {
		if equalFoldLower(key, "host") {
			continue
		}
		hr.Header.Add(string(key), string(value))
	}
	if r.Chunked {
		hr.TransferEncoding = []string{"chunked"}
		for _, decl := range hr.Header.Values("Trailer") {
			for elem := range strings.SplitSeq(decl, ",") {
				k := strings.TrimSpace(elem)
				if k == "" || forbiddenTrailer(s2b(k)) {
					continue
				}
				if hr.Trailer == nil {
					hr.Trailer = make(http.Header)
				}
				hr.Trailer[http.CanonicalHeaderKey(k)] = nil
			}
		}
		hr.Header.Del("Trailer")
		hr.Body = &adapterBody{r: r.Body, req: r, hr: hr}
	}
	hw := &httpRWAdapter{w: w, header: make(http.Header)}
	a.h.ServeHTTP(hw, hr)
	hw.finish()
}

// adapterBody wraps a chunked request's Body so that once EOF is reached,
// parsed chunk trailers are populated into hr.Trailer (matching net/http).
type adapterBody struct {
	r   io.Reader
	req *Request
	hr  *http.Request
	eof bool
}

func (b *adapterBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err == io.EOF && !b.eof {
		b.eof = true
		if b.req.Trailer.Len() > 0 {
			if b.hr.Trailer == nil {
				b.hr.Trailer = make(http.Header, b.req.Trailer.Len())
			}
			for k, v := range b.req.Trailer.All() {
				b.hr.Trailer.Add(string(k), string(v))
			}
		}
	}
	return n, err
}

func (b *adapterBody) Close() error { return nil }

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
		// An interim 1xx: snapshot the current headers, send it, then drop only
		// the headers added by this interim copy so any outer middleware headers
		// remain intact for the final response.
		baseLen := len(a.w.Header().kv)
		baseFlags := a.w.Header().flags
		a.copyHeaders()
		a.w.WriteHeader(code)
		a.w.Header().kv = a.w.Header().kv[:baseLen]
		a.w.Header().flags = baseFlags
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

// FlushError implements the interface recognized by http.ResponseController.Flush.
func (a *httpRWAdapter) FlushError() error {
	if !a.wroteHeader {
		a.WriteHeader(http.StatusOK)
	}
	return a.w.Flush()
}

// SetWriteDeadline implements the interface recognized by http.ResponseController.
func (a *httpRWAdapter) SetWriteDeadline(deadline time.Time) error {
	rw := responseWriterOf(a.w)
	if rw == nil || rw.hijacked || rw.conn == nil {
		return http.ErrNotSupported
	}
	if err := rw.flushBatch(); err != nil {
		return err
	}
	rw.customWriteDL = true
	if rw.hc != nil {
		return rw.hc.setCustomWriteDeadline(deadline)
	}
	return rw.conn.SetWriteDeadline(deadline)
}

// SetReadDeadline implements the interface recognized by http.ResponseController.
func (a *httpRWAdapter) SetReadDeadline(deadline time.Time) error {
	rw := responseWriterOf(a.w)
	if rw == nil || rw.hijacked || rw.conn == nil {
		return http.ErrNotSupported
	}
	if err := rw.flushBatch(); err != nil {
		return err
	}
	rw.customReadDL = true
	return rw.conn.SetReadDeadline(deadline)
}

// EnableFullDuplex implements the interface recognized by
// http.ResponseController.EnableFullDuplex; uhttp supports concurrent request
// body reads and response writes natively.
func (a *httpRWAdapter) EnableFullDuplex() error {
	rw := responseWriterOf(a.w)
	if rw == nil || rw.hijacked || rw.conn == nil {
		return http.ErrNotSupported
	}
	return nil
}

func responseWriterOf(w ResponseWriter) *responseWriter {
	for w != nil {
		if rw, ok := w.(*responseWriter); ok {
			return rw
		}
		u, ok := w.(interface{ Unwrap() ResponseWriter })
		if !ok {
			return nil
		}
		w = u.Unwrap()
	}
	return nil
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
