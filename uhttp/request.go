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

	bodyClaim bool // ReceiveFile/SpliceTo claim the body once (handler goroutine only)
}

// reset clears per-request fields before parseHead while preserving the
// pooled Header/Trailer backing slices and avoiding zeroing fields parseHead
// immediately overwrites.
func (r *Request) reset(remote netip.AddrPort) {
	r.Body = nil
	r.RemoteAddr = remote
	r.ContentLength = 0
	r.Chunked = false
	r.ExpectContinue = false
	r.Close = false
	r.Upgrade = false
	r.UpgradeProtocol = ""
	r.head = nil
	r.ctx = nil
	r.bodyClaim = false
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

func (emptyBody) Read([]byte) (int, error)          { return 0, io.EOF }
func (emptyBody) WriteTo(io.Writer) (int64, error)  { return 0, nil }
func (emptyBody) Close() error                      { return nil }

var _ io.WriterTo = emptyBody{}

var noBody io.ReadCloser = emptyBody{}

// ReceiveFile copies the request body into dst, draining the body stream. It
// claims the body once: a second ReceiveFile or SpliceTo, or a read after it,
// finds the body spent. The bytes pass through memory; an async handler's body
// streams in as it is copied, so a body of any length needs only the stream
// window. For incremental reads use Body directly.
func (r *Request) ReceiveFile(dst *os.File) (int64, error) {
	return r.spliceTo(dst)
}

// SpliceTo copies the request body into dst (a file or another writer),
// draining the body stream; see ReceiveFile for the single-claim contract.
func (r *Request) SpliceTo(dst io.Writer) (int64, error) {
	return r.spliceTo(dst)
}

func (r *Request) spliceTo(dst io.Writer) (int64, error) {
	if r.bodyClaim {
		return 0, ErrUnsupported // body already claimed
	}
	r.bodyClaim = true
	return io.Copy(dst, r.Body)
}
