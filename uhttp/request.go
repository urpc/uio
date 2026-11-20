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
	"context"
	"io"
	"net/netip"
	"os"

	"github.com/urpc/uio"
)

// Request is a parsed HTTP request. Header fields and URI alias the
// connection's head buffer and stay valid for the duration of the handler
// call; copy anything retained beyond it. The zero value is not usable —
// requests are produced by the server.
type Request struct {
	Method          string         // canonical method token
	URI             URI            // parsed request-target
	ProtoMajor      int            // 1
	ProtoMinor      int            // 0 or 1
	Header          Header         // request headers (aliased, zero-copy)
	Body            io.Reader      // streaming body; http.NoBody when none
	Trailer         Header         // chunked trailers, valid after Body is drained
	RemoteAddr      netip.AddrPort // client address
	ContentLength   int64          // declared length, -1 when unknown
	Chunked         bool           // Transfer-Encoding: chunked
	ExpectContinue  bool           // Expect: 100-continue
	Close           bool           // Connection: close (or HTTP/1.0 without keep-alive)
	Upgrade         bool           // Connection: upgrade
	UpgradeProtocol string         // Upgrade header's first protocol token

	head []byte // raw head block (zero-copy), valid for the handler call

	ctx context.Context

	async *asyncState // non-nil for async-dispatched requests (zero-copy receive)
}

// Context returns the request's context, cancelled when the connection closes.
func (r *Request) Context() context.Context {
	if r.ctx == nil {
		return context.Background()
	}
	return r.ctx
}

// RawHead returns the raw request head block (request line + headers, ending in
// CRLFCRLF) as a zero-copy view, valid for the duration of the handler call. A
// protocol handoff re-parses it natively (e.g. uws.UpgradeConn) without copying
// the headers into a net/http request.
func (r *Request) RawHead() []byte { return r.head }

// hasBody reports whether the request framing carries a body.
func (r *Request) hasBody() bool {
	return r.Chunked || r.ContentLength > 0
}

// emptyBody is a shared zero-allocation io.ReadCloser for bodyless requests
// (avoids a bytes.NewReader + io.NopCloser allocation per request).
type emptyBody struct{}

func (emptyBody) Read([]byte) (int, error) { return 0, io.EOF }
func (emptyBody) Close() error             { return nil }

var noBody io.ReadCloser = emptyBody{}

// ReceiveFile receives the request body into dst zero-copy (splice on Linux),
// for large uploads. It must be called from an async handler (Options.Executor)
// before reading Body, and only for content-length bodies. It takes over the
// connection's reads (pull mode); the connection closes after the response, so
// keep-alive does not apply to a spliced request. On a sync handler it falls
// back to a buffered copy.
func (r *Request) ReceiveFile(dst *os.File) (int64, error) {
	return r.spliceTo(dst)
}

// SpliceTo receives the request body into dst (a file or another connection)
// zero-copy where the platform supports it; see ReceiveFile for the constraints.
func (r *Request) SpliceTo(dst io.Writer) (int64, error) {
	return r.spliceTo(dst)
}

func (r *Request) spliceTo(dst io.Writer) (int64, error) {
	a := r.async
	if a == nil || r.Chunked {
		// Sync path or chunked: buffered copy (not zero-copy).
		return io.Copy(dst, r.Body)
	}
	if !a.spliceClaim.CompareAndSwap(false, true) {
		return 0, ErrUnsupported // body already claimed/read
	}
	a.wake() // tell the turn to stop streaming
	<-a.spliceReady
	// Flush bytes the turn already buffered before the claim.
	a.body.mu.Lock()
	buffered := a.body.buf
	a.body.buf = nil
	a.body.mu.Unlock()
	var n1 int64
	if len(buffered) > 0 {
		n, err := dst.Write(buffered)
		n1 = int64(n)
		if err != nil {
			return n1, err
		}
	}
	// Splice the remainder straight from the connection (zero-copy, pull mode).
	n2, err := uio.Splice(context.Background(), dst, a.conn, a.remaining)
	a.spliced.Store(true)
	return n1 + n2, err
}
