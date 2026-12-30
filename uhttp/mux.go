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
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"
	"unsafe"
)

// ServeMux is a lock-free, zero-allocation HTTP request multiplexer following
// Go 1.22+ pattern syntax:
//
//   - Optional method prefix: "GET /items", "POST /echo", or "/health" (any method).
//     "GET" also matches "HEAD" unless a separate "HEAD" route is registered.
//   - Exact static paths: "/users/me" (dispatched in O(1) via a flat lookup table).
//   - Single-segment wildcards: "/users/{id}" (bound on Request.PathValue / PathValueBytes).
//     Wildcard names accept ASCII letters, digits, '_', and '-'.
//   - Catch-all wildcards: "/static/{path...}" (matches the remainder, including empty).
//   - Subtree prefixes: "/files/" (matches "/files/" and everything under it, and
//     redirects "/files" to "/files/").
//   - Exact-end anchor: "/{$}" or "/files/{$}" (matches only that exact trailing-slash
//     path and does not trigger a "/files" -> "/files/" redirect).
//
// Both registered pattern segments and incoming request paths are percent-unescaped
// segment by segment: escaped slashes ("%2f" / "%2F") remain ordinary data bytes
// within a single segment rather than acting as path separators (RFC 3986 §2.2).
// Non-canonical request paths (empty, missing leading "/", containing "//", or
// literal/percent-encoded "." and ".." segments) are redirected automatically with
// 301 Moved Permanently for GET/HEAD and 307 Temporary Redirect for other methods,
// preserving any query string. CONNECT requests are not path-canonicalized, and
// "OPTIONS *" defaults to 200 OK unless an explicit "OPTIONS *" route is registered
// (RFC 9110 §9.3.7).
// 405 Method Not Allowed checks registered patterns matching the request path
// directly (not path+"/").
//
// Routes are registered with Handle or HandleFunc; registration panics on
// invalid or conflicting patterns. Configure NotFound and MethodNotAllowed
// before serving.
type ServeMux struct {
	// NotFound handles requests whose path matches no registered pattern.
	// When nil, ServeMux replies with a standard 404 Not Found plain-text error.
	NotFound Handler
	// MethodNotAllowed handles requests whose path matches at least one pattern
	// for another method. ServeMux sets the Allow response header before
	// invoking MethodNotAllowed. When nil, ServeMux replies with a standard
	// 405 Method Not Allowed plain-text error.
	MethodNotAllowed Handler

	mu     sync.Mutex
	routes []muxRoute
	table  atomic.Pointer[muxTable]
}

// NewServeMux allocates and returns a new ServeMux.
func NewServeMux() *ServeMux {
	return &ServeMux{}
}

// Handle registers handler for pattern. It panics if handler is nil, pattern is
// malformed, or pattern conflicts with an already registered pattern.
func (m *ServeMux) Handle(pattern string, handler Handler) {
	if handler == nil {
		panic("uhttp: nil handler")
	}
	pat, err := parseMuxPattern(pattern)
	if err != nil {
		panic(fmt.Sprintf("uhttp: invalid pattern %q: %v", pattern, err))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.routes {
		existing := &m.routes[i].pat
		switch compareMuxPatterns(&pat, existing) {
		case relEqual, relConflicts:
			panic(fmt.Sprintf("uhttp: pattern %q conflicts with pattern %q", pat.raw, existing.raw))
		}
	}
	m.routes = append(m.routes, muxRoute{pat: pat, handler: handler})
	m.table.Store(compileMuxTable(m.routes))
}

// HandleFunc registers the handler function for pattern.
func (m *ServeMux) HandleFunc(pattern string, handler func(ResponseWriter, *Request)) {
	if handler == nil {
		panic("uhttp: nil handler")
	}
	m.Handle(pattern, HandlerFunc(handler))
}

// ServeHTTP dispatches r to the most specific matching handler without locking
// or allocating on the fast path.
func (m *ServeMux) ServeHTTP(w ResponseWriter, r *Request) {
	if r.nparams > 0 || len(r.extraParams) > 0 {
		r.resetPathParams()
	}
	rawPath := r.URI.Path
	method := r.Method
	tbl := m.table.Load()
	if tbl == nil {
		if isAsteriskTarget(r, rawPath) {
			m.serveAsterisk(w, r, nil, method)
			return
		}
		m.serveNotFound(w, r)
		return
	}

	slot := methodSlot(method)
	// L1 fast path: O(1) lookup for exact static paths. Registered static
	// patterns are strictly canonical (no "//", "/.", or "/.."), so a hit here
	// is guaranteed canonical and skips isCanonicalPath completely. When no
	// static route's unescaped path contains a literal '%' (from "%25"), any
	// request carrying '%XX' misses tbl.static here and falls through to
	// serveHTTPPct without slowing unescaped static hits.
	var staticHit *muxDispatch
	if !tbl.staticHasPctKey && tbl.staticLenMask&(uint64(1)<<min(len(rawPath), 63)) != 0 {
		if d := tbl.static[string(rawPath)]; d != nil {
			staticHit = d
			if leaf := d.lookup(method, slot); leaf != nil {
				leaf.handler.ServeHTTP(w, r)
				return
			}
			if !tbl.hasDynamic {
				if d.allow != "" {
					m.serveMethodNotAllowed(w, r, d.allow)
					return
				}
			}
		}
	}

	if (r.pathHasPct || !sliceInParsedPath(rawPath, r)) && bytes.IndexByte(rawPath, '%') >= 0 {
		m.serveHTTPPct(w, r, tbl, rawPath, method, slot)
		return
	}

	if tbl.staticHasPctKey && tbl.staticLenMask&(uint64(1)<<min(len(rawPath), 63)) != 0 {
		if d := tbl.static[string(rawPath)]; d != nil {
			staticHit = d
			if leaf := d.lookup(method, slot); leaf != nil {
				leaf.handler.ServeHTTP(w, r)
				return
			}
			if !tbl.hasDynamic {
				if d.allow != "" {
					m.serveMethodNotAllowed(w, r, d.allow)
					return
				}
			}
		}
	}

	// L2 dynamic / subtree matching on the segment trie. matchRest validates
	// canonicality inline (literals are canonical by registration, wildcards
	// reject "."/"..", and catch-all verifies isCanonicalSubpath), avoiding a
	// separate full-path scan on dynamic hits.
	if tbl.hasDynamic && len(rawPath) > 0 && rawPath[0] == '/' {
		if leaf, exact := tbl.root.matchRest(r, rawPath[1:], method, slot); leaf != nil {
			// A trailing-slash subtree redirect ("/dir" -> "/dir/") takes
			// precedence over an inexact ancestor catch-all (such as "/" or
			// "/api/{rest...}"), matching net/http.ServeMux.
			if !exact && rawPath[len(rawPath)-1] != '/' && method != MethodConnect {
				if tbl.root.canRedirectSlash(rawPath, method, slot) {
					r.resetPathParams()
					m.serveRedirectSlash(w, r, rawPath)
					return
				}
			}
			assignMuxParamNames(r, leaf.paramNames)
			leaf.handler.ServeHTTP(w, r)
			return
		}
	}

	if isAsteriskTarget(r, rawPath) {
		m.serveAsterisk(w, r, tbl, method)
		return
	}

	// Slow path (miss): check non-canonical path redirect, trailing-slash
	// redirect, 405 Method Not Allowed, and 404 Not Found.
	// CONNECT uses authority-form and is not an origin-form path to canonicalize.
	if staticHit == nil && method != MethodConnect {
		if !isCanonicalPath(rawPath) {
			// Pass an owned string(rawPath) so cleanMuxPath never returns a
			// subslice aliasing the connection's reusable head buffer.
			clean := cleanMuxPath(string(rawPath))
			if tbl.hasSubtree && len(clean) > 0 && clean[len(clean)-1] != '/' &&
				!tbl.hasExactMatch(s2b(clean), method, slot) &&
				tbl.root.canRedirectSlash(s2b(clean), method, slot) {
				clean += "/"
			}
			m.serveRedirect(w, r, clean)
			return
		}
	}

	if tbl.hasSubtree && len(rawPath) > 0 && rawPath[len(rawPath)-1] != '/' && method != MethodConnect {
		if tbl.root.canRedirectSlash(rawPath, method, slot) {
			m.serveRedirectSlash(w, r, rawPath)
			return
		}
	}

	// Distinguish 405 Method Not Allowed from 404 Not Found.
	if allow := tbl.allowedMethods(rawPath, staticHit); allow != "" {
		m.serveMethodNotAllowed(w, r, allow)
		return
	}
	m.serveNotFound(w, r)
}

// serveHTTPPct handles requests whose path contains percent-encoding ('%').
// Keeping it out-of-line leaves the non-escaped fast path free of unescaping
// branches and stack buffers, while still achieving zero heap allocations via
// stack buffers (for static/literal segments) and Request.unescapeToScratch
// (for wildcard bindings).
//
//go:noinline
func (m *ServeMux) serveHTTPPct(w ResponseWriter, r *Request, tbl *muxTable, rawPath []byte, method string, slot int) {
	if method != MethodConnect && !isCanonicalPctPath(rawPath) {
		clean := cleanMuxPath(replaceEscapedDots(string(rawPath)))
		cleanPct := strings.IndexByte(clean, '%') >= 0
		if tbl.hasSubtree && len(clean) > 0 && clean[len(clean)-1] != '/' &&
			!tbl.hasExactMatchFor(s2b(clean), method, slot, cleanPct) &&
			tbl.root.canRedirectSlashFor(s2b(clean), method, slot, cleanPct) {
			clean += "/"
		}
		m.serveRedirect(w, r, clean)
		return
	}

	// L1 static lookup when rawPath contains no escaped slash (%2f/%2F) and
	// can possibly decode to a registered static route length. Patterns with
	// %2f inside a literal segment have isStatic=false and live exclusively in
	// tbl.root so 1-segment "/a%2fb" never collides with "/a/b".
	var staticHit *muxDispatch
	if tbl.staticLenMask != 0 && len(rawPath) > 0 && rawPath[0] == '/' &&
		(len(rawPath)+2)/3 <= tbl.staticMaxLen && !containsEscapedSlash(rawPath) {
		var sbuf [128]byte
		unesc := unescapeToBuf(sbuf[:], rawPath)
		if tbl.staticLenMask&(uint64(1)<<min(len(unesc), 63)) != 0 {
			if d := tbl.static[string(unesc)]; d != nil {
				staticHit = d
				if leaf := d.lookup(method, slot); leaf != nil {
					leaf.handler.ServeHTTP(w, r)
					return
				}
				if !tbl.hasDynamic {
					if d.allow != "" {
						m.serveMethodNotAllowed(w, r, d.allow)
						return
					}
				}
			}
		}
	}

	if tbl.hasDynamic && len(rawPath) > 0 && rawPath[0] == '/' {
		savedUnesc := r.unescUsed
		if leaf, exact := tbl.root.matchRestPct(r, rawPath[1:], method, slot); leaf != nil {
			if !exact && rawPath[len(rawPath)-1] != '/' && method != MethodConnect {
				if tbl.root.canRedirectSlashFor(rawPath, method, slot, true) {
					r.rollbackPathParams(0, 0, savedUnesc)
					m.serveRedirectSlash(w, r, rawPath)
					return
				}
			}
			assignMuxParamNames(r, leaf.paramNames)
			leaf.handler.ServeHTTP(w, r)
			return
		}
	}

	if tbl.hasSubtree && len(rawPath) > 0 && rawPath[len(rawPath)-1] != '/' && method != MethodConnect {
		if tbl.root.canRedirectSlashFor(rawPath, method, slot, true) {
			m.serveRedirectSlash(w, r, rawPath)
			return
		}
	}

	if allow := tbl.allowedMethodsFor(rawPath, staticHit, true); allow != "" {
		m.serveMethodNotAllowed(w, r, allow)
		return
	}
	m.serveNotFound(w, r)
}

func isAsteriskTarget(r *Request, rawPath []byte) bool {
	return len(rawPath) == 1 && rawPath[0] == '*' &&
		(len(r.URI.Raw) == 0 || (len(r.URI.Raw) == 1 && r.URI.Raw[0] == '*'))
}

func (m *ServeMux) serveAsterisk(w ResponseWriter, r *Request, tbl *muxTable, method string) {
	if method == MethodOptions {
		if tbl != nil && tbl.asterisk != nil {
			tbl.asterisk.handler.ServeHTTP(w, r)
			return
		}
		w.WriteHeader(StatusOK)
		return
	}
	if r.ProtoMajor > 1 || (r.ProtoMajor == 1 && r.ProtoMinor >= 1) {
		w.Header().Set("Connection", "close")
	}
	w.WriteHeader(StatusBadRequest)
}

func (m *ServeMux) serveNotFound(w ResponseWriter, r *Request) {
	if m.NotFound != nil {
		m.NotFound.ServeHTTP(w, r)
		return
	}
	errorReply(w, "", "404 page not found\n", StatusNotFound)
}

func (m *ServeMux) serveMethodNotAllowed(w ResponseWriter, r *Request, allow string) {
	w.Header().Set("Allow", allow)
	if m.MethodNotAllowed != nil {
		m.MethodNotAllowed.ServeHTTP(w, r)
		return
	}
	errorReply(w, "", "Method Not Allowed\n", StatusMethodNotAllowed)
}

func (m *ServeMux) serveRedirect(w ResponseWriter, r *Request, target string) {
	status := StatusTemporaryRedirect
	if r.Method == MethodGet || r.Method == MethodHead {
		status = StatusMovedPermanently
	}
	if len(r.URI.RawQuery) > 0 {
		var sb strings.Builder
		sb.Grow(len(target) + 1 + len(r.URI.RawQuery))
		sb.WriteString(target)
		sb.WriteByte('?')
		sb.Write(r.URI.RawQuery)
		target = sb.String()
	}
	writeRedirectResponse(w, r, target, status)
}

func (m *ServeMux) serveRedirectSlash(w ResponseWriter, r *Request, rawPath []byte) {
	status := StatusTemporaryRedirect
	if r.Method == MethodGet || r.Method == MethodHead {
		status = StatusMovedPermanently
	}
	var sb strings.Builder
	extra := 1
	if len(r.URI.RawQuery) > 0 {
		extra += 1 + len(r.URI.RawQuery)
	}
	sb.Grow(len(rawPath) + extra)
	sb.Write(rawPath)
	sb.WriteByte('/')
	if len(r.URI.RawQuery) > 0 {
		sb.WriteByte('?')
		sb.Write(r.URI.RawQuery)
	}
	writeRedirectResponse(w, r, sb.String(), status)
}

func assignMuxParamNames(r *Request, names []string) {
	n := int(r.nparams)
	for i := 0; i < n && i < len(names); i++ {
		r.params[i].name = names[i]
	}
	for j := range r.extraParams {
		idx := n + j
		if idx < len(names) {
			r.extraParams[j].name = names[idx]
		}
	}
}

// isCanonicalPath reports whether p is already canonical (non-empty, starts
// with '/', and contains no "//", "/.", or "/.." segments) in a single
// zero-allocation scan.
func isCanonicalPath(p []byte) bool {
	if len(p) == 0 || p[0] != '/' {
		return false
	}
	return isCanonicalSubpath(p[1:])
}

// isCanonicalSubpath reports whether rest (the slice immediately following a
// '/') contains no empty ("//") or dot ("." / "..") segments.
func isCanonicalSubpath(rest []byte) bool {
	if len(rest) == 0 {
		return true
	}
	for i := 0; ; {
		if rest[i] == '/' {
			return false
		}
		if rest[i] == '.' {
			if i+1 == len(rest) || rest[i+1] == '/' {
				return false
			}
			if rest[i+1] == '.' && (i+2 == len(rest) || rest[i+2] == '/') {
				return false
			}
		}
		slash := bytes.IndexByte(rest[i:], '/')
		if slash < 0 {
			return true
		}
		i += slash + 1
		if i == len(rest) {
			return true
		}
	}
}

func isDotSegment(seg []byte) bool {
	return seg[0] == '.' && (len(seg) == 1 || (len(seg) == 2 && seg[1] == '.'))
}

func isMuxDotSegment(seg []byte, pct bool) bool {
	if pct {
		return dotSegmentKind(seg) != 0
	}
	return isDotSegment(seg)
}

func isMuxCanonicalSubpath(rest []byte, pct bool) bool {
	if pct {
		return isCanonicalPctSubpath(rest)
	}
	return isCanonicalSubpath(rest)
}

// sliceInParsedPath reports whether rawPath still lies within the path portion
// of an origin-form wire request-target parsed by parseHead (so Request.pathHasPct
// applies to it, including after StripPrefix, without trusting Header/Query slices
// or an overwritten Request.URI; rare absolute-form requests fall back to
// bytes.IndexByte).
func sliceInParsedPath(rawPath []byte, r *Request) bool {
	rawOff := len(r.Method) + 1
	if len(r.head)-len(r.URI.Raw) <= rawOff || len(r.URI.Scheme) != 0 {
		return false
	}
	tlen := len(r.URI.Raw) - len(r.URI.RawQuery)
	if len(rawPath) == 0 || len(rawPath) > tlen {
		return false
	}
	rawBase := uintptr(unsafe.Pointer(unsafe.SliceData(r.URI.Raw)))
	if rawBase-uintptr(unsafe.Pointer(unsafe.SliceData(r.head))) != uintptr(rawOff) {
		return false
	}
	off := uintptr(unsafe.Pointer(unsafe.SliceData(rawPath))) - rawBase
	return off <= uintptr(tlen-len(rawPath))
}

func consumeEscapedOrLiteralDot(b []byte) ([]byte, bool) {
	if len(b) > 0 && b[0] == '.' {
		return b[1:], true
	}
	if len(b) >= 3 && b[0] == '%' && b[1] == '2' && (b[2]|0x20) == 'e' {
		return b[3:], true
	}
	return nil, false
}

// dotSegmentKind returns 1 if seg percent-unescapes to ".", 2 if "..", else 0.
func dotSegmentKind(seg []byte) int {
	r1, ok := consumeEscapedOrLiteralDot(seg)
	if !ok {
		return 0
	}
	if len(r1) == 0 {
		return 1
	}
	r2, ok := consumeEscapedOrLiteralDot(r1)
	if ok && len(r2) == 0 {
		return 2
	}
	return 0
}

func containsEscapedSlash(p []byte) bool {
	for i := 0; i+2 < len(p); i++ {
		if p[i] == '%' && p[i+1] == '2' && (p[i+2]|0x20) == 'f' {
			return true
		}
	}
	return false
}

func unescapeToBuf(dst, src []byte) []byte {
	if len(dst) < len(src) {
		dst = make([]byte, len(src))
	}
	n := decodePercent(dst, src)
	return dst[:n]
}

func isCanonicalPctPath(p []byte) bool {
	if len(p) == 0 || p[0] != '/' {
		return false
	}
	return isCanonicalPctSubpath(p[1:])
}

func isCanonicalPctSubpath(rest []byte) bool {
	if len(rest) == 0 {
		return true
	}
	for i := 0; ; {
		if rest[i] == '/' {
			return false
		}
		slash := bytes.IndexByte(rest[i:], '/')
		var seg []byte
		if slash < 0 {
			seg = rest[i:]
		} else {
			seg = rest[i : i+slash]
		}
		if dotSegmentKind(seg) != 0 {
			return false
		}
		if slash < 0 {
			return true
		}
		i += slash + 1
		if i == len(rest) {
			return true
		}
	}
}

// replaceEscapedDots rewrites any complete path segment that percent-decodes
// to "." or ".." (RFC 3986 §2.3 / §6.2.2.2) into literal "." or "..", while
// preserving all other segments (including %2F) verbatim for cleanMuxPath.
func replaceEscapedDots(p string) string {
	if p == "" {
		return p
	}
	var sb strings.Builder
	sb.Grow(len(p))
	i := 0
	if p[0] == '/' {
		sb.WriteByte('/')
		i = 1
	}
	for i < len(p) {
		slash := strings.IndexByte(p[i:], '/')
		var seg string
		if slash < 0 {
			seg = p[i:]
			i = len(p)
		} else {
			seg = p[i : i+slash]
			i += slash + 1
		}
		switch dotSegmentKind(s2b(seg)) {
		case 1:
			sb.WriteByte('.')
		case 2:
			sb.WriteString("..")
		default:
			sb.WriteString(seg)
		}
		if slash >= 0 {
			sb.WriteByte('/')
		}
	}
	return sb.String()
}

// cleanMuxPath returns the canonical path for p, preserving a trailing slash
// (matching net/http.ServeMux's cleanPath).
func cleanMuxPath(p string) string {
	if p == "" {
		return "/"
	}
	if p[0] != '/' {
		p = "/" + p
	}
	np := path.Clean(p)
	if p[len(p)-1] == '/' && np != "/" {
		if len(p) == len(np)+1 && strings.HasPrefix(p, np) {
			return p
		}
		return np + "/"
	}
	return np
}

// ---------------------------------------------------------------------------
// Pattern parsing and Go 1.22 precedence / conflict rules
// ---------------------------------------------------------------------------

type segKind uint8

const (
	segLiteral segKind = iota
	segWild            // {name}
	segMulti           // {name...} or trailing "/" subtree (name == "")
)

type muxSegment struct {
	kind segKind
	val  string // literal text or wildcard name ("" for unnamed subtree or {$})
}

type muxPattern struct {
	raw        string
	method     string // "" matches any method
	segments   []muxSegment
	paramNames []string // wildcard names in segment order (for binding)
	exactEnd   bool     // true when pattern ended with "/{$}"
	asterisk   bool     // true for "OPTIONS *"
	isStatic   bool     // true when all segments are literal (or exactEnd static)
	staticPath string   // exact path key for L1 static table when isStatic
}

type muxRoute struct {
	pat     muxPattern
	handler Handler
}

func parseMuxPattern(raw string) (muxPattern, error) {
	if raw == "" {
		return muxPattern{}, fmt.Errorf("empty pattern")
	}
	var method, rest string
	if i := strings.IndexAny(raw, " \t"); i >= 0 {
		method = raw[:i]
		rest = strings.TrimLeft(raw[i:], " \t")
		if !validTokenStr(method) {
			return muxPattern{}, fmt.Errorf("invalid method %q", method)
		}
	} else {
		rest = raw
	}
	if rest == "*" {
		if method != MethodOptions {
			return muxPattern{}, fmt.Errorf("asterisk pattern %q requires OPTIONS method", raw)
		}
		return muxPattern{
			raw:      raw,
			method:   MethodOptions,
			asterisk: true,
		}, nil
	}
	if len(rest) == 0 || rest[0] != '/' {
		return muxPattern{}, fmt.Errorf("pattern path must start with '/'")
	}
	if !validMuxPatternPath(rest) {
		return muxPattern{}, fmt.Errorf("invalid characters in path %q", rest)
	}

	pat := muxPattern{
		raw:    raw,
		method: method,
	}

	seen := make(map[string]struct{})
	s := rest[1:] // skip leading '/'
	isStatic := true
	hasPctLiteral := false
	for {
		var seg string
		var hasMore bool
		if slash := strings.IndexByte(s, '/'); slash >= 0 {
			seg = s[:slash]
			s = s[slash+1:]
			hasMore = true
		} else {
			seg = s
			hasMore = false
		}

		if seg == "" {
			if hasMore {
				return muxPattern{}, fmt.Errorf("empty path segment in %q", rest)
			}
			// Trailing slash (including root "/"): unnamed subtree catch-all.
			pat.segments = append(pat.segments, muxSegment{kind: segMulti})
			isStatic = false
			break
		}

		if strings.IndexByte(seg, '{') >= 0 || strings.IndexByte(seg, '}') >= 0 {
			if len(seg) < 3 || seg[0] != '{' || seg[len(seg)-1] != '}' {
				return muxPattern{}, fmt.Errorf("malformed wildcard segment %q", seg)
			}
			inner := seg[1 : len(seg)-1]
			if strings.IndexAny(inner, "{}") >= 0 {
				return muxPattern{}, fmt.Errorf("malformed wildcard segment %q", seg)
			}
			if inner == "$" {
				if hasMore {
					return muxPattern{}, fmt.Errorf("{$} must be at the end of pattern")
				}
				pat.exactEnd = true
				break
			}
			if name, isMulti := strings.CutSuffix(inner, "..."); isMulti {
				if hasMore {
					return muxPattern{}, fmt.Errorf("catch-all wildcard %q must be at the end of pattern", seg)
				}
				if !validWildcardName(name) {
					return muxPattern{}, fmt.Errorf("invalid wildcard name %q", name)
				}
				if _, dup := seen[name]; dup {
					return muxPattern{}, fmt.Errorf("duplicate wildcard name %q", name)
				}
				seen[name] = struct{}{}
				pat.segments = append(pat.segments, muxSegment{kind: segMulti, val: name})
				pat.paramNames = append(pat.paramNames, name)
				isStatic = false
				break
			}
			if !validWildcardName(inner) {
				return muxPattern{}, fmt.Errorf("invalid wildcard name %q", inner)
			}
			if _, dup := seen[inner]; dup {
				return muxPattern{}, fmt.Errorf("duplicate wildcard name %q", inner)
			}
			seen[inner] = struct{}{}
			pat.segments = append(pat.segments, muxSegment{kind: segWild, val: inner})
			pat.paramNames = append(pat.paramNames, inner)
			isStatic = false
		} else {
			rawSeg := seg
			if strings.IndexByte(seg, '%') >= 0 {
				hasPctLiteral = true
				if !validPctTriplets(s2b(seg)) {
					return muxPattern{}, fmt.Errorf("invalid percent-encoding in segment %q of %q", rawSeg, rest)
				}
				buf := make([]byte, len(seg))
				seg = string(buf[:decodePercent(buf, s2b(seg))])
				if strings.IndexByte(seg, '/') >= 0 {
					// Keep 1-segment "%2f" routes in the segment trie so they
					// never collide with multi-segment paths in tbl.static.
					isStatic = false
				}
			}
			if seg == "." || seg == ".." {
				return muxPattern{}, fmt.Errorf("non-canonical path segment %q in %q", rawSeg, rest)
			}
			pat.segments = append(pat.segments, muxSegment{kind: segLiteral, val: seg})
		}

		if !hasMore {
			break
		}
	}

	if isStatic {
		pat.isStatic = true
		if !hasPctLiteral {
			if pat.exactEnd {
				// "/{$}" -> "/", "/dir/{$}" -> "/dir/"
				pat.staticPath = strings.TrimSuffix(rest, "{$}")
			} else {
				pat.staticPath = rest
			}
		} else {
			var sb strings.Builder
			sb.Grow(len(rest))
			if len(pat.segments) == 0 {
				sb.WriteByte('/')
			} else {
				for _, seg := range pat.segments {
					sb.WriteByte('/')
					sb.WriteString(seg.val)
				}
				if pat.exactEnd {
					sb.WriteByte('/')
				}
			}
			pat.staticPath = sb.String()
		}
	}
	return pat, nil
}

// validMuxPatternPath reports whether s is a valid ServeMux pattern path:
// valid UTF-8 with no ASCII control characters, spaces, DEL, or unescaped
// '?' / '#' (literal '?' or '#' in a path segment must be written "%3F"/"%23").
func validMuxPatternPath(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c == 0x7f || c == '?' || c == '#' {
			return false
		}
	}
	return true
}

func validWildcardName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

// patternRel describes the subset relationship between two patterns.
type patternRel uint8

const (
	relEqual patternRel = iota
	relMoreSpecific
	relMoreGeneral
	relDisjoint
	relConflicts
)

func combineRel(a, b patternRel) patternRel {
	if a == relDisjoint || b == relDisjoint {
		return relDisjoint
	}
	if a == relConflicts || b == relConflicts {
		return relConflicts
	}
	if a == relEqual {
		return b
	}
	if b == relEqual {
		return a
	}
	if a == b {
		return a
	}
	return relConflicts
}

func compareMuxPatterns(p1, p2 *muxPattern) patternRel {
	mRel := compareMethods(p1.method, p2.method)
	if mRel == relDisjoint {
		return relDisjoint
	}
	pRel := comparePaths(p1, p2)
	return combineRel(mRel, pRel)
}

func compareMethods(m1, m2 string) patternRel {
	if m1 == m2 {
		return relEqual
	}
	if m1 == "" {
		return relMoreGeneral
	}
	if m2 == "" {
		return relMoreSpecific
	}
	if m1 == MethodGet && m2 == MethodHead {
		return relMoreGeneral
	}
	if m1 == MethodHead && m2 == MethodGet {
		return relMoreSpecific
	}
	return relDisjoint
}

// comparePaths computes the exact set relationship between paths matched by p1
// and p2. Both patterns are compared segment-by-segment using exact match-set
// semantics (including trailing-slash subtrees, {name...}, and {$}).
func comparePaths(p1, p2 *muxPattern) patternRel {
	if p1.asterisk != p2.asterisk {
		return relDisjoint
	}
	if p1.asterisk {
		return relEqual
	}
	s1 := p1.segments
	s2 := p2.segments
	// Normalize exactEnd ("/dir/{$}") by treating its trailing empty literal
	// explicitly so "/dir/{$}" (matches "/dir/") is distinguished from "/dir"
	// (matches "/dir") and ordered more specific than "/dir/" (subtree).
	if p1.exactEnd {
		s1 = append(slices.Clone(s1), muxSegment{kind: segLiteral, val: ""})
	}
	if p2.exactEnd {
		s2 = append(slices.Clone(s2), muxSegment{kind: segLiteral, val: ""})
	}

	rel := relEqual
	i := 0
	for i < len(s1) && i < len(s2) {
		a, b := s1[i], s2[i]
		if a.kind == segMulti && b.kind == segMulti {
			return rel
		}
		if a.kind == segMulti {
			// p1 matches any suffix from i onward (including empty/multi-segment);
			// p2 constrains segment i (and possibly further segments).
			return combineRel(rel, relMoreGeneral)
		}
		if b.kind == segMulti {
			return combineRel(rel, relMoreSpecific)
		}
		segRel := compareSingleSegments(a, b)
		if segRel == relDisjoint {
			return relDisjoint
		}
		rel = combineRel(rel, segRel)
		i++
	}
	if i == len(s1) && i == len(s2) {
		return rel
	}
	// One pattern ended without a multi-segment wildcard while the other has
	// more segments. Since a multi-segment wildcard only matches at or after a
	// trailing slash (e.g., "/a/" matches "/a/..." but NOT "/a"), different
	// segment counts are disjoint unless the extra trailing segment is segMulti
	// preceded by matching segments — which still requires a trailing slash
	// that the shorter non-exactEnd pattern does not have.
	return relDisjoint
}

func compareSingleSegments(a, b muxSegment) patternRel {
	if a.kind == segWild && b.kind == segWild {
		return relEqual
	}
	if a.kind == segWild {
		// {x} requires a non-empty segment, so it does NOT match empty "" from {$}.
		if b.val == "" {
			return relDisjoint
		}
		return relMoreGeneral
	}
	if b.kind == segWild {
		if a.val == "" {
			return relDisjoint
		}
		return relMoreSpecific
	}
	if a.val == b.val {
		return relEqual
	}
	return relDisjoint
}

// ---------------------------------------------------------------------------
// Immutable routing table & segment trie
// ---------------------------------------------------------------------------

const (
	slotGet = iota
	slotHead
	slotPost
	slotPut
	slotPatch
	slotDelete
	slotOptions
	slotAny
	numMethodSlots
	slotOther = -1
)

func methodSlot(m string) int {
	switch m {
	case MethodGet:
		return slotGet
	case MethodHead:
		return slotHead
	case MethodPost:
		return slotPost
	case MethodPut:
		return slotPut
	case MethodPatch:
		return slotPatch
	case MethodDelete:
		return slotDelete
	case MethodOptions:
		return slotOptions
	default:
		return slotOther
	}
}

type muxLeaf struct {
	handler    Handler
	paramNames []string
}

type extraMethodLeaf struct {
	method string
	leaf   *muxLeaf
}

// muxDispatch holds handlers for one path endpoint, indexed by common HTTP
// methods in a fixed array for zero-hash O(1) lookup.
type muxDispatch struct {
	slots  [numMethodSlots]*muxLeaf
	extra  []extraMethodLeaf
	allow  string // precomputed RFC 9110 Allow header for 405 responses
	hasAny bool
}

func (d *muxDispatch) add(method string, leaf *muxLeaf) {
	if method == "" {
		d.slots[slotAny] = leaf
		d.hasAny = true
		return
	}
	if s := methodSlot(method); s >= 0 {
		d.slots[s] = leaf
		return
	}
	d.extra = append(d.extra, extraMethodLeaf{method: method, leaf: leaf})
}

func (d *muxDispatch) finalize() {
	if d.slots[slotHead] == nil && d.slots[slotGet] != nil {
		d.slots[slotHead] = d.slots[slotGet]
	}
	if d.hasAny {
		d.allow = ""
		return
	}
	var methods []string
	if d.slots[slotGet] != nil {
		methods = append(methods, MethodGet)
	}
	if d.slots[slotHead] != nil {
		methods = append(methods, MethodHead)
	}
	if d.slots[slotPost] != nil {
		methods = append(methods, MethodPost)
	}
	if d.slots[slotPut] != nil {
		methods = append(methods, MethodPut)
	}
	if d.slots[slotPatch] != nil {
		methods = append(methods, MethodPatch)
	}
	if d.slots[slotDelete] != nil {
		methods = append(methods, MethodDelete)
	}
	if d.slots[slotOptions] != nil {
		methods = append(methods, MethodOptions)
	}
	for _, e := range d.extra {
		methods = append(methods, e.method)
	}
	slices.Sort(methods)
	d.allow = strings.Join(methods, ", ")
}

func (d *muxDispatch) lookup(method string, slot int) *muxLeaf {
	if slot >= 0 {
		if leaf := d.slots[slot]; leaf != nil {
			return leaf
		}
	} else {
		for i := range d.extra {
			if d.extra[i].method == method {
				return d.extra[i].leaf
			}
		}
	}
	return d.slots[slotAny]
}

func (d *muxDispatch) collectMethods(dst []string) []string {
	if d.slots[slotGet] != nil {
		dst = append(dst, MethodGet)
	}
	if d.slots[slotHead] != nil {
		dst = append(dst, MethodHead)
	}
	if d.slots[slotPost] != nil {
		dst = append(dst, MethodPost)
	}
	if d.slots[slotPut] != nil {
		dst = append(dst, MethodPut)
	}
	if d.slots[slotPatch] != nil {
		dst = append(dst, MethodPatch)
	}
	if d.slots[slotDelete] != nil {
		dst = append(dst, MethodDelete)
	}
	if d.slots[slotOptions] != nil {
		dst = append(dst, MethodOptions)
	}
	for _, e := range d.extra {
		dst = append(dst, e.method)
	}
	return dst
}

type muxChild struct {
	seg  string
	node *muxNode
}

type muxNode struct {
	// Small child sets use a linear slice (faster than a map for <= 8 entries);
	// larger fan-out nodes also populate childMap for O(1) segment lookup.
	children    []muxChild
	childMap    map[string]*muxNode
	childMaxLen int          // max len(seg) across literal children of this node
	param       *muxNode     // single-segment wildcard child "{name}"
	exact       *muxDispatch // exact match at this node (no trailing slash)
	exactEnd    *muxDispatch // exact match at this node WITH trailing slash ("/{$}")
	multi       *muxDispatch // catch-all "{name...}" or trailing "/" subtree
}

type muxTable struct {
	static          map[string]*muxDispatch
	staticLenMask   uint64 // bit min(len(path), 63) set for each static route
	staticMaxLen    int    // max len(staticPath) across static routes
	asterisk        *muxLeaf
	root            muxNode
	hasDynamic      bool
	hasSubtree      bool
	staticHasPctKey bool // true when any static route's unescaped path contains '%'
}

func compileMuxTable(routes []muxRoute) *muxTable {
	tbl := &muxTable{
		static: make(map[string]*muxDispatch),
	}
	for i := range routes {
		rt := &routes[i]
		leaf := &muxLeaf{
			handler:    rt.handler,
			paramNames: rt.pat.paramNames,
		}
		if rt.pat.asterisk {
			tbl.asterisk = leaf
			continue
		}
		if rt.pat.isStatic {
			d := tbl.static[rt.pat.staticPath]
			if d == nil {
				d = &muxDispatch{}
				tbl.static[rt.pat.staticPath] = d
			}
			d.add(rt.pat.method, leaf)
			tbl.staticLenMask |= uint64(1) << min(len(rt.pat.staticPath), 63)
			if len(rt.pat.staticPath) > tbl.staticMaxLen {
				tbl.staticMaxLen = len(rt.pat.staticPath)
			}
			if strings.IndexByte(rt.pat.staticPath, '%') >= 0 {
				tbl.staticHasPctKey = true
			}
			continue
		}
		tbl.hasDynamic = true
		if n := len(rt.pat.segments); n > 0 && rt.pat.segments[n-1].kind == segMulti {
			tbl.hasSubtree = true
		}
		tbl.root.insert(&rt.pat, leaf)
	}
	// Static routes live exclusively in L1 (tbl.static): ServeHTTP checks L1
	// first and passes any method-mismatch staticHit to allowedMethods for 405.
	for _, d := range tbl.static {
		d.finalize()
	}
	if tbl.hasDynamic {
		tbl.root.finalize()
	}
	return tbl
}

func (n *muxNode) insert(pat *muxPattern, leaf *muxLeaf) {
	cur := n
	for _, seg := range pat.segments {
		switch seg.kind {
		case segLiteral:
			cur = cur.ensureLiteralChild(seg.val)
		case segWild:
			if cur.param == nil {
				cur.param = &muxNode{}
			}
			cur = cur.param
		case segMulti:
			if cur.multi == nil {
				cur.multi = &muxDispatch{}
			}
			cur.multi.add(pat.method, leaf)
			return
		}
	}
	if pat.exactEnd {
		if cur.exactEnd == nil {
			cur.exactEnd = &muxDispatch{}
		}
		cur.exactEnd.add(pat.method, leaf)
		return
	}
	if cur.exact == nil {
		cur.exact = &muxDispatch{}
	}
	cur.exact.add(pat.method, leaf)
}

func (n *muxNode) ensureLiteralChild(seg string) *muxNode {
	for i := range n.children {
		if n.children[i].seg == seg {
			return n.children[i].node
		}
	}
	child := &muxNode{}
	n.children = append(n.children, muxChild{seg: seg, node: child})
	return child
}

func (n *muxNode) finalize() {
	for i := range n.children {
		if len(n.children[i].seg) > n.childMaxLen {
			n.childMaxLen = len(n.children[i].seg)
		}
	}
	if len(n.children) > 8 {
		n.childMap = make(map[string]*muxNode, len(n.children))
		for i := range n.children {
			n.childMap[n.children[i].seg] = n.children[i].node
		}
	}
	if n.exact != nil {
		n.exact.finalize()
	}
	if n.exactEnd != nil {
		n.exactEnd.finalize()
	}
	if n.multi != nil {
		n.multi.finalize()
	}
	for i := range n.children {
		n.children[i].node.finalize()
	}
	if n.param != nil {
		n.param.finalize()
	}
}

func (n *muxNode) findChild(seg []byte) *muxNode {
	if len(seg) == 0 || len(seg) > n.childMaxLen {
		return nil
	}
	if n.childMap != nil {
		return n.childMap[string(seg)]
	}
	c0 := seg[0]
	for i := range n.children {
		s := n.children[i].seg
		if len(s) == len(seg) && s[0] == c0 && b2s(seg) == s {
			return n.children[i].node
		}
	}
	return nil
}

// findChildPct looks up a literal child when seg may contain '%'-escapes,
// skipping allocation and percent-decoding whenever the decoded segment's
// minimum possible length ((len(seg)+2)/3) already exceeds n.childMaxLen.
func (n *muxNode) findChildPct(seg []byte, segHasPct bool) *muxNode {
	if len(n.children) == 0 || len(seg) == 0 {
		return nil
	}
	if !segHasPct {
		return n.findChild(seg)
	}
	if (len(seg)+2)/3 > n.childMaxLen {
		return nil
	}
	var sbuf [128]byte
	return n.findChild(unescapeToBuf(sbuf[:], seg))
}

// hasExactMatch reports whether canonical non-trailing-slash path p has an
// exact match (static or dynamic, not an inexact ancestor catch-all) for
// (method, slot), without binding parameters.
func (tbl *muxTable) hasExactMatch(p []byte, method string, slot int) bool {
	return tbl.hasExactMatchFor(p, method, slot, false)
}

func (tbl *muxTable) hasExactMatchFor(p []byte, method string, slot int, pct bool) bool {
	if !pct {
		if d := tbl.static[string(p)]; d != nil && d.lookup(method, slot) != nil {
			return true
		}
	} else if tbl.staticLenMask != 0 && (len(p)+2)/3 <= tbl.staticMaxLen && !containsEscapedSlash(p) {
		var sbuf [128]byte
		unesc := unescapeToBuf(sbuf[:], p)
		if d := tbl.static[string(unesc)]; d != nil && d.lookup(method, slot) != nil {
			return true
		}
	}
	return tbl.root.hasExactRestFor(p[1:], method, slot, pct)
}

func (n *muxNode) hasExactRestFor(rest []byte, method string, slot int, pct bool) bool {
	slash := bytes.IndexByte(rest, '/')
	var seg, next []byte
	hasMore := slash >= 0
	if hasMore {
		seg = rest[:slash]
		next = rest[slash+1:]
	} else {
		seg = rest
	}
	var child *muxNode
	if pct {
		child = n.findChildPct(seg, bytes.IndexByte(seg, '%') >= 0)
	} else {
		child = n.findChild(seg)
	}
	if child != nil {
		if hasMore {
			if child.hasExactRestFor(next, method, slot, pct) {
				return true
			}
		} else if child.exact != nil && child.exact.lookup(method, slot) != nil {
			return true
		}
	}
	if n.param != nil && len(seg) > 0 && !isMuxDotSegment(seg, pct) {
		if hasMore {
			if n.param.hasExactRestFor(next, method, slot, pct) {
				return true
			}
		} else if n.param.exact != nil && n.param.exact.lookup(method, slot) != nil {
			return true
		}
	}
	return false
}

// matchRest walks the segment trie from the byte after the leading '/' of
// rawPath with Go 1.22 precedence: literal child > single-segment wildcard >
// multi-segment subtree/catch-all. It reports exact=false only when the match
// came from an ancestor multi-segment catch-all with non-empty remaining path
// (so ServeHTTP can prefer a trailing-slash subtree redirect). Interior nodes
// with no wildcard/multi branch advance iteratively without recursion, and
// matched parameter slices are recorded directly into r.params (cleared on
// backtrack).
func (n *muxNode) matchRest(r *Request, rest []byte, method string, slot int) (*muxLeaf, bool) {
	for {
		if len(rest) == 0 {
			// Reached a trailing slash (e.g. "/" or "/dir/").
			if n.exactEnd != nil {
				if leaf := n.exactEnd.lookup(method, slot); leaf != nil {
					return leaf, true
				}
			}
			if n.multi != nil {
				if leaf := n.multi.lookup(method, slot); leaf != nil {
					if len(leaf.paramNames) > r.paramCount() {
						r.addPathParam("", rest)
					}
					return leaf, true
				}
			}
			return nil, false
		}

		slash := bytes.IndexByte(rest, '/')
		var seg, next []byte
		hasMore := slash >= 0
		if hasMore {
			seg = rest[:slash]
			next = rest[slash+1:]
		} else {
			seg = rest
		}

		// Fast iterative descent when this node has only literal children (no
		// backtracking needed).
		if n.param == nil && n.multi == nil {
			child := n.findChild(seg)
			if child == nil {
				return nil, false
			}
			if !hasMore {
				if child.exact != nil {
					if leaf := child.exact.lookup(method, slot); leaf != nil {
						return leaf, true
					}
				}
				return nil, false
			}
			n = child
			rest = next
			continue
		}

		// 1. Literal child (highest precedence).
		if child := n.findChild(seg); child != nil {
			if hasMore {
				if leaf, exact := child.matchRest(r, next, method, slot); leaf != nil {
					return leaf, exact
				}
			} else if child.exact != nil {
				if leaf := child.exact.lookup(method, slot); leaf != nil {
					return leaf, true
				}
			}
		}

		// 2. Single-segment wildcard "{name}" (matches any non-empty canonical segment).
		if n.param != nil && len(seg) > 0 && !isDotSegment(seg) {
			savedN := r.nparams
			savedExtra := len(r.extraParams)
			r.addPathParam("", seg)
			if hasMore {
				if leaf, exact := n.param.matchRest(r, next, method, slot); leaf != nil {
					return leaf, exact
				}
			} else if n.param.exact != nil {
				if leaf := n.param.exact.lookup(method, slot); leaf != nil {
					return leaf, true
				}
			}
			r.rollbackPathParams(savedN, savedExtra, 0)
		}

		// 3. Catch-all "{name...}" or trailing "/" subtree (lowest precedence).
		// Because len(rest) > 0, this is an inexact ancestor match and must
		// verify the remaining tail is canonical before claiming a hit. If this
		// node has no literal or wildcard children, no deeper subtree can exist
		// under it (Go 1.22 conflict rules forbid cross-shadowing), so report
		// exact=true to skip canRedirectSlash.
		if n.multi != nil && isCanonicalSubpath(rest) {
			if leaf := n.multi.lookup(method, slot); leaf != nil {
				if len(leaf.paramNames) > r.paramCount() {
					r.addPathParam("", rest)
				}
				return leaf, len(n.children) == 0 && n.param == nil
			}
		}
		return nil, false
	}
}

// matchRestPct is matchRest for paths containing '%'-escapes: each literal
// segment is unescaped onto a stack buffer for trie lookup, and matched
// wildcard/catch-all parameters are unescaped into Request.unescapeToScratch.
func (n *muxNode) matchRestPct(r *Request, rest []byte, method string, slot int) (*muxLeaf, bool) {
	for {
		if len(rest) == 0 {
			if n.exactEnd != nil {
				if leaf := n.exactEnd.lookup(method, slot); leaf != nil {
					return leaf, true
				}
			}
			if n.multi != nil {
				if leaf := n.multi.lookup(method, slot); leaf != nil {
					if len(leaf.paramNames) > r.paramCount() {
						r.addPathParam("", rest)
					}
					return leaf, true
				}
			}
			return nil, false
		}

		slash := bytes.IndexByte(rest, '/')
		var seg, next []byte
		hasMore := slash >= 0
		if hasMore {
			seg = rest[:slash]
			next = rest[slash+1:]
		} else {
			seg = rest
		}

		segHasPct := bytes.IndexByte(seg, '%') >= 0

		if n.param == nil && n.multi == nil {
			child := n.findChildPct(seg, segHasPct)
			if child == nil {
				return nil, false
			}
			if !hasMore {
				if child.exact != nil {
					if leaf := child.exact.lookup(method, slot); leaf != nil {
						return leaf, true
					}
				}
				return nil, false
			}
			n = child
			rest = next
			continue
		}

		if child := n.findChildPct(seg, segHasPct); child != nil {
			if hasMore {
				if leaf, exact := child.matchRestPct(r, next, method, slot); leaf != nil {
					return leaf, exact
				}
			} else if child.exact != nil {
				if leaf := child.exact.lookup(method, slot); leaf != nil {
					return leaf, true
				}
			}
		}

		if n.param != nil && len(seg) > 0 && dotSegmentKind(seg) == 0 {
			savedN := r.nparams
			savedExtra := len(r.extraParams)
			savedUnesc := r.unescUsed
			val := seg
			if segHasPct {
				val = r.unescapeToScratch(seg)
			}
			r.addPathParam("", val)
			if hasMore {
				if leaf, exact := n.param.matchRestPct(r, next, method, slot); leaf != nil {
					return leaf, exact
				}
			} else if n.param.exact != nil {
				if leaf := n.param.exact.lookup(method, slot); leaf != nil {
					return leaf, true
				}
			}
			r.rollbackPathParams(savedN, savedExtra, savedUnesc)
		}

		if n.multi != nil && isCanonicalPctSubpath(rest) {
			if leaf := n.multi.lookup(method, slot); leaf != nil {
				if len(leaf.paramNames) > r.paramCount() {
					val := rest
					if bytes.IndexByte(rest, '%') >= 0 {
						val = r.unescapeToScratch(rest)
					}
					r.addPathParam("", val)
				}
				return leaf, len(n.children) == 0 && n.param == nil
			}
		}
		return nil, false
	}
}

// canRedirectSlash reports whether appending '/' to rawPath (which does not end
// with '/') matches a subtree or catch-all route for method at that exact node.
func (n *muxNode) canRedirectSlash(rawPath []byte, method string, slot int) bool {
	return n.canRedirectSlashFor(rawPath, method, slot, false)
}

func (n *muxNode) canRedirectSlashFor(rawPath []byte, method string, slot int, pct bool) bool {
	if len(rawPath) == 0 || rawPath[0] != '/' {
		return false
	}
	return n.canRedirectSlashRest(rawPath[1:], method, slot, pct)
}

func (n *muxNode) canRedirectSlashRest(rest []byte, method string, slot int, pct bool) bool {
	if len(rest) == 0 {
		return n.multi != nil && n.multi.lookup(method, slot) != nil
	}
	slash := bytes.IndexByte(rest, '/')
	var seg, next []byte
	if slash >= 0 {
		seg = rest[:slash]
		next = rest[slash+1:]
	} else {
		seg = rest
	}
	var child *muxNode
	if pct {
		child = n.findChildPct(seg, bytes.IndexByte(seg, '%') >= 0)
	} else {
		child = n.findChild(seg)
	}
	if child != nil {
		if child.canRedirectSlashRest(next, method, slot, pct) {
			return true
		}
	}
	if n.param != nil && len(seg) > 0 && !isMuxDotSegment(seg, pct) {
		if n.param.canRedirectSlashRest(next, method, slot, pct) {
			return true
		}
	}
	return false
}

// allowedMethods collects all methods registered across patterns that match
// rawPath (for 405 Allow headers).
func (tbl *muxTable) allowedMethods(rawPath []byte, staticHit *muxDispatch) string {
	return tbl.allowedMethodsFor(rawPath, staticHit, false)
}

func (tbl *muxTable) allowedMethodsFor(rawPath []byte, staticHit *muxDispatch, pct bool) string {
	var buf [8]string
	methods := buf[:0]
	if staticHit != nil {
		methods = staticHit.collectMethods(methods)
	}
	if tbl.hasDynamic && len(rawPath) > 0 && rawPath[0] == '/' {
		methods = tbl.root.collectAllowedRest(rawPath[1:], methods, pct)
	}
	if len(methods) == 0 {
		return ""
	}
	slices.Sort(methods)
	methods = slices.Compact(methods)
	return strings.Join(methods, ", ")
}

func (n *muxNode) collectAllowedRest(rest []byte, dst []string, pct bool) []string {
	if len(rest) == 0 {
		if n.exactEnd != nil {
			dst = n.exactEnd.collectMethods(dst)
		}
		if n.multi != nil {
			dst = n.multi.collectMethods(dst)
		}
		return dst
	}
	slash := bytes.IndexByte(rest, '/')
	var seg, next []byte
	hasMore := slash >= 0
	if hasMore {
		seg = rest[:slash]
		next = rest[slash+1:]
	} else {
		seg = rest
	}
	var child *muxNode
	if pct {
		child = n.findChildPct(seg, bytes.IndexByte(seg, '%') >= 0)
	} else {
		child = n.findChild(seg)
	}
	if child != nil {
		if hasMore {
			dst = child.collectAllowedRest(next, dst, pct)
		} else if child.exact != nil {
			dst = child.exact.collectMethods(dst)
		}
	}
	if n.param != nil && len(seg) > 0 && !isMuxDotSegment(seg, pct) {
		if hasMore {
			dst = n.param.collectAllowedRest(next, dst, pct)
		} else if n.param.exact != nil {
			dst = n.param.exact.collectMethods(dst)
		}
	}
	if n.multi != nil && isMuxCanonicalSubpath(rest, pct) {
		dst = n.multi.collectMethods(dst)
	}
	return dst
}
