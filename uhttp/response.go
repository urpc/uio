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
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/urpc/uio"
)

// ResponseWriter is the handler's response sink. The first Write (or an
// explicit WriteHeader followed by Flush) sends the status line and headers;
// body framing (Content-Length, chunked, or close-delimited) is chosen
// automatically. HEAD and 1xx/204/304 responses suppress the body.
type ResponseWriter interface {
	Header() *Header
	WriteHeader(status int)
	Write([]byte) (int, error)
	WriteString(string) (int, error)
	// AvailableBuffer returns an empty buffer with room for a short body — a
	// number, a small message — to append to and pass to Write without
	// allocating, as bufio.Writer's does. It is valid until the next call on
	// the ResponseWriter.
	AvailableBuffer() []byte
	Flush() error
	Status() int
	// SendFile writes a file region zero-copy (sendfile on a plain socket).
	SendFile(file *os.File, offset, count int64) (int64, error)
	// WriteShared writes a shared read-only buffer zero-copy.
	WriteShared(sb *uio.SharedBuffer) (int, error)
	// Defer parks this request's response and returns the resume func; see
	// the responseWriter implementation. nil when the request cannot be
	// parked.
	Defer() func()
	// Hijack takes over the raw connection (Upgrade / CONNECT handoff); the
	// server stops driving it afterwards.
	Hijack() (uio.Conn, error)
	// SwitchProtocols answers 101 Switching Protocols for an Upgrade request
	// (RFC 9110 §7.8) and hands over the raw connection, which then speaks the
	// named protocol. Must be called before any response body is written.
	SwitchProtocols(protocol string) (uio.Conn, error)
}

type responseWriter struct {
	conn          uio.Conn
	req           *Request
	hc            *httpConn // owning connection; Defer parks through it
	asyncDispatch bool      // true on the Executor path, where Defer is refused
	deferred      bool      // Defer was called; dispatch parks instead of finishing
	header        Header
	status        int
	wroteHeader   bool
	chunked       bool
	hasCL         bool
	contentLen    int64
	wrote         int64
	noBody        bool
	hijacked      bool
	interimSent   bool      // a 1xx interim response was sent; final still pending
	headPending   bool      // head serialized but not yet sent (coalesce with body)
	buf           []byte    // pooled head serialization buffer
	vec           [4][]byte // chunk write vector (header, body, CRLF), reused
	avail         [64]byte  // AvailableBuffer's room
}

// AvailableBuffer hands out room inside the writer: a stack array formatted
// into instead would escape through the interface call that passes it to
// Write, an allocation per response.
func (w *responseWriter) AvailableBuffer() []byte { return w.avail[:0] }

// flushHead sends the serialized head if it is still pending.
func (w *responseWriter) flushHead() error {
	if !w.headPending {
		return nil
	}
	w.headPending = false
	_, err := w.conn.Write(w.buf)
	return err
}

func (w *responseWriter) reset(conn uio.Conn, req *Request, buf []byte) {
	w.conn = conn
	w.req = req
	w.header.reset()
	w.status = 0
	w.deferred = false
	w.wroteHeader = false
	w.chunked = false
	w.hasCL = false
	w.contentLen = 0
	w.wrote = 0
	w.noBody = false
	w.hijacked = false
	w.interimSent = false
	w.headPending = false
	w.buf = buf[:0]
}

func (w *responseWriter) Header() *Header { return &w.header }
func (w *responseWriter) Status() int     { return w.status }

func (w *responseWriter) WriteHeader(status int) {
	if w.wroteHeader || w.status != 0 {
		return // the final status is already committed
	}
	if status >= 100 && status < 200 && status != StatusSwitchingProtocols {
		// An interim 1xx (e.g. 103 Early Hints) is sent at once and does not
		// commit the final response (RFC 9110 §15.2).
		w.sendInterim(status)
		return
	}
	w.status = status
}

// sendInterim writes a 1xx informational response with the current headers and
// leaves the writer open for the final response.
func (w *responseWriter) sendInterim(status int) {
	b := w.buf[:0]
	b = append(b, "HTTP/1.1 "...)
	b = strconv.AppendInt(b, int64(status), 10)
	b = append(b, ' ')
	b = append(b, statusText(status)...)
	b = append(b, crlf...)
	w.header.Range(func(key, value []byte) bool {
		b = appendSanitizedHeader(b, key, value)
		return true
	})
	b = append(b, crlf...)
	_, _ = w.conn.Write(b)
	w.buf = b[:0]
	w.interimSent = true
}

func (w *responseWriter) WriteString(s string) (int, error) {
	return w.Write(s2b(s))
}

func (w *responseWriter) Write(p []byte) (int, error) {
	if err := w.ensureHeader(); err != nil {
		return 0, err
	}
	if w.noBody {
		if err := w.flushHead(); err != nil {
			return 0, err
		}
		return len(p), nil // suppress body, report accepted
	}
	if w.chunked {
		return w.writeChunk(p)
	}
	if w.hasCL && w.wrote+int64(len(p)) > w.contentLen {
		return 0, ErrContentLength // excess bytes would desync intermediaries
	}
	if w.headPending {
		// Coalesce head + body into one write (one sendmsg instead of two).
		w.headPending = false
		w.vec[0], w.vec[1] = w.buf, p
		if _, err := w.conn.Writev(w.vec[:2]); err != nil {
			return 0, err
		}
		w.wrote += int64(len(p))
		return len(p), nil
	}
	n, err := w.conn.Write(p)
	w.wrote += int64(n)
	return n, err
}

func (w *responseWriter) Flush() error {
	if w.interimSent && !w.wroteHeader && w.status == 0 {
		// Only an interim 1xx has been sent: flush it without committing a
		// final response.
		return w.conn.Flush()
	}
	if err := w.ensureHeader(); err != nil {
		return err
	}
	return w.flushHead()
}

func (w *responseWriter) SendFile(file *os.File, offset, count int64) (int64, error) {
	if err := w.ensureHeader(); err != nil {
		return 0, err
	}
	if w.noBody {
		return count, nil
	}
	if w.chunked {
		return 0, ErrUnsupported // zero-copy sendfile cannot chunk-frame; set Content-Length
	}
	if err := w.flushHead(); err != nil {
		return 0, err
	}
	n, err := uio.SendFile(w.conn, file, offset, count)
	w.wrote += n
	return n, err
}

func (w *responseWriter) WriteShared(sb *uio.SharedBuffer) (int, error) {
	if err := w.ensureHeader(); err != nil {
		return 0, err
	}
	if w.noBody {
		return sb.Len(), nil
	}
	if w.chunked {
		return 0, ErrUnsupported // zero-copy shared write cannot chunk-frame; set Content-Length
	}
	if err := w.flushHead(); err != nil {
		return 0, err
	}
	n, err := uio.WriteShared(w.conn, sb)
	w.wrote += int64(n)
	return n, err
}

func (w *responseWriter) Hijack() (uio.Conn, error) {
	if w.wroteHeader {
		return nil, ErrUnsupported
	}
	w.hijacked = true
	// The handoff owns the connection now: release uhttp's sticky write deadline
	// here (not only at finalize) so an async hijack, whose finalize is bypassed
	// once the driver takes the userdata, cannot be force-closed at WriteTimeout.
	_ = w.conn.SetWriteDeadline(time.Time{})
	return w.conn, nil
}

func (w *responseWriter) SwitchProtocols(protocol string) (uio.Conn, error) {
	if w.wroteHeader || w.headPending || w.status != 0 || w.hijacked || !w.req.Upgrade {
		return nil, ErrUnsupported
	}
	if !validToken(s2b(protocol)) {
		return nil, ErrUnsupported // a protocol token, not a header-injection vector
	}
	buf := w.buf[:0]
	buf = append(buf, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: "...)
	buf = append(buf, protocol...)
	buf = append(buf, "\r\nConnection: upgrade\r\n\r\n"...)
	if _, err := w.conn.Write(buf); err != nil {
		return nil, err
	}
	w.hijacked = true
	_ = w.conn.SetWriteDeadline(time.Time{}) // the handoff owns the connection's timers
	return w.conn, nil
}

// ensureHeader serializes and sends the head once, choosing body framing.
func (w *responseWriter) ensureHeader() error {
	if w.wroteHeader {
		return nil
	}
	w.wroteHeader = true
	if w.status == 0 {
		w.status = StatusOK
	}
	w.noBody = w.req.Method == MethodHead ||
		w.status < 200 || w.status == StatusNoContent || w.status == StatusNotModified

	// Framing decision.
	if cl, ok := w.header.Lookup("Content-Length"); ok {
		if n, err := parseContentLength(cl); err == nil {
			w.hasCL = true
			w.contentLen = n
		}
	}
	if te, ok := w.header.Lookup("Transfer-Encoding"); ok && equalFold(trimOWS(te), "chunked") {
		w.chunked = true
		w.hasCL = false
	}
	if !w.hasCL && !w.chunked && !w.noBody {
		if w.req.ProtoMinor == 1 {
			w.chunked = true
			w.header.Set("Transfer-Encoding", "chunked")
		} else {
			w.req.Close = true // HTTP/1.0 close-delimited
		}
	}

	// Reconcile the handler's framing headers with the chosen framing so the
	// wire never carries contradictory fields (RFC 9112 §6.1, RFC 9110 §6.4.1):
	// no Content-Length alongside chunked or when it was not accepted, and none
	// on 1xx/204. HEAD/304 keep a valid Content-Length (the would-be body size).
	if w.chunked || !w.hasCL {
		w.header.Del("Content-Length")
	}
	if w.status < 200 || w.status == StatusNoContent {
		w.header.Del("Content-Length")
		w.header.Del("Transfer-Encoding")
	}

	w.serializeHead()
	w.headPending = true // sent with the first body write (or Flush/finish)
	return nil
}

// serializeHead builds the status line and headers into w.buf (zero-alloc
// beyond the pooled buffer's growth).
func (w *responseWriter) serializeHead() {
	b := w.buf
	b = append(b, "HTTP/1.1 "...)
	b = strconv.AppendInt(b, int64(w.status), 10)
	b = append(b, ' ')
	if t := statusText(w.status); t != "" {
		b = append(b, t...)
	}
	b = append(b, crlf...)

	// Connection: close when the request or framing requires it; an HTTP/1.0
	// keep-alive response must advertise keep-alive (1.0 closes by default).
	if w.req.Close {
		b = append(b, "Connection: close\r\n"...)
	} else if w.req.ProtoMinor == 0 {
		if _, ok := w.header.Lookup("Connection"); !ok {
			b = append(b, "Connection: keep-alive\r\n"...)
		}
	}
	// Date (cached per second).
	if _, ok := w.header.Lookup("Date"); !ok {
		b = append(b, "Date: "...)
		b = append(b, cachedDate()...)
		b = append(b, crlf...)
	}
	// Handler headers in order, sanitized against CRLF injection.
	w.header.Range(func(key, value []byte) bool {
		b = appendSanitizedHeader(b, key, value)
		return true
	})
	b = append(b, crlf...)
	w.buf = b
}

// appendSanitizedHeader appends "key: value\r\n", dropping a field whose name is
// not a token and stripping CRLF/control bytes from the value, so a handler
// reflecting user input into a header cannot inject extra fields (response
// splitting, RFC 9112 §5.2).
func appendSanitizedHeader(b, key, value []byte) []byte {
	if !validToken(key) {
		return b
	}
	b = append(b, key...)
	b = append(b, ':', ' ')
	b = appendSanitizedValue(b, value)
	return append(b, crlf...)
}

// appendSanitizedValue appends value with CR/LF and control bytes (except HTAB)
// removed. The common clean case appends in one copy.
func appendSanitizedValue(b, value []byte) []byte {
	for _, c := range value {
		if c == '\r' || c == '\n' || (c < 0x20 && c != '\t') || c == 0x7f {
			for _, c := range value {
				if c == '\r' || c == '\n' || (c < 0x20 && c != '\t') || c == 0x7f {
					continue
				}
				b = append(b, c)
			}
			return b
		}
	}
	return append(b, value...)
}

// writeChunk writes p as one HTTP chunk (size CRLF data CRLF).
func (w *responseWriter) writeChunk(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if err := w.flushHead(); err != nil {
		return 0, err
	}
	hdr := w.buf[:0]
	hdr = strconv.AppendInt(hdr, int64(len(p)), 16)
	hdr = append(hdr, crlf...)
	w.buf = hdr
	// Send header + body + CRLF as one stream write; the body is not copied
	// into a frame buffer.
	w.vec[0], w.vec[1], w.vec[2] = hdr, p, crlf
	if _, err := w.conn.Writev(w.vec[:3]); err != nil {
		return 0, err
	}
	w.wrote += int64(len(p))
	return len(p), nil
}

// finish completes the response body framing after the handler returns.
func (w *responseWriter) finish() error {
	if w.hijacked {
		return nil
	}
	// Send the head even if the handler only called WriteHeader (or nothing):
	// every request gets a response.
	if err := w.ensureHeader(); err != nil {
		return err
	}
	if err := w.flushHead(); err != nil {
		return err
	}
	if w.chunked && !w.noBody {
		// Terminating chunk + trailers + final CRLF, built in the reused head
		// buffer (no alloc). Trailers are the keys the handler declared in the
		// Trailer header and set (via Header) after the body began.
		tail := w.buf[:0]
		tail = append(tail, '0')
		tail = append(tail, crlf...)
		if declared, ok := w.header.Lookup("Trailer"); ok {
			for len(declared) > 0 {
				key := declared
				if k := bytes.IndexByte(declared, ','); k >= 0 {
					key = declared[:k]
					declared = declared[k+1:]
				} else {
					declared = nil
				}
				key = trimOWS(key)
				if len(key) == 0 {
					continue
				}
				if val, ok := w.header.Lookup(b2s(key)); ok {
					tail = append(tail, key...)
					tail = append(tail, ':', ' ')
					tail = append(tail, val...)
					tail = append(tail, crlf...)
				}
			}
		}
		tail = append(tail, crlf...)
		_, err := w.conn.Write(tail)
		w.buf = tail
		return err
	}
	if w.hasCL && !w.noBody && w.wrote != w.contentLen {
		return io.ErrShortWrite // body length mismatch: connection must close
	}
	return nil
}

// cachedDate returns an RFC1123 GMT date string, refreshed at most once a
// second, shared across responses (no per-request allocation).
var dateCache atomic.Pointer[cachedDateValue]

type cachedDateValue struct {
	sec  int64
	text string
}

func cachedDate() string {
	now := time.Now()
	sec := now.Unix()
	if v := dateCache.Load(); v != nil && v.sec == sec {
		return v.text
	}
	text := now.UTC().Format("Mon, 02 Jan 2006 15:04:05 GMT")
	dateCache.Store(&cachedDateValue{sec: sec, text: text})
	return text
}

// Defer parks this request's response: the handler returns at once, the
// connection's turn ends, and no execution context is held for the pending
// request — the state to finish it later is all that remains. The handler (or
// whatever completes on its behalf — a timer, a database callback) later
// writes the response through w from any goroutine — the writes queue on the
// connection, they do not need the turn — and then calls the returned resume
// func exactly once; keep-alive continues after the response flushes, and the
// write deadline bounds the flush as for any response.
//
// Defer returns nil when the request cannot be parked: after the first write,
// on a hijacked connection, on a chunked request, or on an async-dispatched
// handler (Options.Executor); a handler must check and fall back to writing
// inline. Only one Defer per request.
func (w *responseWriter) Defer() func() {
	if w.wroteHeader || w.hijacked || w.deferred || w.asyncDispatch || w.hc == nil ||
		w.req == nil || w.req.Chunked {
		return nil
	}
	w.deferred = true
	// The resume func may run after the connection closed.
	w.hc.retained = true
	return w.hc.deferResume
}
