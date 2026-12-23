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
	"errors"
	"time"

	"github.com/urpc/uio/uhttp"
)

// Timeout returns a cooperative request-timeout middleware that attaches a
// deadline of d to r.Context() for downstream handlers.
//
// Unlike net/http.TimeoutHandler, Timeout never spawns an extra goroutine or
// writes to ResponseWriter concurrently (uhttp.ResponseWriter is single-writer
// per request). Downstream code observes cancellation via r.Context().Done().
// If a non-deferred handler returns after the deadline expires without having
// committed a status (w.Status() == 0), Timeout writes 504 Gateway Timeout.
// When the handler calls uhttp.Defer(w), the deadline context remains active
// until Deferred.Complete() runs and the async caller is responsible for
// observing r.Context().Done() and writing any timeout response.
//
// When d <= 0, Timeout returns a pass-through middleware.
func Timeout(d time.Duration) Middleware {
	if d <= 0 {
		return func(next uhttp.Handler) uhttp.Handler { return next }
	}
	return func(next uhttp.Handler) uhttp.Handler {
		if next == nil {
			return nil
		}
		return uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			prev := r.Context()
			ctx, cancel := context.WithTimeout(prev, d)
			r.SetContext(ctx)
			defer func() {
				if uhttp.IsDeferred(w) && uhttp.OnDefer(w, func(completed bool) {
					cancel()
					if completed {
						r.SetContext(prev)
					}
				}) {
					// Keep the deadline context active (and attached to r) until
					// Deferred.Complete() or panic teardown runs.
					return
				}
				cancel()
				r.SetContext(prev)
			}()
			next.ServeHTTP(w, r)
			if uhttp.IsDeferred(w) {
				return
			}
			if w.Status() == 0 && errors.Is(ctx.Err(), context.DeadlineExceeded) {
				w.WriteHeader(uhttp.StatusGatewayTimeout)
			}
		})
	}
}
