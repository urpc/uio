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

// Package middleware provides composable HTTP/1.1 middleware for
// [github.com/urpc/uio/uhttp].
//
// Every middleware is built strictly over the public [uhttp.Handler],
// [uhttp.Request], and [uhttp.ResponseWriter] interfaces, with precompiled
// configuration, pooled wrappers where response interception is required, and
// zero extra dependencies beyond the root module.
//
// Middlewares that do not inspect or transform response bodies (Recover, CORS,
// RequestID, Timeout) never wrap [uhttp.ResponseWriter], preserving zero-copy
// SendFile/WriteShared paths and zero per-request wrapper overhead.
//
// All built-in middlewares integrate with [uhttp.Defer] via [uhttp.IsDeferred]
// and [uhttp.OnDefer], keeping pooled wrappers and request contexts alive until
// [uhttp.Deferred.Complete] finishes.
package middleware

import (
	"strings"

	"github.com/urpc/uio/uhttp"
)

// Middleware wraps a uhttp.Handler to add cross-cutting behavior.
type Middleware func(uhttp.Handler) uhttp.Handler

// Chain wraps h with mws so the first middleware in mws runs outermost
// (first on request entry, last on response exit). Nil entries are skipped.
// Returns nil when h is nil.
func Chain(h uhttp.Handler, mws ...Middleware) uhttp.Handler {
	if h == nil {
		return nil
	}
	for i := len(mws) - 1; i >= 0; i-- {
		if mws[i] != nil {
			h = mws[i](h)
		}
	}
	return h
}

// appendVary adds token to the Vary response header if it is not already
// present (case-insensitive comma-separated token match across all Vary
// fields), avoiding duplicates and preserving existing Vary values.
func appendVary(h *uhttp.Header, token string) {
	if token == "" {
		return
	}
	found := false
	hasVary := false
	for key, value := range h.All() {
		if strings.EqualFold(bytesToString(key), "Vary") {
			hasVary = true
			if varyContains(bytesToString(value), token) {
				found = true
				break
			}
		}
	}
	if found {
		return
	}
	if !hasVary {
		h.Set("Vary", token)
		return
	}
	h.Add("Vary", token)
}

func varyContains(header, token string) bool {
	for header != "" {
		var part string
		part, header, _ = strings.Cut(header, ",")
		if strings.EqualFold(strings.TrimSpace(part), token) {
			return true
		}
	}
	return false
}
