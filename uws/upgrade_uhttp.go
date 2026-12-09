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

package uws

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/urpc/uio/uhttp"
	"github.com/urpc/uio/uws/internal/handshake"
)

// UpgradeUHTTP completes a WebSocket upgrade directly from a uhttp handler,
// validating RFC 6455 headers, CheckOrigin, Authorize, and subprotocol/extension
// negotiation before calling w.Hijack(). Unlike [Server.UpgradeConn], it reads
// the post-middleware *uhttp.Request directly without re-parsing raw wire
// bytes, preserves middleware edits to r.Header, r.URI.Path, r.Context(), and
// r.TLS(), carries safe response headers already set on w.Header() into the
// 101 Switching Protocols reply, and answers failed upgrades through w so outer
// uhttp middleware observes the real HTTP error status.
//
// No Serve is required: the upgraded Conn is driven by uhttp's own event loops.
// Use [WithUpgradeUserdata] to hand request-derived state to Handler.OnOpen
// without calling Conn.Request() (which avoids allocating a net/http.Request
// whenever CheckOrigin and Authorize are unset).
//
// Note on memory retention: after Hijack, uhttp retires the request's head
// buffer to GC instead of recycling it, so strings read from r.Header or r.URI
// are never overwritten by later HTTP requests. However, retaining an uncloned
// header string on a long-lived WebSocket session pins the entire ~1 KiB head
// buffer for that connection's lifetime; services holding many concurrent
// connections should strings.Clone individual values (or call r.Clone) before
// storing them long-term.
func (s *Server) UpgradeUHTTP(w uhttp.ResponseWriter, r *uhttp.Request, opts ...UpgradeOption) (*Conn, error) {
	uopt := applyUpgradeOptions(opts)
	if w == nil || r == nil {
		if w != nil {
			writeUHTTPError(w, uhttp.StatusBadRequest, httpErrorInvalidUpgrade)
		}
		return nil, handshake.ErrBadRequest
	}
	s.closeMu.Lock()
	closed := s.closed
	config, err := s.resolveConfigLocked()
	s.closeMu.Unlock()
	if closed || config == nil {
		writeUHTTPError(w, uhttp.StatusInternalError, httpErrorServerNotServing)
		if err != nil {
			return nil, err
		}
		return nil, ErrClosed
	}

	parsed, err := handshake.ValidateServerHeaders(
		r.Method,
		r.ProtoMajor,
		r.ProtoMinor,
		r.ContentLength != 0 || r.Chunked,
		r.Header.All(),
	)
	if err != nil {
		config.stats.noteRejectedUpgrade()
		writeUHTTPError(w, uhttp.StatusBadRequest, httpErrorInvalidUpgrade)
		return nil, err
	}

	userdata := uopt.userdata
	if config.checkOrigin != nil || config.authorize != nil {
		httpReq := buildHTTPRequestFromUHTTP(r)
		if config.checkOrigin != nil && !config.checkOrigin(httpReq) {
			config.stats.noteRejectedUpgrade()
			writeUHTTPError(w, uhttp.StatusBadRequest, httpErrorInvalidUpgrade)
			return nil, handshake.ErrNotUpgrade
		}
		parsed.HTTP = httpReq
		if config.authorize != nil {
			authData, err := config.authorize(httpReq)
			if err != nil {
				config.stats.noteRejectedUpgrade()
				writeUHTTPRejection(w, &authorizeError{err})
				return nil, err
			}
			if authData != nil {
				userdata = authData
			}
		}
	}

	upgrade, err := prepareHTTPUpgrade(parsed, config)
	if err != nil {
		config.stats.noteRejectedUpgrade()
		writeUHTTPError(w, uhttp.StatusBadRequest, httpErrorInvalidUpgrade)
		return nil, err
	}
	upgrade.uhttpReq = r
	upgrade.extraHeaders = collectUHTTPExtraHeaders(w.Header())

	s.closeMu.Lock()
	closed = s.closed
	s.closeMu.Unlock()
	if closed {
		writeUHTTPError(w, uhttp.StatusInternalError, httpErrorServerNotServing)
		return nil, ErrClosed
	}

	raw, err := w.Hijack()
	if err != nil {
		if w.Status() == 0 {
			writeUHTTPError(w, uhttp.StatusInternalError, httpErrorCannotHijack)
		}
		return nil, err
	}
	if upgrade.request.HTTP != nil {
		populateHTTPRequest(raw, upgrade.request.HTTP)
	}
	return s.finishUpgradeConn(raw, config, upgrade, userdata)
}

func buildHTTPRequestFromUHTTP(r *uhttp.Request) *http.Request {
	hdr := make(http.Header, r.Header.Len())
	for name, val := range r.Header.All() {
		hdr.Add(string(name), string(val))
	}
	var host string
	if len(r.URI.Scheme) > 0 {
		// RFC 9112 §3.3: for absolute-form requests the target-URI authority
		// takes precedence over the Host header field.
		host = string(r.URI.Host)
	} else if h := hdr.Get("Host"); h != "" {
		host = h
	} else if len(r.URI.Host) > 0 {
		host = string(r.URI.Host)
	}
	// Match net/http.ReadRequest (used by ServeHTTP, UpgradeConn, and native
	// uws): expose Host on req.Host and remove it from req.Header.
	delete(hdr, "Host")

	rawPath := string(r.URI.Path)
	if rawPath == "" {
		rawPath = "/"
	}
	rawQuery := string(r.URI.RawQuery)
	parsedURL := &url.URL{
		Path:     rawPath,
		RawQuery: rawQuery,
	}
	if strings.IndexByte(rawPath, '%') >= 0 {
		if decoded, err := url.PathUnescape(rawPath); err == nil {
			parsedURL.Path = decoded
			if parsedURL.EscapedPath() != rawPath {
				parsedURL.RawPath = rawPath
			}
		}
	}
	if len(r.URI.Scheme) > 0 {
		parsedURL.Scheme = string(r.URI.Scheme)
		parsedURL.Host = string(r.URI.Host)
	}

	rawTarget := rawPath
	if len(r.URI.Scheme) > 0 {
		if rawTarget != "" && rawTarget[0] != '/' {
			rawTarget = "/" + rawTarget
		}
		rawTarget = parsedURL.Scheme + "://" + parsedURL.Host + rawTarget
	}
	if rawQuery != "" {
		rawTarget += "?" + rawQuery
	}

	req := &http.Request{
		Method:        strings.Clone(r.Method),
		URL:           parsedURL,
		Proto:         "HTTP/1.1",
		ProtoMajor:    r.ProtoMajor,
		ProtoMinor:    r.ProtoMinor,
		Header:        hdr,
		Body:          http.NoBody,
		ContentLength: r.ContentLength,
		Host:          host,
		RequestURI:    rawTarget,
		TLS:           r.TLS(),
	}
	if r.RemoteAddr.IsValid() {
		req.RemoteAddr = r.RemoteAddr.String()
	}
	if ctx := r.Context(); ctx != nil {
		req = req.WithContext(ctx)
	}
	return req
}

func collectUHTTPExtraHeaders(h *uhttp.Header) [][2]string {
	if h == nil || h.Len() == 0 {
		return nil
	}
	var extra [][2]string
	for nameBytes, valBytes := range h.All() {
		name := string(nameBytes)
		if isUpgradeManagedHeader(name) {
			continue
		}
		val := string(valBytes)
		if !handshake.ValidHeaderField(name, val) {
			continue
		}
		extra = append(extra, [2]string{name, val})
	}
	return extra
}

func isUpgradeManagedHeader(name string) bool {
	switch len(name) {
	case 7:
		return strings.EqualFold(name, "Upgrade")
	case 10:
		return strings.EqualFold(name, "Connection")
	case 14:
		return strings.EqualFold(name, "Content-Length")
	case 17:
		return strings.EqualFold(name, "Transfer-Encoding")
	case 20:
		return strings.EqualFold(name, "Sec-WebSocket-Accept")
	case 22:
		return strings.EqualFold(name, "Sec-WebSocket-Protocol")
	case 24:
		return strings.EqualFold(name, "Sec-WebSocket-Extensions")
	}
	return false
}

func writeUHTTPError(w uhttp.ResponseWriter, status int, message string) {
	if w.Status() != 0 {
		return
	}
	body := message + "\n"
	h := w.Header()
	h.Del("Transfer-Encoding")
	h.Set("Connection", "close")
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.WriteString(body)
}

func writeUHTTPRejection(w uhttp.ResponseWriter, err error) {
	if w.Status() != 0 {
		return
	}
	status, reason := uhttp.StatusForbidden, ""
	if reject := asRejectError(err); reject != nil {
		status, reason = reject.status(), reject.Reason
		reason = handshake.LimitBody(reason)
		if handshake.CheckRejectHeader(reject.Header) == nil {
			h := w.Header()
			// Delete all target keys before adding so mixed-case duplicate map
			// entries in reject.Header do not erase each other.
			for name := range reject.Header {
				h.Del(http.CanonicalHeaderKey(name))
			}
			for name, values := range reject.Header {
				canonical := http.CanonicalHeaderKey(name)
				for _, v := range values {
					h.Add(canonical, v)
				}
			}
		}
	}
	h := w.Header()
	h.Del("Transfer-Encoding")
	h.Set("Connection", "close")
	if h.Get("Content-Type") == "" {
		h.Set("Content-Type", "text/plain; charset=utf-8")
	}
	h.Set("Content-Length", strconv.Itoa(len(reason)))
	w.WriteHeader(status)
	_, _ = w.WriteString(reason)
}
