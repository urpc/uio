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
	"log/slog"
	"net/netip"
	"os"
	"time"
	"unsafe"

	"github.com/urpc/uio"
	"github.com/urpc/uio/internal/plocal"
	"github.com/urpc/uio/uhttp"
)

// LogEntry holds access-log fields recorded for one completed request.
//
// Path and RawQuery alias the request's borrowed head buffer and are valid
// only for the duration of the Output callback; copy them with strings.Clone
// if retaining them asynchronously.
type LogEntry struct {
	Method       string
	Path         string
	RawQuery     string
	RemoteAddr   netip.AddrPort
	RequestID    string
	Status       int
	BytesWritten int64
	Duration     time.Duration
	Hijacked     bool
}

// LoggerConfig configures the [LoggerWith] middleware.
// Place [RequestID] before [Logger] in [Chain] so LogEntry.RequestID is
// populated; unhandled downstream panics skip Output.
type LoggerConfig struct {
	// Output receives one LogEntry after each non-skipped request completes.
	// When nil, entries are emitted via slog.Default().Info.
	Output func(LogEntry)
	// Skip optionally skips logging (and ResponseWriter wrapping) for matching
	// requests, such as health checks.
	Skip func(*uhttp.Request) bool
}

// Logger returns an access-logging middleware that passes each completed
// request's [LogEntry] to fn. When fn is nil, entries are written via
// slog.Default().
func Logger(fn func(LogEntry)) Middleware {
	return LoggerWith(LoggerConfig{Output: fn})
}

// LoggerWith returns an access-logging middleware configured by cfg.
func LoggerWith(cfg LoggerConfig) Middleware {
	out := cfg.Output
	if out == nil {
		out = defaultLogOutput
	}
	skip := cfg.Skip

	return func(next uhttp.Handler) uhttp.Handler {
		if next == nil {
			return nil
		}
		return uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			if skip != nil && skip(r) {
				next.ServeHTTP(w, r)
				return
			}
			lw := logWriterPool.Get()
			lw.rw = w
			lw.req = r
			lw.out = out
			lw.start = time.Now()
			lw.written = 0
			lw.hijacked = false
			completed := false
			defer func() {
				if uhttp.IsDeferred(lw) && uhttp.OnDefer(lw, func(done bool) {
					if !done {
						// Panic after Defer: leave lw to GC rather than
						// mutating or recycling it while an async goroutine
						// may still write to lw.
						return
					}
					lw.finishAndRecycle(true)
				}) {
					return
				}
				lw.finishAndRecycle(completed)
			}()
			next.ServeHTTP(lw, r)
			completed = true
		})
	}
}

func defaultLogOutput(e LogEntry) {
	var remote string
	if e.RemoteAddr.IsValid() {
		remote = e.RemoteAddr.String()
	}
	slog.Default().Info("http request",
		"method", e.Method,
		"path", e.Path,
		"status", e.Status,
		"bytes", e.BytesWritten,
		"duration", e.Duration,
		"remote", remote,
		"request_id", e.RequestID,
	)
}

var logWriterPool plocal.Cache[*logResponseWriter]

func init() {
	logWriterPool.Init(func() *logResponseWriter { return &logResponseWriter{} })
}

type logResponseWriter struct {
	rw       uhttp.ResponseWriter
	req      *uhttp.Request
	out      func(LogEntry)
	start    time.Time
	written  int64
	hijacked bool
}

var _ uhttp.ResponseWriter = (*logResponseWriter)(nil)

func (w *logResponseWriter) finishAndRecycle(completed bool) {
	var entry LogEntry
	out := w.out
	if completed && w.req != nil {
		status := w.rw.Status()
		if status == 0 && !w.hijacked {
			status = uhttp.StatusOK
		}
		var reqID string
		if requestIDConfigured.Load() {
			reqID = GetRequestID(w.req.Context())
		}
		entry = LogEntry{
			Method:       w.req.Method,
			Path:         bytesToString(w.req.URI.Path),
			RawQuery:     bytesToString(w.req.URI.RawQuery),
			RemoteAddr:   w.req.RemoteAddr,
			RequestID:    reqID,
			Status:       status,
			BytesWritten: w.written,
			Duration:     time.Since(w.start),
			Hijacked:     w.hijacked,
		}
	}
	w.rw = nil
	w.req = nil
	w.out = nil
	logWriterPool.Put(w)
	if completed && out != nil {
		out(entry)
	}
}

func (w *logResponseWriter) Unwrap() uhttp.ResponseWriter { return w.rw }
func (w *logResponseWriter) Header() *uhttp.Header        { return w.rw.Header() }
func (w *logResponseWriter) WriteHeader(status int)       { w.rw.WriteHeader(status) }
func (w *logResponseWriter) Flush() error                 { return w.rw.Flush() }
func (w *logResponseWriter) Status() int                  { return w.rw.Status() }

func (w *logResponseWriter) Write(p []byte) (int, error) {
	n, err := w.rw.Write(p)
	w.written += int64(n)
	return n, err
}

func (w *logResponseWriter) WriteString(s string) (int, error) {
	n, err := w.rw.WriteString(s)
	w.written += int64(n)
	return n, err
}

func (w *logResponseWriter) SendFile(file *os.File, offset, count int64) (int64, error) {
	n, err := w.rw.SendFile(file, offset, count)
	w.written += n
	return n, err
}

func (w *logResponseWriter) WriteShared(sb *uio.SharedBuffer) (int, error) {
	n, err := w.rw.WriteShared(sb)
	w.written += int64(n)
	return n, err
}

func (w *logResponseWriter) Hijack() (uio.Conn, error) {
	c, err := w.rw.Hijack()
	if err == nil {
		w.hijacked = true
	}
	return c, err
}

func (w *logResponseWriter) SwitchProtocols(protocol string) (uio.Conn, error) {
	c, err := w.rw.SwitchProtocols(protocol)
	if err == nil {
		w.hijacked = true
	}
	return c, err
}

func bytesToString(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(unsafe.SliceData(b), len(b))
}
