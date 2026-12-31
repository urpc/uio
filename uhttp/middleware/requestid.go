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
	"context"
	"crypto/rand"
	"encoding/hex"
	"sync/atomic"

	"github.com/urpc/uio/uhttp"
)

// DefaultRequestIDHeader is the default HTTP header used by [RequestID].
const DefaultRequestIDHeader = "X-Request-Id"

const maxIncomingRequestIDLen = 128

type requestIDKey struct{}

// requestIDConfigured latches to true once any RequestID / RequestIDWith
// middleware is constructed, allowing Logger to skip touching lazy Request.Context()
// altogether in servers that do not use RequestID.
var requestIDConfigured atomic.Bool

// RequestIDConfig configures the [RequestIDWith] middleware.
type RequestIDConfig struct {
	// Header is the HTTP header read from incoming requests and written to
	// responses. Defaults to DefaultRequestIDHeader ("X-Request-Id").
	Header string
	// Generator creates a new request ID when none is reused from the incoming
	// request. Defaults to a lock-free "<random-prefix>-<hex-counter>" ID.
	Generator func() string
	// IgnoreIncoming always generates a fresh request ID instead of reusing an
	// incoming header value.
	IgnoreIncoming bool
}

// RequestID returns a middleware that propagates a valid incoming X-Request-Id
// header (or generates a unique one), writes it to the response header, and
// stores it in r.Context() for retrieval via [GetRequestID].
func RequestID() Middleware {
	return RequestIDWith(RequestIDConfig{})
}

// RequestIDWith returns a request-ID middleware configured by cfg.
func RequestIDWith(cfg RequestIDConfig) Middleware {
	requestIDConfigured.Store(true)
	header := cfg.Header
	if header == "" {
		header = DefaultRequestIDHeader
	}
	gen := cfg.Generator
	if gen == nil {
		gen = newRequestIDGenerator()
	}
	ignoreIncoming := cfg.IgnoreIncoming

	return func(next uhttp.Handler) uhttp.Handler {
		if next == nil {
			return nil
		}
		return uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			var id string
			if !ignoreIncoming {
				if raw, ok := r.Header.Lookup(header); ok && validRequestID(raw) {
					// Copy out of the borrowed request head buffer so the ID
					// stored in context and response headers is safely owned.
					id = string(raw)
				}
			}
			if id == "" {
				id = gen()
			}
			w.Header().Set(header, id)
			prev := r.Context()
			r.SetContext(context.WithValue(prev, requestIDKey{}, id))
			defer func() {
				if uhttp.IsDeferred(w) && uhttp.OnDefer(w, func(completed bool) {
					if completed {
						r.SetContext(prev)
					}
				}) {
					// Preserve RequestID on r.Context() until Deferred.Complete()
					// finishes; skip mutating r on panic teardown.
					return
				}
				r.SetContext(prev)
			}()
			next.ServeHTTP(w, r)
		})
	}
}

// GetRequestID returns the request ID stored in ctx by [RequestID] /
// [RequestIDWith], or "" if none is present.
func GetRequestID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

func validRequestID(b []byte) bool {
	if len(b) == 0 || len(b) > maxIncomingRequestIDLen {
		return false
	}
	for _, c := range b {
		// Printable ASCII without whitespace/control characters (no CRLF).
		if c < 0x21 || c > 0x7e {
			return false
		}
	}
	return true
}

const hexDigits = "0123456789abcdef"

func newRequestIDGenerator() func() string {
	var raw [8]byte
	_, _ = rand.Read(raw[:])
	prefix := hex.EncodeToString(raw[:]) + "-"
	var seq atomic.Uint64
	return func() string {
		n := seq.Add(1)
		var buf [33]byte
		copy(buf[:17], prefix)
		for i := 32; i >= 17; i-- {
			buf[i] = hexDigits[n&0xf]
			n >>= 4
		}
		return string(buf[:])
	}
}
