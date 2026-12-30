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
	"html"
	"net/http"
	"net/url"
	"path"
	"strings"
)

// StripPrefix returns a Handler that serves HTTP requests by removing the
// given prefix from r.URI.Path without allocating and invoking h. Requests
// whose path does not start with prefix are answered 404 Not Found.
//
// The original r.URI.Path is restored when h returns. StripPrefix panics if
// h is nil.
func StripPrefix(prefix string, h Handler) Handler {
	if h == nil {
		panic("uhttp: nil handler")
	}
	if prefix == "" {
		return h
	}
	prefixBytes := []byte(prefix)
	return HandlerFunc(func(w ResponseWriter, r *Request) {
		if !bytes.HasPrefix(r.URI.Path, prefixBytes) {
			errorReply(w, "", "404 page not found\n", StatusNotFound)
			return
		}
		orig := r.URI.Path
		r.URI.Path = orig[len(prefixBytes):]
		defer func() {
			if IsDeferred(w) && OnDefer(w, func(completed bool) {
				// Restore orig on normal completion before outer middleware
				// (such as Logger) runs; on panic teardown (completed == false),
				// avoid mutating r while a spawned goroutine may still read it.
				if completed {
					r.URI.Path = orig
				}
			}) {
				return
			}
			r.URI.Path = orig
		}()
		h.ServeHTTP(w, r)
	})
}

// Error replies to the request with the specified plain-text error message and
// HTTP status code (matching net/http.Error). It does not otherwise end the
// request; the caller should ensure no further writes are done to w.
func Error(w ResponseWriter, msg string, code int) {
	errorReply(w, msg, "", code)
}

func errorReply(w ResponseWriter, msg, line string, code int) {
	h := w.Header()
	// Delete any prior Content-Length so it cannot mismatch the error body.
	h.Del("Content-Length")
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	if line != "" {
		_, _ = w.WriteString(line)
		return
	}
	_, _ = w.WriteString(msg)
	_, _ = w.WriteString("\n")
}

// Redirect replies to the request with a redirect to target, which may be a
// path relative to the request path (matching net/http.Redirect).
//
// The provided code should be in the 3xx range (e.g. StatusMovedPermanently,
// StatusFound, StatusSeeOther, StatusTemporaryRedirect, StatusPermanentRedirect).
// For GET requests without an existing Content-Type header, a short HTML body
// with an escaped link is written; other methods receive headers only.
func Redirect(w ResponseWriter, r *Request, target string, code int) {
	if u, err := url.Parse(target); err == nil && u.Scheme == "" && u.Host == "" {
		oldPath := ""
		if r != nil {
			oldPath = string(r.URI.Path)
		}
		if oldPath == "" {
			oldPath = "/"
		}
		if target == "" || target[0] != '/' {
			oldDir, _ := path.Split(oldPath)
			target = oldDir + target
		}
		var query string
		if i := strings.IndexByte(target, '?'); i >= 0 {
			target, query = target[:i], target[i:]
		}
		trailing := strings.HasSuffix(target, "/")
		target = path.Clean(target)
		if trailing && !strings.HasSuffix(target, "/") {
			target += "/"
		}
		target += query
	}
	writeRedirectResponse(w, r, target, code)
}

func writeRedirectResponse(w ResponseWriter, r *Request, target string, code int) {
	escaped := hexEscapeNonASCII(target)
	h := w.Header()
	hadCT := h.Get("Content-Type") != ""
	h.Set("Location", escaped)
	if !hadCT && r != nil && (r.Method == MethodGet || r.Method == MethodHead) {
		h.Set("Content-Type", "text/html; charset=utf-8")
	}
	w.WriteHeader(code)

	if !hadCT && r != nil && r.Method == MethodGet {
		label := statusText(code)
		if label == "" {
			label = "Redirect"
		}
		_, _ = w.WriteString(`<a href="`)
		_, _ = w.WriteString(html.EscapeString(target))
		_, _ = w.WriteString(`">`)
		_, _ = w.WriteString(label)
		_, _ = w.WriteString("</a>.\n\n")
	}
}

// SetCookie adds a Set-Cookie header to the provided ResponseWriter's headers
// (matching net/http.SetCookie). Invalid cookies are silently dropped.
func SetCookie(w ResponseWriter, cookie *http.Cookie) {
	if cookie == nil {
		return
	}
	if v := cookie.String(); v != "" {
		w.Header().Add("Set-Cookie", v)
	}
}

func hexEscapeNonASCII(s string) string {
	newLen := 0
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			newLen += 3
		} else {
			newLen++
		}
	}
	if newLen == len(s) {
		return s
	}
	const hex = "0123456789ABCDEF"
	b := make([]byte, 0, newLen)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 {
			b = append(b, '%', hex[c>>4], hex[c&0x0f])
		} else {
			b = append(b, c)
		}
	}
	return string(b)
}
