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
	"runtime"

	"github.com/urpc/uio/uhttp"
)

const defaultRecoverStackSize = 4 << 10

// RecoverConfig configures the [RecoverWith] middleware.
type RecoverConfig struct {
	// OnPanic is invoked when a downstream handler panics. When nil, Recover
	// responds with 500 Internal Server Error if no response status has been
	// committed yet. stack is nil unless CaptureStack is true.
	//
	// If uhttp.IsDeferred(w) is true, a goroutine spawned prior to the panic
	// may already own w and r: OnPanic must not read or write w/r (use it for
	// logging/metrics only), and RecoverWith will re-panic uhttp.ErrAbortHandler
	// after OnPanic returns to abort and retire the connection safely.
	OnPanic func(w uhttp.ResponseWriter, r *uhttp.Request, v any, stack []byte)
	// CaptureStack captures up to StackSize bytes of the panicking goroutine's
	// stack trace (via runtime.Stack) and passes it to OnPanic.
	CaptureStack bool
	// StackSize bounds the captured stack buffer in bytes. Defaults to 4 KiB.
	StackSize int
}

// Recover returns a middleware that catches panics from downstream handlers
// and replies with 500 Internal Server Error when no status has been committed
// yet. Like net/http, panics with [uhttp.ErrAbortHandler] are re-panicked so
// the server aborts the connection silently. It does not wrap ResponseWriter
// and allocates nothing on the non-panic path.
func Recover() Middleware {
	return RecoverWith(RecoverConfig{})
}

// RecoverWith returns a panic-recovery middleware configured by cfg.
func RecoverWith(cfg RecoverConfig) Middleware {
	stackSize := cfg.StackSize
	if stackSize <= 0 {
		stackSize = defaultRecoverStackSize
	}
	onPanic := cfg.OnPanic
	capture := cfg.CaptureStack && onPanic != nil

	return func(next uhttp.Handler) uhttp.Handler {
		if next == nil {
			return nil
		}
		return uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			defer func() {
				v := recover()
				if v == nil {
					return
				}
				// Re-panic ErrAbortHandler so uhttp.Server aborts the connection
				// silently instead of turning it into a 500 response (matching net/http).
				if v == uhttp.ErrAbortHandler {
					panic(v)
				}
				var stack []byte
				if capture {
					buf := make([]byte, stackSize)
					stack = buf[:runtime.Stack(buf, false)]
				}
				if onPanic != nil {
					onPanic(w, r, v, stack)
					if uhttp.IsDeferred(w) {
						// A handler panicked after calling Defer(w): do not
						// swallow the panic silently and leave the connection
						// parked in deferWaiting without a Complete() caller.
						panic(uhttp.ErrAbortHandler)
					}
					return
				}
				if uhttp.IsDeferred(w) {
					// Avoid touching w (which a goroutine spawned prior to the
					// panic may already own) and let uhttp.Server abort and
					// retire the deferred state cleanly.
					panic(uhttp.ErrAbortHandler)
				}
				// Only write 500 if no status has been committed yet. Calling
				// WriteHeader without Write also stays a safe no-op if the
				// connection was already hijacked before panicking.
				if w.Status() == 0 {
					w.WriteHeader(uhttp.StatusInternalError)
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}
