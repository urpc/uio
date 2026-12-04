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
	"strconv"
	"strings"
	"time"

	"github.com/urpc/uio/uhttp"
)

const defaultCORSMethods = "GET, POST, PUT, PATCH, DELETE, HEAD, OPTIONS"

// CORSConfig configures the [CORSWith] middleware.
type CORSConfig struct {
	// AllowOrigins lists allowed origins (exact match, e.g. "https://app.example.com")
	// or "*" to allow any origin. When both AllowOrigins and AllowOriginFunc are
	// empty/nil, defaults to ["*"].
	//
	// Per the Fetch specification, AllowOrigins containing "*" cannot be
	// combined with AllowCredentials: true (CORSWith panics on this combination).
	AllowOrigins []string
	// AllowOriginFunc dynamically validates an Origin header value. When set, it
	// is consulted if AllowOrigins did not match.
	AllowOriginFunc func(origin string) bool
	// AllowMethods lists HTTP methods allowed for cross-origin requests.
	// Defaults to GET, POST, PUT, PATCH, DELETE, HEAD, OPTIONS.
	AllowMethods []string
	// AllowHeaders lists request headers allowed on preflight requests. When
	// empty, a preflight request's Access-Control-Request-Headers value is
	// echoed back if present.
	AllowHeaders []string
	// ExposeHeaders lists response headers exposed to browser scripts.
	ExposeHeaders []string
	// AllowCredentials sets Access-Control-Allow-Credentials: true.
	AllowCredentials bool
	// MaxAge sets Access-Control-Max-Age on preflight responses (truncated to
	// whole seconds when positive).
	MaxAge time.Duration
	// OptionsPassthrough forwards preflight OPTIONS requests to the next handler
	// instead of terminating them with 204 No Content.
	OptionsPassthrough bool
}

// CORS returns a permissive CORS middleware allowing all origins ("*") without
// credentials.
func CORS() Middleware {
	return CORSWith(CORSConfig{})
}

// CORSWith returns a CORS middleware configured by cfg. Configuration is
// precompiled once at construction time so request handling performs zero
// allocations on the hot path and does not wrap ResponseWriter.
func CORSWith(cfg CORSConfig) Middleware {
	allowAll := false
	var origins map[string]struct{}
	if len(cfg.AllowOrigins) == 0 && cfg.AllowOriginFunc == nil {
		allowAll = true
	} else {
		for _, o := range cfg.AllowOrigins {
			if o == "*" {
				allowAll = true
				continue
			}
			if origins == nil {
				origins = make(map[string]struct{}, len(cfg.AllowOrigins))
			}
			origins[o] = struct{}{}
		}
	}
	if allowAll && cfg.AllowCredentials {
		panic("middleware: CORS AllowCredentials cannot be used with wildcard origin \"*\"")
	}

	allowMethods := defaultCORSMethods
	if len(cfg.AllowMethods) > 0 {
		allowMethods = strings.Join(cfg.AllowMethods, ", ")
	}
	allowHeaders := strings.Join(cfg.AllowHeaders, ", ")
	exposeHeaders := strings.Join(cfg.ExposeHeaders, ", ")
	var maxAge string
	if secs := int64(cfg.MaxAge / time.Second); secs > 0 {
		maxAge = strconv.FormatInt(secs, 10)
	}
	allowFn := cfg.AllowOriginFunc
	allowCreds := cfg.AllowCredentials
	passthrough := cfg.OptionsPassthrough

	originAllowed := func(origin string) (allowHeader string, ok bool) {
		if allowAll {
			return "*", true
		}
		if origins != nil {
			if _, match := origins[origin]; match {
				return origin, true
			}
		}
		if allowFn != nil && allowFn(origin) {
			return origin, true
		}
		return "", false
	}

	return func(next uhttp.Handler) uhttp.Handler {
		if next == nil {
			return nil
		}
		return uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			origin := r.Header.Get("Origin")
			if origin == "" {
				next.ServeHTTP(w, r)
				return
			}

			isPreflight := r.Method == uhttp.MethodOptions && r.Header.Get("Access-Control-Request-Method") != ""
			h := w.Header()
			if !allowAll {
				appendVary(h, "Origin")
			}
			if isPreflight {
				appendVary(h, "Access-Control-Request-Method")
				appendVary(h, "Access-Control-Request-Headers")
			}

			allowOrigin, ok := originAllowed(origin)
			if !ok {
				if isPreflight && !passthrough {
					w.WriteHeader(uhttp.StatusNoContent)
					return
				}
				next.ServeHTTP(w, r)
				return
			}

			// When echoing a concrete origin from the borrowed request header,
			// copy it into an owned string before storing on ResponseWriter.
			if allowOrigin != "*" {
				allowOrigin = strings.Clone(allowOrigin)
			}
			h.Set("Access-Control-Allow-Origin", allowOrigin)
			if allowCreds {
				h.Set("Access-Control-Allow-Credentials", "true")
			}

			if isPreflight {
				h.Set("Access-Control-Allow-Methods", allowMethods)
				if allowHeaders != "" {
					h.Set("Access-Control-Allow-Headers", allowHeaders)
				} else if reqHdrs := r.Header.Get("Access-Control-Request-Headers"); reqHdrs != "" {
					h.Set("Access-Control-Allow-Headers", strings.Clone(reqHdrs))
				}
				if maxAge != "" {
					h.Set("Access-Control-Max-Age", maxAge)
				}
				if !passthrough {
					w.WriteHeader(uhttp.StatusNoContent)
					return
				}
			} else if exposeHeaders != "" {
				h.Set("Access-Control-Expose-Headers", exposeHeaders)
			}

			next.ServeHTTP(w, r)
		})
	}
}
