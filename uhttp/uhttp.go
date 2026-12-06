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

// Package uhttp is a production-grade HTTP/1.1 server (RFC 9110/9112) built as
// a uio.Handler: connections stay plain sockets, requests are parsed and
// responses serialized on the connection's own turns with no goroutine per
// request, and the hot path is zero-allocation with zero-copy body paths
// (SendFile, SharedBuffer).
//
// This is the P0 skeleton: a self-contained zero-alloc parser, response
// framing, keep-alive with in-order pipelining, request-smuggling defenses,
// limits and timeouts. Client and Layer forms are reserved on the shared
// engine for later phases.
package uhttp

import (
	"errors"
	"net/http"
)

// HTTP version.
const (
	Version11 = "HTTP/1.1"
	Version10 = "HTTP/1.0"
)

// Methods (RFC 9110 §9).
const (
	MethodGet     = "GET"
	MethodHead    = "HEAD"
	MethodPost    = "POST"
	MethodPut     = "PUT"
	MethodPatch   = "PATCH"
	MethodDelete  = "DELETE"
	MethodConnect = "CONNECT"
	MethodOptions = "OPTIONS"
	MethodTrace   = "TRACE"
)

// Status codes used by the server (RFC 9110 §15).
const (
	StatusContinue           = 100
	StatusSwitchingProtocols = 101
	StatusEarlyHints         = 103
	StatusOK                 = 200
	StatusNoContent          = 204
	StatusMovedPermanently   = 301
	StatusFound              = 302
	StatusSeeOther           = 303
	StatusNotModified        = 304
	StatusTemporaryRedirect  = 307
	StatusPermanentRedirect  = 308
	StatusBadRequest         = 400
	StatusUnauthorized       = 401
	StatusForbidden          = 403
	StatusNotFound           = 404
	StatusMethodNotAllowed   = 405
	StatusRequestTimeout     = 408
	StatusLengthRequired     = 411
	StatusPreconditionFailed = 412
	StatusContentTooLarge    = 413
	StatusURITooLong         = 414
	StatusExpectationFailed  = 417
	StatusHeaderTooLarge     = 431
	StatusInternalError      = 500
	StatusNotImplemented     = 501
	StatusBadGateway         = 502
	StatusServiceUnavailable = 503
	StatusGatewayTimeout     = 504
	StatusHTTPVersionNotSup  = 505
)

// Protocol errors. A parse error closes the connection (possibly after a
// 400/431 reply); they are not recoverable on the same connection.
var (
	ErrBadRequest        = errors.New("uhttp: bad request")
	ErrURITooLong        = errors.New("uhttp: request URI too long")
	ErrHeaderTooLarge    = errors.New("uhttp: header section too large")
	ErrTooManyHeaders    = errors.New("uhttp: too many headers")
	ErrSmuggling         = errors.New("uhttp: ambiguous message framing (possible smuggling)")
	ErrBodyTooLarge      = errors.New("uhttp: body too large")
	ErrChunked           = errors.New("uhttp: malformed chunked encoding")
	ErrExpectationFailed = errors.New("uhttp: unsupported expectation")
	ErrHeaderTimeout     = errors.New("uhttp: header timeout")
	ErrBodyTimeout       = errors.New("uhttp: body timeout")
	ErrIdleTimeout       = errors.New("uhttp: idle timeout")
	ErrUnsupported             = errors.New("uhttp: unsupported")
	ErrHTTPVersionNotSupported = errors.New("uhttp: HTTP version not supported")
	ErrContentLength           = errors.New("uhttp: wrote more than the declared Content-Length")

	// ErrAbortHandler is a sentinel panic value to abort a handler silently
	// (closing the connection without logging a stack trace). It aliases
	// net/http.ErrAbortHandler so native handlers, AdaptHandler, and
	// middleware.Recover share the same sentinel.
	ErrAbortHandler = http.ErrAbortHandler
)

// TrailerPrefix is a magic prefix for ResponseWriter.Header keys signaling
// that the entry is a response trailer rather than a response header, for
// trailers whose names are not known before headers are written. It aliases
// net/http.TrailerPrefix.
const TrailerPrefix = http.TrailerPrefix

// statusText maps the common codes to their reason phrases without allocation.
func statusText(code int) string {
	switch code {
	case 100:
		return "Continue"
	case 101:
		return "Switching Protocols"
	case 103:
		return "Early Hints"
	case 200:
		return "OK"
	case 204:
		return "No Content"
	case 301:
		return "Moved Permanently"
	case 302:
		return "Found"
	case 303:
		return "See Other"
	case 304:
		return "Not Modified"
	case 307:
		return "Temporary Redirect"
	case 308:
		return "Permanent Redirect"
	case 400:
		return "Bad Request"
	case 401:
		return "Unauthorized"
	case 403:
		return "Forbidden"
	case 404:
		return "Not Found"
	case 405:
		return "Method Not Allowed"
	case 408:
		return "Request Timeout"
	case 411:
		return "Length Required"
	case 412:
		return "Precondition Failed"
	case 413:
		return "Content Too Large"
	case 414:
		return "URI Too Long"
	case 417:
		return "Expectation Failed"
	case 431:
		return "Request Header Fields Too Large"
	case 500:
		return "Internal Server Error"
	case 501:
		return "Not Implemented"
	case 502:
		return "Bad Gateway"
	case 503:
		return "Service Unavailable"
	case 504:
		return "Gateway Timeout"
	case 505:
		return "HTTP Version Not Supported"
	}
	return ""
}
