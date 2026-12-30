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
	"context"
	"crypto/tls"
	"encoding/base64"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Request is a parsed HTTP request. Header fields and URI alias the
// connection's head buffer and stay valid for the duration of the handler
// call; call Clone (or strings.Clone individual values) to retain data beyond
// a normal HTTP handler. After Hijack/SwitchProtocols (including
// uws.Server.UpgradeUHTTP), uhttp retires the head buffer to GC instead of
// recycling it to the pool so retained header/URI strings are never overwritten
// by later requests, though retaining a single uncloned header string will keep
// the entire ~1 KiB head buffer alive for the connection's lifetime. The zero
// value is not usable — requests are produced by the server.
type Request struct {
	Method          string         // canonical method token
	URI             URI            // parsed request-target
	ProtoMajor      int            // 1
	ProtoMinor      int            // 0 or 1
	Header          Header         // request headers (aliased, zero-copy)
	Body            io.Reader      // streaming body; empty reader when none
	Trailer         Header         // chunked trailers, valid after Body is drained
	RemoteAddr      netip.AddrPort // client address
	ContentLength   int64          // declared length, -1 when unknown
	Chunked         bool           // Transfer-Encoding: chunked
	ExpectContinue  bool           // Expect: 100-continue
	Close           bool           // Connection: close (or HTTP/1.0 without keep-alive)
	Upgrade         bool           // Connection: upgrade
	UpgradeProtocol string         // Upgrade header's first protocol token

	head []byte // raw head block (zero-copy), valid for the handler call

	ctx      context.Context
	async    *asyncState          // owning asyncState while dispatched on a Server; nil for synthetic/cloned Requests
	tlsState *tls.ConnectionState // snapshotted TLS state for cloned Requests

	params      [8]pathParam // inline zero-alloc path parameters populated by ServeMux
	extraParams []pathParam  // overflow when a route binds more than 8 parameters
	nparams     uint8        // active entries in params (0..8)

	bodyClaim  bool   // ReceiveFile/SpliceTo/MultipartStream claim the body once (handler goroutine only)
	pathHasPct bool   // true when parseRequestLine saw at least one '%'-escape in URI.Path
	unescUsed  uint16 // bytes claimed in async.head[len(async.head):cap(async.head)] for unescaped PathValues
}

type pathParam struct {
	name  string
	value []byte // aliases r.URI.Path for ServeMux matches
}

// reset clears per-request fields before parseHead while preserving the
// pooled Header/Trailer backing slices and avoiding zeroing fields parseHead
// immediately overwrites.
func (r *Request) reset(remote netip.AddrPort) {
	r.Body = nil
	r.RemoteAddr = remote
	r.ContentLength = 0
	r.Chunked = false
	r.ExpectContinue = false
	r.Close = false
	r.Upgrade = false
	r.UpgradeProtocol = ""
	r.head = nil
	r.ctx = nil
	r.tlsState = nil
	r.unescUsed = 0
	r.resetPathParams()
	r.bodyClaim = false
	r.pathHasPct = false
}

func (r *Request) resetPathParams() {
	if n := r.nparams; n > 0 {
		for i := uint8(0); i < n; i++ {
			r.params[i].name = ""
			r.params[i].value = nil
		}
		r.nparams = 0
	}
	if len(r.extraParams) > 0 {
		clear(r.extraParams)
		r.extraParams = r.extraParams[:0]
	}
}

func (r *Request) rollbackPathParams(savedN uint8, savedExtra int, savedUnesc uint16) {
	r.unescUsed = savedUnesc
	if r.nparams != savedN {
		for i := savedN; i < r.nparams; i++ {
			r.params[i].name = ""
			r.params[i].value = nil
		}
		r.nparams = savedN
	}
	if len(r.extraParams) != savedExtra {
		clear(r.extraParams[savedExtra:])
		r.extraParams = r.extraParams[:savedExtra]
	}
}

func (r *Request) paramCount() int {
	return int(r.nparams) + len(r.extraParams)
}

func (r *Request) addPathParam(name string, value []byte) {
	if int(r.nparams) < len(r.params) {
		r.params[r.nparams] = pathParam{name: name, value: value}
		r.nparams++
		return
	}
	r.extraParams = append(r.extraParams, pathParam{name: name, value: value})
}

// PathValue returns the value for the named path wildcard bound by ServeMux
// (percent-unescaped per path segment), or "" if not present. The returned
// string aliases the connection's request buffer and is valid for the duration
// of the handler call; copy it if retained beyond the call.
func (r *Request) PathValue(name string) string {
	return b2s(r.PathValueBytes(name))
}

// PathValueBytes returns the value for the named path wildcard bound by
// ServeMux (percent-unescaped per path segment) as a read-only zero-copy byte
// slice aliasing the connection's request buffer, or nil if not present. Do
// not mutate the returned bytes; copy them if retained beyond the handler call.
func (r *Request) PathValueBytes(name string) []byte {
	for i := uint8(0); i < r.nparams; i++ {
		if r.params[i].name == name {
			return r.params[i].value
		}
	}
	for i := range r.extraParams {
		if r.extraParams[i].name == name {
			return r.extraParams[i].value
		}
	}
	return nil
}

// unescapeToScratch percent-decodes src into the unused tail capacity of the
// request's pooled head buffer when space permits (keeping raw request bytes
// in a.head[:len(a.head)] untouched), falling back to a dedicated slice only
// for synthetic Requests or when head capacity is full.
func (r *Request) unescapeToScratch(src []byte) []byte {
	if a := r.async; a != nil {
		start := len(a.head) + int(r.unescUsed)
		if cap(a.head)-start >= len(src) {
			dst := a.head[start : start+len(src)]
			n := decodePercent(dst, src)
			if n <= 0xffff-int(r.unescUsed) {
				r.unescUsed += uint16(n)
			} else {
				r.unescUsed = 0xffff
			}
			return dst[:n]
		}
	}
	dst := make([]byte, len(src))
	n := decodePercent(dst, src)
	return dst[:n]
}

// SetPathValue sets name to value so handlers and tests can inspect or
// override wildcard bindings on r.
func (r *Request) SetPathValue(name, value string) {
	val := s2b(value)
	for i := uint8(0); i < r.nparams; i++ {
		if r.params[i].name == name {
			r.params[i].value = val
			return
		}
	}
	for i := range r.extraParams {
		if r.extraParams[i].name == name {
			r.extraParams[i].value = val
			return
		}
	}
	r.addPathParam(name, val)
}

// Context returns the request's context. For requests served by a Server, it
// is canceled when the client connection closes or when ServeHTTP returns
// (matching net/http). Both the context object and its Done channel are
// allocated lazily on demand so handlers that never inspect Context pay zero
// overhead. If a custom context was installed via SetContext, it is returned
// instead; synthetic Requests not served by a Server default to
// context.Background().
func (r *Request) Context() context.Context {
	if r.ctx != nil {
		return r.ctx
	}
	if r.async == nil {
		return context.Background()
	}
	return r.async.requestContext()
}

var (
	closedCtxChan = func() chan struct{} {
		ch := make(chan struct{})
		close(ch)
		return ch
	}()
	errReqCanceled error = context.Canceled
	// closedReqCtx is an immutable already-canceled sentinel stored into
	// httpConn.reqCtx on connection close so lazy r.Context() creation
	// linearizes against onClose via a single atomic CAS.
	closedReqCtx = func() *reqContext {
		c := &reqContext{done: closedCtxChan}
		c.err.Store(&errReqCanceled)
		return c
	}()
)

// reqContext is a per-request context.Context canceled when the client
// connection closes, when ServeHTTP returns, or when the optional parent
// BaseContext is canceled.
type reqContext struct {
	parent    context.Context
	mu        sync.Mutex
	done      chan struct{}
	stopAfter func() bool
	err       atomic.Pointer[error]
}

func (c *reqContext) Deadline() (time.Time, bool) {
	if c.parent != nil {
		return c.parent.Deadline()
	}
	return time.Time{}, false
}

func (c *reqContext) Value(key any) any {
	if c.parent != nil {
		return c.parent.Value(key)
	}
	return nil
}

func (c *reqContext) Err() error {
	if p := c.err.Load(); p != nil {
		return *p
	}
	return nil
}

func (c *reqContext) Done() <-chan struct{} {
	if c == closedReqCtx {
		return closedCtxChan
	}
	c.mu.Lock()
	if c.done == nil {
		if c.err.Load() != nil {
			c.done = closedCtxChan
		} else {
			c.done = make(chan struct{})
		}
	}
	d := c.done
	c.mu.Unlock()
	return d
}

func (c *reqContext) cancel() {
	c.cancelWith(context.Canceled)
}

func (c *reqContext) cancelWith(cause error) {
	if c == closedReqCtx {
		return
	}
	if cause == nil {
		cause = context.Canceled
	}
	c.mu.Lock()
	stop := c.stopAfter
	c.stopAfter = nil
	if c.err.Load() == nil {
		c.err.Store(&cause)
		if c.done != nil {
			close(c.done)
		} else {
			c.done = closedCtxChan
		}
	}
	c.mu.Unlock()
	if stop != nil {
		stop()
	}
}

func (c *reqContext) attachParentCancel() {
	if c.parent == nil || c.parent.Done() == nil {
		return
	}
	if cause := c.parent.Err(); cause != nil {
		c.cancelWith(cause)
		return
	}
	stop := context.AfterFunc(c.parent, func() {
		c.cancelWith(c.parent.Err())
	})
	c.mu.Lock()
	if c.err.Load() != nil {
		c.mu.Unlock()
		stop()
		return
	}
	c.stopAfter = stop
	c.mu.Unlock()
}

// SetContext replaces the request's context in place without copying r.
// Passing nil resets the context to the request's default context. Middleware
// using SetContext should restore the previous context before returning.
func (r *Request) SetContext(ctx context.Context) {
	r.ctx = ctx
}

// WithContext returns a shallow copy of r with its context changed to ctx,
// matching net/http.Request.WithContext. The provided ctx must be non-nil
// (WithContext panics if ctx is nil).
//
// Like r, the returned copy aliases the connection's request buffers and is
// valid only for the duration of the handler call. For zero-allocation
// middleware, prefer SetContext. Because Trailer is populated as a chunked
// request body drains, a copy taken before Body reaches io.EOF leaves Trailer
// empty on the copy (read trailers from the original Request after draining
// Body, or use SetContext).
func (r *Request) WithContext(ctx context.Context) *Request {
	if ctx == nil {
		panic("uhttp: nil context")
	}
	r2 := &Request{
		Method:          r.Method,
		URI:             r.URI,
		ProtoMajor:      r.ProtoMajor,
		ProtoMinor:      r.ProtoMinor,
		Header:          r.Header,
		Body:            r.Body,
		RemoteAddr:      r.RemoteAddr,
		ContentLength:   r.ContentLength,
		Chunked:         r.Chunked,
		ExpectContinue:  r.ExpectContinue,
		Close:           r.Close,
		Upgrade:         r.Upgrade,
		UpgradeProtocol: r.UpgradeProtocol,
		head:            r.head,
		ctx:             ctx,
		async:           r.async,
		tlsState:        r.tlsState,
		params:          r.params,
		nparams:         r.nparams,
		bodyClaim:       r.bodyClaim,
		pathHasPct:      r.pathHasPct,
		unescUsed:       r.unescUsed,
	}
	if len(r.extraParams) > 0 {
		r2.extraParams = append([]pathParam(nil), r.extraParams...)
	}
	// Copy Trailer only when no chunked trailer write can be in flight on the
	// connection turn (avoiding a data race with chunkStream.feed).
	if !r.Chunked || r.async == nil || r.async.consumed.Load() {
		r2.Trailer = r.Trailer
	}
	return r2
}

// Clone returns a deep copy of r detached from the connection's pooled buffers
// with its context changed to ctx, matching net/http.Request.Clone. The provided
// ctx must be non-nil (Clone panics if ctx is nil).
//
// URI slices, Header fields, Trailer fields (when body draining is complete),
// path parameters, and the TLS connection state snapshot are copied into
// independent memory so the returned Request is safe to retain beyond the
// handler call without pinning the connection's head buffer. Body is set to an
// empty reader and RawHead is cleared because the live connection body cannot
// outlive the handler turn.
func (r *Request) Clone(ctx context.Context) *Request {
	if ctx == nil {
		panic("uhttp: nil context")
	}
	var tlsCopy *tls.ConnectionState
	if ts := r.TLS(); ts != nil {
		cp := *ts
		tlsCopy = &cp
	}
	r2 := &Request{
		Method: strings.Clone(r.Method),
		URI: URI{
			Raw:      bytes.Clone(r.URI.Raw),
			Scheme:   bytes.Clone(r.URI.Scheme),
			Host:     bytes.Clone(r.URI.Host),
			Path:     bytes.Clone(r.URI.Path),
			RawQuery: bytes.Clone(r.URI.RawQuery),
		},
		ProtoMajor:      r.ProtoMajor,
		ProtoMinor:      r.ProtoMinor,
		Header:          r.Header.clone(),
		Body:            noBody,
		RemoteAddr:      r.RemoteAddr,
		ContentLength:   r.ContentLength,
		Chunked:         r.Chunked,
		ExpectContinue:  r.ExpectContinue,
		Close:           r.Close,
		Upgrade:         r.Upgrade,
		UpgradeProtocol: strings.Clone(r.UpgradeProtocol),
		ctx:             ctx,
		tlsState:        tlsCopy,
		nparams:         r.nparams,
		pathHasPct:      r.pathHasPct,
	}
	for i := uint8(0); i < r.nparams; i++ {
		r2.params[i] = pathParam{
			name:  strings.Clone(r.params[i].name),
			value: bytes.Clone(r.params[i].value),
		}
	}
	if len(r.extraParams) > 0 {
		r2.extraParams = make([]pathParam, len(r.extraParams))
		for i, p := range r.extraParams {
			r2.extraParams[i] = pathParam{
				name:  strings.Clone(p.name),
				value: bytes.Clone(p.value),
			}
		}
	}
	if !r.Chunked || r.async == nil || r.async.consumed.Load() {
		r2.Trailer = r.Trailer.clone()
	}
	return r2
}

// RawHead returns the raw request head block (request line + headers, ending in
// CRLFCRLF) as a zero-copy view, valid for the duration of the handler call. A
// protocol handoff re-parses it natively (e.g. uws.UpgradeConn) without copying
// the headers into a net/http request.
func (r *Request) RawHead() []byte { return r.head }

// hasBody reports whether the request framing carries a body.
func (r *Request) hasBody() bool {
	return r.Chunked || r.ContentLength > 0
}

// emptyBody is a shared zero-allocation io.ReadCloser for bodyless requests
// (avoids a bytes.NewReader + io.NopCloser allocation per request).
type emptyBody struct{}

func (emptyBody) Read([]byte) (int, error)          { return 0, io.EOF }
func (emptyBody) WriteTo(io.Writer) (int64, error)  { return 0, nil }
func (emptyBody) Close() error                      { return nil }

var _ io.WriterTo = emptyBody{}

var noBody io.ReadCloser = emptyBody{}

// ReceiveFile copies the request body into dst, draining the body stream. It
// claims the body once: a second ReceiveFile or SpliceTo, or a read after it,
// finds the body spent. The bytes pass through memory; an async handler's body
// streams in as it is copied, so a body of any length needs only the stream
// window. For incremental reads use Body directly.
func (r *Request) ReceiveFile(dst *os.File) (int64, error) {
	return r.spliceTo(dst)
}

// SpliceTo copies the request body into dst (a file or another writer),
// draining the body stream; see ReceiveFile for the single-claim contract.
func (r *Request) SpliceTo(dst io.Writer) (int64, error) {
	return r.spliceTo(dst)
}

// MultipartStream validates the request's Content-Type header and returns a
// lazy streaming multipart/form-data consumer over Request.Body without
// buffering files to memory or temporary disk. Like ReceiveFile and SpliceTo,
// it claims the body once on success.
func (r *Request) MultipartStream(limits MultipartLimits) (*MultipartStream, error) {
	if r.bodyClaim {
		return nil, ErrUnsupported
	}
	ms, err := NewMultipartStream(r.Header.Get("Content-Type"), r.Body, limits)
	if err != nil {
		return nil, err
	}
	r.bodyClaim = true
	return ms, nil
}

// TLS returns the TLS connection state on which the request was received, or
// nil for plain (non-TLS) connections.
func (r *Request) TLS() *tls.ConnectionState {
	if r.tlsState != nil {
		return r.tlsState
	}
	if r.async != nil && r.async.hc != nil {
		return r.async.hc.getTLSState()
	}
	return nil
}

// Cookies parses and returns all HTTP cookies sent with the request
// (matching net/http.Request.Cookies). Returned cookie strings are detached
// from the connection's head buffer.
func (r *Request) Cookies() []*http.Cookie {
	lines := r.cookieLines()
	if len(lines) == 0 {
		return []*http.Cookie{}
	}
	return (&http.Request{Header: http.Header{"Cookie": lines}}).Cookies()
}

// Cookie returns the named cookie provided in the request or http.ErrNoCookie
// if not found. If multiple cookies match the given name, only the first one
// is returned (matching net/http.Request.Cookie).
func (r *Request) Cookie(name string) (*http.Cookie, error) {
	if name == "" {
		return nil, http.ErrNoCookie
	}
	lines := r.cookieLines()
	if len(lines) == 0 {
		return nil, http.ErrNoCookie
	}
	return (&http.Request{Header: http.Header{"Cookie": lines}}).Cookie(name)
}

func (r *Request) cookieLines() []string {
	var lines []string
	for i := range r.Header.kv {
		if equalFoldStrLower(r.Header.kv[i].key, "cookie") {
			lines = append(lines, strings.Clone(r.Header.kv[i].value))
		}
	}
	return lines
}

// Query parses r.URI.RawQuery and returns the corresponding values, silently
// discarding malformed pairs (matching net/url.URL.Query).
func (r *Request) Query() url.Values {
	if len(r.URI.RawQuery) == 0 {
		return url.Values{}
	}
	v, _ := url.ParseQuery(string(r.URI.RawQuery))
	if v == nil {
		return url.Values{}
	}
	return v
}

// QueryValue returns the first query parameter value for key from
// r.URI.RawQuery without allocating a url.Values map. Returns "" if absent or
// malformed. Returned values may alias the connection's request buffer for the
// duration of the handler call; copy with strings.Clone if retained beyond it.
func (r *Request) QueryValue(key string) string {
	const maxQueryParams = 10000 // matches net/url.ParseQuery defaultMaxParams
	raw := r.URI.RawQuery
	if len(raw) >= maxQueryParams && bytes.Count(raw, []byte{'&'})+1 > maxQueryParams {
		return ""
	}
nextPair:
	for len(raw) > 0 {
		var pair []byte
		if i := bytes.IndexByte(raw, '&'); i >= 0 {
			pair, raw = raw[:i], raw[i+1:]
		} else {
			pair, raw = raw, nil
		}
		if len(pair) == 0 {
			continue
		}
		eq := -1
		var kEsc, vEsc bool
		for j := 0; j < len(pair); j++ {
			switch pair[j] {
			case ';':
				continue nextPair
			case '=':
				if eq < 0 {
					eq = j
				}
			case '%', '+':
				if eq < 0 {
					kEsc = true
				} else {
					vEsc = true
				}
			}
		}
		var k, v []byte
		if eq >= 0 {
			k, v = pair[:eq], pair[eq+1:]
		} else {
			k = pair
		}
		if kEsc {
			ks, err := url.QueryUnescape(b2s(k))
			if err != nil || ks != key {
				continue
			}
		} else if len(k) != len(key) || b2s(k) != key {
			continue
		}
		if len(v) == 0 {
			return ""
		}
		if vEsc {
			vs, err := url.QueryUnescape(b2s(v))
			if err != nil {
				continue
			}
			return vs
		}
		return b2s(v)
	}
	return ""
}

// BasicAuth returns the username and password provided in the request's
// Authorization header, if the request uses HTTP Basic Authentication
// (matching net/http.Request.BasicAuth).
func (r *Request) BasicAuth() (username, password string, ok bool) {
	auth := r.Header.Get("Authorization")
	if auth == "" {
		return "", "", false
	}
	const prefix = "Basic "
	if len(auth) < len(prefix) || !equalFoldStrLower(auth[:len(prefix)], "basic ") {
		return "", "", false
	}
	c, err := base64.StdEncoding.DecodeString(auth[len(prefix):])
	if err != nil {
		return "", "", false
	}
	cs := string(c)
	username, password, ok = strings.Cut(cs, ":")
	if !ok {
		return "", "", false
	}
	return username, password, true
}

func (r *Request) spliceTo(dst io.Writer) (int64, error) {
	if r.bodyClaim {
		return 0, ErrUnsupported // body already claimed
	}
	r.bodyClaim = true
	return io.Copy(dst, r.Body)
}
