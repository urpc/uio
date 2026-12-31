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

// Package ujson provides symmetric HTTP JSON request decoding, response
// encoding, and a pooled pointer-free dynamic JSON document tree for uhttp,
// built exclusively on the Go standard library without external dependencies.
package ujson

import (
	"bytes"
	"errors"
	"io"
	"strconv"
	"strings"

	"github.com/urpc/uio/internal/plocal"
	"github.com/urpc/uio/uhttp"
)

// maxNestingDepth matches the Go standard library's built-in 10,000-level
// container nesting cap in encoding/json and encoding/json/jsontext.
const maxNestingDepth = 10000

const (
	defaultScratchCap = 4 << 10
	maxPooledBufCap   = 64 << 10
)

var (
	// ErrNilRequest reports a nil *uhttp.Request passed to Read.
	ErrNilRequest = errors.New("ujson: nil request")
	// ErrNilResponseWriter reports a nil uhttp.ResponseWriter passed to Write.
	ErrNilResponseWriter = errors.New("ujson: nil response writer")
	// ErrInvalidStatus reports an HTTP status code outside [200, 999] passed to
	// Write (1xx informational codes must not carry a JSON representation).
	ErrInvalidStatus = errors.New("ujson: invalid HTTP status code for JSON response")
	// ErrTooDeep reports a JSON payload whose container nesting depth exceeds
	// the Go standard library's 10,000-level limit, or a cyclic NodeID graph
	// encountered while serializing a [Doc].
	ErrTooDeep = errors.New("ujson: maximum nesting depth exceeded")
)

var (
	bufPool  plocal.Cache[*bytes.Buffer]
	clDigits string
)

func init() {
	bufPool.Init(func() *bytes.Buffer {
		b := &bytes.Buffer{}
		b.Grow(defaultScratchCap)
		return b
	})
	// Single pointer-free immutable digit table for 0..maxPooledBufCap (65536):
	// zero GC root pointers (unlike a []string table) and zero heap allocations
	// when formatting Content-Length for any response up to 64 KiB.
	const totalBytes = 10*1 + 90*2 + 900*3 + 9000*4 + (maxPooledBufCap-10000+1)*5
	raw := make([]byte, 0, totalBytes)
	for i := 0; i <= maxPooledBufCap; i++ {
		raw = strconv.AppendInt(raw, int64(i), 10)
	}
	clDigits = string(raw)
}

func formatContentLength(n int) string {
	u := uint(n)
	switch {
	case u < 10:
		return clDigits[u : u+1]
	case u < 100:
		off := 10 + (u-10)*2
		return clDigits[off : off+2]
	case u < 1000:
		off := 190 + (u-100)*3
		return clDigits[off : off+3]
	case u < 10000:
		off := 2890 + (u-1000)*4
		return clDigits[off : off+4]
	case u <= maxPooledBufCap:
		off := 38890 + (u-10000)*5
		return clDigits[off : off+5]
	default:
		return strconv.Itoa(n)
	}
}

func acquireBuf() *bytes.Buffer {
	b := bufPool.Get()
	b.Reset()
	return b
}

func releaseBuf(b *bytes.Buffer) {
	if b != nil && b.Cap() <= maxPooledBufCap {
		b.Reset()
		bufPool.Put(b)
	}
}

// Read reads r.Body in full and unmarshals the single JSON value into v.
//
// When uhttp has already buffered an inline request body in memory (or r.Body
// is a *bytes.Buffer), Read decodes directly from the unread in-memory slice
// without copying or touching the buffer pool, advancing the body cursor to
// EOF. For a *bytes.Reader, Read sizes a pooled scratch slice to the exact
// unread length in a single step; for streamed bodies, Read buffers through a
// pooled bytes.Buffer and propagates transport/limit errors (such as
// uhttp.ErrBodyTooLarge and uhttp.ErrBodyTimeout) unchanged.
//
// Read rejects empty bodies, trailing non-whitespace tokens, and container
// nesting deeper than the Go standard library's 10,000-level limit (returning
// [ErrTooDeep]).
func Read(r *uhttp.Request, v any) error {
	if r == nil {
		return ErrNilRequest
	}
	if r.Body == nil {
		return io.ErrUnexpectedEOF
	}
	switch b := r.Body.(type) {
	case interface{ DrainUnread() []byte }:
		raw := b.DrainUnread()
		if len(raw) == 0 {
			return io.ErrUnexpectedEOF
		}
		return unmarshalBytes(raw, v)
	case *bytes.Buffer:
		n := b.Len()
		if n == 0 {
			return io.ErrUnexpectedEOF
		}
		raw := b.Next(n)
		return unmarshalBytes(raw[:len(raw):len(raw)], v)
	case *bytes.Reader:
		n := b.Len()
		if n == 0 {
			return io.ErrUnexpectedEOF
		}
		if n > maxPooledBufCap {
			raw := make([]byte, n)
			_, _ = b.Read(raw)
			return unmarshalBytes(raw, v)
		}
		buf := acquireBuf()
		buf.Grow(n)
		raw := buf.AvailableBuffer()[:n]
		_, _ = b.Read(raw)
		err := unmarshalBytes(raw, v)
		releaseBuf(buf)
		return err
	}

	buf := acquireBuf()
	_, err := buf.ReadFrom(r.Body)
	if err != nil {
		releaseBuf(buf)
		return err
	}
	raw := buf.Bytes()
	if len(raw) == 0 {
		releaseBuf(buf)
		return io.ErrUnexpectedEOF
	}
	uerr := unmarshalBytes(raw, v)
	releaseBuf(buf)
	return uerr
}

func mapDecodeErr(err error) error {
	if err != nil && !errors.Is(err, ErrTooDeep) && strings.Contains(err.Error(), "exceeded max depth") {
		return ErrTooDeep
	}
	return err
}

// Write serializes v as JSON and writes the response to w with status code
// (code == 0 defaults to 200 OK; codes outside [200, 999] return
// ErrInvalidStatus without mutating w).
//
// Serialization runs into a pooled buffer before touching w's headers or status
// code: if encoding fails, Write returns the error with w completely
// uncommitted so the caller can still emit an error response.
//
// Statuses that forbid a message body (204 No Content and 304 Not Modified)
// commit the status immediately without serializing v, adding representation
// headers, or writing body bytes. For all other >= 200 statuses, Write sets
// Content-Type to "application/json" (unless already set) and sets an exact
// Content-Length (unless Content-Length or Transfer-Encoding was pre-set),
// guaranteeing identical headers on GET and HEAD and preventing chunked
// fallback even under tight outbound buffer windows.
func Write(w uhttp.ResponseWriter, code int, v any) error {
	if w == nil {
		return ErrNilResponseWriter
	}
	if code == 0 {
		code = uhttp.StatusOK
	}
	if code < 200 || code > 999 {
		return ErrInvalidStatus
	}
	if code == uhttp.StatusNoContent || code == uhttp.StatusNotModified {
		w.WriteHeader(code)
		return nil
	}

	buf := acquireBuf()
	if err := marshalToBuffer(buf, v); err != nil {
		releaseBuf(buf)
		return err
	}

	body := buf.Bytes()
	h := w.Header()
	if h.Len() == 0 {
		h.Add("Content-Type", "application/json")
		h.Add("Content-Length", formatContentLength(len(body)))
	} else {
		if _, ok := h.Lookup("Content-Type"); !ok {
			h.Set("Content-Type", "application/json")
		}
		if _, hasCL := h.Lookup("Content-Length"); !hasCL {
			if _, hasTE := h.Lookup("Transfer-Encoding"); !hasTE {
				h.Set("Content-Length", formatContentLength(len(body)))
			}
		}
	}
	w.WriteHeader(code)
	_, err := w.Write(body)
	releaseBuf(buf)
	return err
}
