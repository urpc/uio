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
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"unsafe"

	"github.com/klauspost/compress/gzip"
	"github.com/urpc/uio"
	"github.com/urpc/uio/uhttp"
)

const defaultCompressMinSize = 1024

var defaultExcludedContentTypes = []string{
	"image/",
	"video/",
	"audio/",
	"font/",
	"application/gzip",
	"application/x-gzip",
	"application/zip",
	"application/zstd",
	"application/br",
	"application/octet-stream",
	"text/event-stream",
}

// CompressConfig configures the [CompressWith] gzip middleware.
type CompressConfig struct {
	// Level is the gzip compression level (gzip.BestSpeed..gzip.BestCompression,
	// or gzip.DefaultCompression). Zero defaults to gzip.BestSpeed (1).
	// Panics if outside the range supported by klauspost/compress/gzip.
	Level int
	// MinSize is the minimum uncompressed response body size in bytes before
	// gzip compression is enabled. Responses smaller than MinSize (or flushed
	// before reaching MinSize) pass through uncompressed. Defaults to 1024.
	// Set to a negative value (e.g. -1) to compress all non-empty bodies.
	MinSize int
	// ExcludedContentTypes lists Content-Type prefixes (ending in "/") or exact
	// media types that should not be compressed. When nil, a default set of
	// already-compressed and streaming types (image/, video/, audio/, font/,
	// application/gzip, application/x-gzip, application/zip, application/zstd,
	// application/br, application/octet-stream, text/event-stream) is used. Pass
	// an empty non-nil slice ([]string{}) to disable all Content-Type exclusions.
	ExcludedContentTypes []string
}

// Compress returns a gzip compression middleware with sensible defaults
// (Level: gzip.BestSpeed, MinSize: 1024, common binary/media types excluded).
func Compress() Middleware {
	return CompressWith(CompressConfig{})
}

// CompressWith returns a gzip compression middleware configured by cfg.
//
// Requests that do not accept gzip (including gzip;q=0), HEAD/CONNECT, and
// Upgrade requests bypass wrapping completely. Eligible responses buffer up to
// MinSize bytes before committing; responses smaller than MinSize, responses
// that already declare Content-Encoding or Content-Range, 204/304 responses,
// excluded Content-Types, and hijacked connections pass through uncompressed
// (preserving zero-copy SendFile for small/bypassed responses and zero-copy
// WriteShared for bypassed responses).
func CompressWith(cfg CompressConfig) Middleware {
	level := cfg.Level
	if level == 0 {
		level = gzip.BestSpeed
	}
	if _, err := gzip.NewWriterLevel(io.Discard, level); err != nil {
		panic("middleware: invalid gzip compression level: " + err.Error())
	}
	minSize := cfg.MinSize
	if minSize == 0 {
		minSize = defaultCompressMinSize
	} else if minSize < 0 {
		minSize = 1
	}

	rawExcl := cfg.ExcludedContentTypes
	if rawExcl == nil {
		rawExcl = defaultExcludedContentTypes
	}
	excluded := make([]string, 0, len(rawExcl))
	for _, ct := range rawExcl {
		ct = strings.ToLower(strings.TrimSpace(ct))
		if ct != "" {
			excluded = append(excluded, ct)
		}
	}

	gzPool := &sync.Pool{
		New: func() any {
			w, _ := gzip.NewWriterLevel(io.Discard, level)
			return w
		},
	}

	return func(next uhttp.Handler) uhttp.Handler {
		if next == nil {
			return nil
		}
		return uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			if r.Method == uhttp.MethodHead || r.Method == uhttp.MethodConnect || r.Upgrade {
				next.ServeHTTP(w, r)
				return
			}
			ae, ok := r.Header.Lookup("Accept-Encoding")
			if !ok || !acceptsGzip(ae) {
				next.ServeHTTP(w, r)
				return
			}

			cw := compressWriterPool.Get().(*compressResponseWriter)
			cw.rw = w
			cw.gzPool = gzPool
			cw.gz = nil
			cw.minSize = minSize
			cw.excluded = excluded
			cw.state = compressPending
			cw.status = 0
			cw.buf = cw.buf[:0]
			cw.hijacked = false

			completed := false
			defer func() {
				if uhttp.IsDeferred(cw) && uhttp.OnDefer(cw, func(done bool) {
					if !done {
						// Panic after Defer: a goroutine spawned before the
						// panic may still touch cw, so leave it to GC instead
						// of mutating or returning it to compressWriterPool.
						return
					}
					cw.finish(true)
					cw.reset()
					compressWriterPool.Put(cw)
				}) {
					return
				}
				cw.finish(completed)
				cw.reset()
				compressWriterPool.Put(cw)
			}()
			next.ServeHTTP(cw, r)
			completed = true
		})
	}
}

type compressState uint8

const (
	compressPending     compressState = iota // buffering up to minSize before deciding
	compressGzip                             // streaming compressed bytes through gz
	compressPassthrough                      // writing uncompressed straight to rw
)

var compressWriterPool = sync.Pool{
	New: func() any {
		return &compressResponseWriter{
			buf: make([]byte, 0, defaultCompressMinSize),
		}
	},
}

type compressResponseWriter struct {
	rw       uhttp.ResponseWriter
	gzPool   *sync.Pool
	gz       *gzip.Writer
	minSize  int
	excluded []string
	state    compressState
	status   int
	buf      []byte
	hijacked bool
}

var _ uhttp.ResponseWriter = (*compressResponseWriter)(nil)

func (w *compressResponseWriter) reset() {
	if w.gz != nil {
		w.gz.Reset(io.Discard)
		w.gzPool.Put(w.gz)
		w.gz = nil
	}
	w.rw = nil
	w.gzPool = nil
	w.excluded = nil
	w.state = compressPending
	w.status = 0
	if cap(w.buf) > 16<<10 {
		w.buf = make([]byte, 0, defaultCompressMinSize)
	} else {
		w.buf = w.buf[:0]
	}
	w.hijacked = false
}

func (w *compressResponseWriter) Unwrap() uhttp.ResponseWriter { return w.rw }
func (w *compressResponseWriter) Header() *uhttp.Header        { return w.rw.Header() }

func (w *compressResponseWriter) Status() int {
	if w.status != 0 {
		return w.status
	}
	return w.rw.Status()
}

func (w *compressResponseWriter) WriteHeader(status int) {
	if status >= 100 && status < 200 && status != uhttp.StatusSwitchingProtocols {
		// Forward 1xx interim responses (e.g. 103 Early Hints) immediately.
		w.rw.WriteHeader(status)
		return
	}
	if w.state != compressPending {
		w.rw.WriteHeader(status)
		return
	}
	if w.status != 0 {
		return
	}
	w.status = status
	if status == uhttp.StatusNoContent || status == uhttp.StatusNotModified {
		w.state = compressPassthrough
		w.rw.WriteHeader(status)
	}
}

func (w *compressResponseWriter) shouldBypass() bool {
	if w.status == uhttp.StatusNoContent || w.status == uhttp.StatusNotModified {
		return true
	}
	h := w.rw.Header()
	if h.Get("Content-Encoding") != "" || h.Get("Content-Range") != "" {
		return true
	}
	if len(w.excluded) > 0 {
		if ct := h.Get("Content-Type"); ct != "" && isExcludedType(ct, w.excluded) {
			return true
		}
	}
	return false
}

func (w *compressResponseWriter) switchPassthrough() error {
	if w.state == compressPassthrough {
		return nil
	}
	w.state = compressPassthrough
	if w.status != 0 {
		w.rw.WriteHeader(w.status)
	}
	if len(w.buf) > 0 {
		b := w.buf
		w.buf = w.buf[:0]
		_, err := w.rw.Write(b)
		return err
	}
	return nil
}

func (w *compressResponseWriter) startGzip() error {
	w.state = compressGzip
	h := w.rw.Header()
	h.Del("Content-Length")
	h.Set("Content-Encoding", "gzip")
	appendVary(h, "Accept-Encoding")
	if w.status != 0 {
		w.rw.WriteHeader(w.status)
	}
	gz := w.gzPool.Get().(*gzip.Writer)
	gz.Reset(w.rw)
	w.gz = gz
	if len(w.buf) > 0 {
		b := w.buf
		w.buf = w.buf[:0]
		if _, err := gz.Write(b); err != nil {
			return err
		}
	}
	return nil
}

func (w *compressResponseWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	switch w.state {
	case compressPassthrough:
		return w.rw.Write(p)
	case compressGzip:
		return w.gz.Write(p)
	default: // compressPending
		if w.shouldBypass() {
			if err := w.switchPassthrough(); err != nil {
				return 0, err
			}
			return w.rw.Write(p)
		}
		if len(w.buf)+len(p) < w.minSize {
			if w.status == 0 {
				w.status = uhttp.StatusOK
			}
			w.buf = append(w.buf, p...)
			return len(p), nil
		}
		if err := w.startGzip(); err != nil {
			return 0, err
		}
		return w.gz.Write(p)
	}
}

func (w *compressResponseWriter) WriteString(s string) (int, error) {
	if len(s) == 0 {
		return 0, nil
	}
	if w.state == compressPassthrough {
		return w.rw.WriteString(s)
	}
	return w.Write(unsafe.Slice(unsafe.StringData(s), len(s)))
}

func (w *compressResponseWriter) Flush() error {
	switch w.state {
	case compressPending:
		// Flushing before minSize switches to passthrough so streaming
		// endpoints (SSE, progress chunks) are never held behind the threshold.
		if err := w.switchPassthrough(); err != nil {
			return err
		}
		return w.rw.Flush()
	case compressGzip:
		if err := w.gz.Flush(); err != nil {
			return err
		}
		return w.rw.Flush()
	default:
		return w.rw.Flush()
	}
}

func (w *compressResponseWriter) SendFile(file *os.File, offset, count int64) (int64, error) {
	switch w.state {
	case compressPassthrough:
		return w.rw.SendFile(file, offset, count)
	case compressPending:
		if w.shouldBypass() || (count >= 0 && int64(len(w.buf))+count < int64(w.minSize)) {
			if err := w.switchPassthrough(); err != nil {
				return 0, err
			}
			return w.rw.SendFile(file, offset, count)
		}
		if err := w.startGzip(); err != nil {
			return 0, err
		}
	}
	// Stream file range through gzip writer, matching uio.SendFile semantics:
	// offset < 0 reads from and advances the current seek position; offset >= 0
	// reads at that offset without modifying the file's seek offset.
	if offset < 0 {
		if count >= 0 {
			return io.Copy(w.gz, io.LimitReader(file, count))
		}
		return io.Copy(w.gz, file)
	}
	if count >= 0 {
		return io.Copy(w.gz, io.NewSectionReader(file, offset, count))
	}
	return io.Copy(w.gz, io.NewSectionReader(file, offset, math.MaxInt64-offset))
}

func (w *compressResponseWriter) WriteShared(sb *uio.SharedBuffer) (int, error) {
	if sb == nil {
		return 0, nil
	}
	if w.state == compressPassthrough {
		return w.rw.WriteShared(sb)
	}
	if w.state == compressPending && w.shouldBypass() {
		// Preserve zero-copy WriteShared when bypassed; for small pending bodies
		// fall through to Write so subsequent writes can still reach minSize.
		if err := w.switchPassthrough(); err != nil {
			return 0, err
		}
		return w.rw.WriteShared(sb)
	}
	return w.Write(sb.Bytes())
}

func (w *compressResponseWriter) Hijack() (uio.Conn, error) {
	c, err := w.rw.Hijack()
	if err == nil {
		w.hijacked = true
		w.state = compressPassthrough
		w.buf = w.buf[:0]
	}
	return c, err
}

func (w *compressResponseWriter) SwitchProtocols(protocol string) (uio.Conn, error) {
	c, err := w.rw.SwitchProtocols(protocol)
	if err == nil {
		w.hijacked = true
		w.state = compressPassthrough
		w.buf = w.buf[:0]
	}
	return c, err
}

func (w *compressResponseWriter) finish(completed bool) {
	if !completed || w.hijacked {
		return
	}
	switch w.state {
	case compressPending:
		// Total body was smaller than minSize (or empty): emit uncompressed.
		_ = w.switchPassthrough()
	case compressGzip:
		if w.gz != nil {
			_ = w.gz.Close()
		}
	}
}

func isExcludedType(ct string, excluded []string) bool {
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = ct[:i]
	}
	ct = strings.TrimSpace(ct)
	for _, ex := range excluded {
		if strings.HasSuffix(ex, "/") {
			if len(ct) >= len(ex) && strings.EqualFold(ct[:len(ex)], ex) {
				return true
			}
		} else if strings.EqualFold(ct, ex) {
			return true
		}
	}
	return false
}

var (
	aeGzip          = []byte("gzip")
	aeGzipDeflate   = []byte("gzip, deflate")
	aeGzipBr        = []byte("gzip, br")
	aeGzipDeflateBr = []byte("gzip, deflate, br")
)

// acceptsGzip parses Accept-Encoding per RFC 9110 §12.5.3, respecting q=0
// rejections and wildcard (*) entries.
func acceptsGzip(raw []byte) bool {
	if bytes.Equal(raw, aeGzip) || bytes.Equal(raw, aeGzipDeflate) ||
		bytes.Equal(raw, aeGzipBr) || bytes.Equal(raw, aeGzipDeflateBr) {
		return true
	}
	s := bytesToString(raw)
	var (
		gzipFound, starFound bool
		gzipQ, starQ         float64
	)
	for s != "" {
		var part string
		part, s, _ = strings.Cut(s, ",")
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, params, hasParams := strings.Cut(part, ";")
		name = strings.TrimSpace(name)
		isGzip := strings.EqualFold(name, "gzip") || strings.EqualFold(name, "x-gzip")
		isStar := name == "*"
		if !isGzip && !isStar {
			continue
		}
		q := 1.0
		if hasParams {
			for params != "" {
				var p string
				p, params, _ = strings.Cut(params, ";")
				p = strings.TrimSpace(p)
				if len(p) >= 2 && (p[0] == 'q' || p[0] == 'Q') && p[1] == '=' {
					v, err := strconv.ParseFloat(strings.TrimSpace(p[2:]), 64)
					if err != nil || v < 0 || v > 1 {
						q = 0
					} else {
						q = v
					}
					break
				}
			}
		}
		if isGzip {
			gzipFound = true
			if q > gzipQ {
				gzipQ = q
			}
		} else if isStar {
			starFound = true
			if q > starQ {
				starQ = q
			}
		}
	}
	if gzipFound {
		return gzipQ > 0
	}
	return starFound && starQ > 0
}
