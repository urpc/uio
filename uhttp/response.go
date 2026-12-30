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
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/urpc/uio"
	"github.com/urpc/uio/internal/peeraddr"
	"github.com/urpc/uio/internal/readcontrol"
	"github.com/urpc/uio/internal/userdata"
	"github.com/urpc/uio/internal/writecontrol"
)

// ResponseWriter is the handler's response sink. The first Write (or an
// explicit WriteHeader followed by Flush) sends the status line and headers;
// body framing (Content-Length, chunked, or close-delimited) is chosen
// automatically. HEAD and 1xx/204/304 responses suppress the body.
type ResponseWriter interface {
	Header() *Header
	WriteHeader(status int)
	// Write sends body bytes. Writes wait while more than 1 MiB of the
	// response — or the MaxOutboundBuffered of Events(), when that is smaller —
	// is queued on the connection, so a slow client paces the handler; the wait
	// ends with an error once the connection closes, as it does when
	// WriteTimeout cuts a client that stopped reading.
	Write([]byte) (int, error)
	WriteString(string) (int, error)
	Flush() error
	Status() int
	// SendFile writes a file region, with sendfile(2) on a plain native
	// socket and lazy pooled chunk streaming on layered or stdio connections;
	// regular files are admitted whole while the queue is under
	// MaxOutboundBuffered, and waits for room as in Write. Unsized/synthetic
	// files longer than the queue room stream in pieces.
	SendFile(file *os.File, offset, count int64) (int64, error)
	// WriteShared writes a shared read-only buffer zero-copy, waiting for room
	// as in Write.
	WriteShared(sb *uio.SharedBuffer) (int, error)
	// Hijack takes over the raw connection (Upgrade / CONNECT handoff); the
	// server stops driving it afterwards. To prevent use-after-recycle bugs on
	// long-lived upgraded connections, uhttp retires the request's head buffer
	// to GC instead of recycling it back to the pool; however, retaining an
	// uncloned header/URI string will keep the entire ~1 KiB head buffer alive
	// for that connection's lifetime (use strings.Clone or Request.Clone when
	// storing fields long-term across many connections).
	Hijack() (uio.Conn, error)
	// SwitchProtocols answers 101 Switching Protocols for an Upgrade request
	// (RFC 9110 §7.8) and hands over the raw connection, which then speaks the
	// named protocol. Must be called before WriteHeader or any write on an
	// Upgrade request; otherwise returns ErrUnsupported.
	SwitchProtocols(protocol string) (uio.Conn, error)
}

type responseWriter struct {
	conn        uio.Conn
	direct      writecontrol.DirectSender // non-nil on native sockets and single-layer DirectLayerWriter stacks
	layered     bool                      // true on layered connections (16 KiB TLS record coalescing)
	useOwned    bool                      // true on plain stdio connections without DirectSender
	req         *Request
	hc          *httpConn // owning connection
	window      int       // outbound backpressure window (0 = unbounded); writeGate allocated lazily on stall
	header      Header
	status      int
	wroteHeader bool
	chunked     bool
	hasCL       bool
	contentLen  int64
	wrote       int64
	noBody      bool
	hijacked    bool
	interimSent   bool        // a 1xx interim response was sent; final still pending
	headPending   bool        // head serialized but not yet sent (coalesce with body)
	autoCL        bool        // buffering small unsized response to infer Content-Length on finish
	customReadDL  bool        // handler called ResponseController.SetReadDeadline on this request
	customWriteDL bool        // handler called ResponseController.SetWriteDeadline on this request
	autoHeadEnd   int         // end of serialized headers before autoCLGap in w.buf
	buf           []byte      // active head/chunk serialization buffer
	baseBuf       []byte      // fallback reusable buffer when ownedBuf is transferred or absent
	ownedBuf      *uio.Buffer // pooled outbound buffer backing w.buf on off-turn async writes
	batch         *[]byte     // non-nil while coalescing pipelined batch responses
	batchTrailing []byte      // unconsumed trailing pipelined bytes in a.head if Hijack() runs mid-batch
	vec           [4][]byte   // chunk write vector (header, body, CRLF), reused
	writeErr      error       // first sticky transport write error; aborts further writes/finish
}

// asyncCoalesceCap bounds the response bytes coalesced into w.buf before
// Flush/finish: 4.5 KiB on plain native sockets (where larger bodies use
// zero-copy WritevDirect) and 16 KiB on layered/stdio sockets (matching one
// TLS record so headers+body coalesce before encryption).
const (
	asyncCoalesceCap        = 4<<10 + 512
	asyncLayeredCoalesceCap = 16 << 10
	// autoCLMax bounds the response body buffered before inferring Content-Length
	// at finish() (matching net/http's automatic Content-Length for small replies).
	autoCLMax = 4 << 10
	// autoCLGap reserves exact space for "Transfer-Encoding: chunked\r\n\r\n" (30B),
	// which also fits "Content-Length: 4096\r\n\r\n" (24B) without moving the head.
	autoCLGap = len("Transfer-Encoding: chunked\r\n\r\n")
)

func (w *responseWriter) coalesceCap() int {
	if w.window <= 0 {
		if w.layered || w.direct == nil {
			return asyncLayeredCoalesceCap
		}
		return asyncCoalesceCap
	}
	if w.layered || w.direct == nil {
		return min(asyncLayeredCoalesceCap, w.window)
	}
	return min(asyncCoalesceCap, w.window)
}

func (w *responseWriter) writePiece() int {
	if w.window <= 0 {
		return responseWindow / 2
	}
	return max(w.window/2, 1)
}

func (w *responseWriter) waitForRoom(n int) error {
	if w.window <= 0 || w.hc == nil {
		return nil
	}
	need := min(n, w.window)
	if w.conn.OutboundBuffered()+need <= w.window {
		if w.hc.closedFlag.Load() {
			return net.ErrClosed
		}
		return nil
	}
	return w.hc.ensureWriteGate().wait(w.conn, n)
}

func (w *responseWriter) releaseOwned() {
	if ob := w.ownedBuf; ob != nil {
		w.ownedBuf = nil
		w.buf = w.baseBuf[:0]
		uio.ReleaseBuffer(ob)
	}
}

func (w *responseWriter) ensureOwnedCap(need int) {
	if w.ownedBuf == nil || need <= cap(w.buf) {
		return
	}
	nb := uio.AcquireBuffer(need)
	dst := nb.AvailableBuffer()[:len(w.buf)]
	copy(dst, w.buf)
	uio.ReleaseBuffer(w.ownedBuf)
	w.ownedBuf = nb
	w.buf = dst
}

func (w *responseWriter) recordWriteErr(err error) error {
	if err != nil && w.writeErr == nil {
		w.writeErr = err
	}
	return err
}

func (w *responseWriter) connClosing() bool {
	if w.hc != nil && w.hc.closedFlag.Load() {
		return true
	}
	if w.direct != nil {
		return w.direct.WriteState()&(writecontrol.StateClosing|writecontrol.StateClosed) != 0
	}
	if s, ok := writecontrol.StateOf(w.conn); ok {
		return s&(writecontrol.StateClosing|writecontrol.StateClosed) != 0
	}
	return w.conn.State()&(uio.StateClosing|uio.StateClosed) != 0
}

// writeBuf sends w.buf, using DirectSender on plain native sockets (zero pool
// churn, zero write-turn hop) or transferring ownedBuf zero-copy via WriteOwned.
func (w *responseWriter) writeBuf() (int, error) {
	if w.direct != nil {
		if n, ok, err := w.direct.WriteDirect(w.buf); ok {
			return n, w.recordWriteErr(err)
		}
		n, err := w.conn.Write(w.buf)
		return n, w.recordWriteErr(err)
	}
	if ob := w.ownedBuf; ob != nil {
		w.ownedBuf = nil
		b := w.buf
		w.buf = w.baseBuf[:0]
		if len(b) > 0 && unsafe.SliceData(b) == unsafe.SliceData(ob.AvailableBuffer()) {
			ob.CommitWrite(len(b))
			n, err := w.conn.WriteOwned(ob)
			if errors.Is(err, uio.ErrOutboundOverflow) {
				uio.ReleaseBuffer(ob)
			}
			return n, w.recordWriteErr(err)
		}
		uio.ReleaseBuffer(ob)
		n, err := w.conn.Write(b)
		return n, w.recordWriteErr(err)
	}
	n, err := w.conn.Write(w.buf)
	return n, w.recordWriteErr(err)
}

func (w *responseWriter) writeSlice(p []byte) (int, error) {
	if w.direct != nil {
		if n, ok, err := w.direct.WriteDirect(p); ok {
			return n, w.recordWriteErr(err)
		}
	}
	n, err := w.conn.Write(p)
	return n, w.recordWriteErr(err)
}

func (w *responseWriter) writeVec(vec [][]byte) (int, error) {
	if w.direct != nil {
		if n, ok, err := w.direct.WritevDirect(vec); ok {
			return n, w.recordWriteErr(err)
		}
	}
	n, err := w.conn.Writev(vec)
	return n, w.recordWriteErr(err)
}

func (w *responseWriter) batchCap() int {
	if w.window > 0 {
		return min(asyncLayeredCoalesceCap, w.window)
	}
	return asyncLayeredCoalesceCap
}

// flushBatch sends any pipelined responses accumulated in *w.batch so wire
// ordering is preserved before a direct write, explicit Flush, SendFile, or
// protocol handoff.
func (w *responseWriter) flushBatch() error {
	if w.batch == nil || len(*w.batch) == 0 {
		return nil
	}
	b := *w.batch
	*w.batch = b[:0]
	if w.writeErr != nil {
		return w.writeErr
	}
	if w.direct != nil && !w.layered && (w.window <= 0 || len(b) <= w.window) {
		if _, ok, err := w.direct.WriteDirect(b); ok {
			return w.recordWriteErr(err)
		}
	}
	if w.window > 0 {
		if err := w.waitForRoom(len(b)); err != nil {
			return w.recordWriteErr(err)
		}
	}
	_, err := w.writeSlice(b)
	return err
}

// flushHead sends the serialized head (and any coalesced body bytes) if still
// pending, respecting the async write gate when present.
func (w *responseWriter) flushHead() error {
	if w.writeErr != nil {
		return w.writeErr
	}
	if !w.headPending {
		return nil
	}
	if w.batch != nil {
		w.headPending = false
		capLimit := w.batchCap()
		if len(w.buf) > capLimit {
			if err := w.flushBatch(); err != nil {
				w.releaseOwned()
				return err
			}
			if w.window > 0 {
				if err := w.waitForRoom(len(w.buf)); err != nil {
					w.releaseOwned()
					return w.recordWriteErr(err)
				}
			}
			_, err := w.writeBuf()
			return err
		}
		if len(*w.batch)+len(w.buf) > capLimit {
			if err := w.flushBatch(); err != nil {
				w.releaseOwned()
				return err
			}
		}
		*w.batch = append(*w.batch, w.buf...)
		return nil
	}
	w.headPending = false
	if w.direct != nil && !w.layered && (w.window <= 0 || len(w.buf) <= w.window) {
		if _, ok, err := w.direct.WriteDirect(w.buf); ok {
			return w.recordWriteErr(err)
		}
	}
	if w.window > 0 {
		if err := w.waitForRoom(len(w.buf)); err != nil {
			w.releaseOwned()
			return w.recordWriteErr(err)
		}
	}
	_, err := w.writeBuf()
	return err
}

// flushHeadWire sends a pending head directly to the wire (also flushing any
// prior batched responses) so subsequent direct body/chunk writes never
// overtake buffered headers or violate MaxOutboundBuffered accounting.
func (w *responseWriter) flushHeadWire() error {
	if err := w.flushHead(); err != nil {
		return err
	}
	return w.flushBatch()
}

// resetAsync resets per-request fields for a reused connection whose
// connection-scoped fields (hc, conn, req, direct, layered, useOwned) were
// bound once in acquireAsyncState.
func (w *responseWriter) resetAsync(buf []byte, window int) {
	if w.ownedBuf != nil {
		w.releaseOwned()
	}
	w.header.reset()
	w.status = 0
	w.wroteHeader = false
	w.chunked = false
	w.hasCL = false
	w.contentLen = 0
	w.wrote = 0
	w.noBody = false
	w.hijacked = false
	w.interimSent = false
	w.headPending = false
	w.autoCL = false
	w.customReadDL = false
	w.customWriteDL = false
	w.autoHeadEnd = 0
	w.writeErr = nil
	w.batch = nil
	w.batchTrailing = nil
	w.window = window
	w.baseBuf = buf[:0]
	w.buf = buf[:0]
}

func (w *responseWriter) Header() *Header { return &w.header }
func (w *responseWriter) Status() int     { return w.status }

// uncommittedEmpty reports whether the handler neither called WriteHeader nor
// buffered any response body bytes yet.
func (w *responseWriter) uncommittedEmpty() bool {
	if w.wroteHeader || w.status != 0 || w.headPending || w.wrote > 0 {
		return false
	}
	if w.autoCL && len(w.buf) > w.autoHeadEnd+autoCLGap {
		return false
	}
	return true
}

// discardAutoCL drops an uncommitted autoCL buffer that has not been flushed to
// the wire so finishRequest can emit a protocol/limit error response when the
// streamed request body faulted before completion.
func (w *responseWriter) discardAutoCL() {
	w.releaseOwned()
	w.autoCL = false
	w.autoHeadEnd = 0
	w.wroteHeader = false
	w.headPending = false
	w.status = 0
	w.wrote = 0
	w.buf = w.baseBuf[:0]
}

// discardPendingChunked drops a pending chunked head + coalesced chunks that
// have not been flushed to the wire yet, also clearing any Transfer-Encoding
// header ensureHeader added automatically.
func (w *responseWriter) discardPendingChunked() {
	w.releaseOwned()
	w.header.Del("Transfer-Encoding")
	w.chunked = false
	w.wroteHeader = false
	w.headPending = false
	w.status = 0
	w.wrote = 0
	w.buf = w.baseBuf[:0]
}

func (w *responseWriter) WriteHeader(status int) {
	if w.wroteHeader || w.status != 0 || w.hijacked {
		return // the final status is already committed or connection was hijacked
	}
	if status >= 100 && status < 200 && status != StatusSwitchingProtocols {
		// An interim 1xx (e.g. 103 Early Hints) is sent at once and does not
		// commit the final response (RFC 9110 §15.2).
		w.sendInterim(status)
		return
	}
	w.status = status
}

// sendInterim writes a 1xx informational response with the current headers and
// leaves the writer open for the final response.
func (w *responseWriter) sendInterim(status int) {
	if w.batch != nil {
		if err := w.flushBatch(); err != nil {
			return
		}
	}
	b := w.buf[:0]
	b = append(b, "HTTP/1.1 "...)
	b = strconv.AppendInt(b, int64(status), 10)
	b = append(b, ' ')
	b = append(b, statusText(status)...)
	b = append(b, crlf...)
	for key, value := range w.header.All() {
		b = appendSanitizedHeader(b, key, value)
	}
	b = append(b, crlf...)
	_, _ = w.conn.Write(b)
	w.buf = b[:0]
	w.interimSent = true
}

func (w *responseWriter) WriteString(s string) (int, error) {
	return w.Write(s2b(s))
}

func (w *responseWriter) Write(p []byte) (int, error) {
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	if !w.wroteHeader {
		if (w.header.flags&(hdrHasCL|hdrHasTE|hdrHasTrailer) == 0 || w.header.flags&hdrDeleted != 0) && w.tryBeginAutoCL(p) {
			return len(p), nil
		}
		if err := w.ensureHeader(); err != nil {
			return 0, err
		}
	} else if w.autoCL {
		bodyLen := len(w.buf) - (w.autoHeadEnd + autoCLGap)
		if bodyLen+len(p) <= autoCLMax &&
			(w.window <= 0 || len(w.buf)+len(p) <= w.window) &&
			!w.connClosing() {
			if w.ownedBuf != nil {
				w.ensureOwnedCap(len(w.buf) + len(p))
			}
			w.buf = append(w.buf, p...)
			w.wrote += int64(len(p))
			return len(p), nil
		}
		if err := w.commitAutoChunked(); err != nil {
			return 0, err
		}
	}
	if w.noBody {
		return len(p), nil // suppress body, report accepted; head flushes on Flush/finish
	}
	if w.chunked {
		return w.writeChunk(p)
	}
	if w.hasCL && w.wrote+int64(len(p)) > w.contentLen {
		return 0, ErrContentLength // excess bytes would desync intermediaries
	}
	return w.writeGated(p)
}

// writeGated sends p in pieces of half the gate's window, each once the
// connection's output has room for it, the first still sharing a write with a
// pending head when both fit the window. Small responses stay coalesced in
// w.buf until Flush, overflow, or finish.
func (w *responseWriter) writeGated(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if w.headPending && !w.connClosing() {
		limit := w.coalesceCap()
		if need := len(w.buf) + len(p); need <= limit {
			if w.ownedBuf != nil {
				w.ensureOwnedCap(need)
			}
			w.buf = append(w.buf, p...)
			w.wrote += int64(len(p))
			return len(p), nil
		}
	}
	if w.batch != nil {
		if err := w.flushBatch(); err != nil {
			return 0, err
		}
	}
	written := 0
	for len(p) > 0 {
		piece := p[:min(len(p), w.writePiece())]
		if w.headPending {
			head := len(w.buf)
			if w.window > 0 && head+len(piece) > w.window {
				if err := w.flushHeadWire(); err != nil {
					return written, err
				}
				continue
			}
			if err := w.waitForRoom(head + len(piece)); err != nil {
				return written, w.recordWriteErr(err)
			}
			w.headPending = false
			if len(piece) <= 384 {
				if w.ownedBuf != nil {
					w.ensureOwnedCap(len(w.buf) + len(piece))
				}
				w.buf = append(w.buf, piece...)
				n, err := w.writeBuf()
				n = max(n-head, 0)
				written += n
				w.wrote += int64(n)
				if err != nil {
					return written, err
				}
				p = p[len(piece):]
				continue
			}
			w.vec[0], w.vec[1] = w.buf, piece
			n, err := w.writeVec(w.vec[:2])
			w.releaseOwned()
			n = max(n-head, 0)
			written += n
			w.wrote += int64(n)
			if err != nil {
				return written, err
			}
			p = p[len(piece):]
			continue
		}
		if err := w.waitForRoom(len(piece)); err != nil {
			return written, w.recordWriteErr(err)
		}
		n, err := w.writeSlice(piece)
		written += n
		w.wrote += int64(n)
		if err != nil {
			return written, err
		}
		p = p[len(piece):]
	}
	return written, nil
}

func (w *responseWriter) armFlushDeadline(err error) error {
	if err == nil && w.hc != nil && !w.hijacked &&
		w.hc.srv.opts.writeTimeout() > 0 && w.hc.wdAt.Load() == 0 && w.conn.OutboundBuffered() > 0 {
		w.hc.armWriteDeadline()
	}
	return err
}

func (w *responseWriter) Flush() error {
	if w.writeErr != nil {
		return w.writeErr
	}
	if w.interimSent && !w.wroteHeader && w.status == 0 {
		// Only an interim 1xx has been sent: flush it without committing a
		// final response.
		return w.armFlushDeadline(w.recordWriteErr(w.conn.Flush()))
	}
	if w.autoCL {
		if err := w.commitAutoChunked(); err != nil {
			return err
		}
		if err := w.flushHead(); err != nil {
			return err
		}
		return w.armFlushDeadline(w.flushBatch())
	}
	if err := w.ensureHeader(); err != nil {
		return err
	}
	if err := w.flushHead(); err != nil {
		return err
	}
	return w.armFlushDeadline(w.flushBatch())
}

func (w *responseWriter) SendFile(file *os.File, offset, count int64) (int64, error) {
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	if w.autoCL {
		if err := w.commitAutoChunked(); err != nil {
			return 0, err
		}
	}
	if err := w.ensureHeader(); err != nil {
		return 0, err
	}
	if w.noBody {
		return max(count, 0), nil
	}
	if w.chunked {
		return 0, ErrUnsupported // zero-copy sendfile cannot chunk-frame; set Content-Length
	}
	if w.hasCL {
		rem := w.contentLen - w.wrote
		if count >= 0 {
			if count > rem {
				return 0, ErrContentLength
			}
		} else if file != nil {
			if fi, err := file.Stat(); err == nil && fi.Mode().IsRegular() {
				off := offset
				if off < 0 {
					if cur, serr := file.Seek(0, io.SeekCurrent); serr == nil {
						off = cur
					}
				}
				if off >= 0 && fi.Size()-off > rem {
					return 0, ErrContentLength
				}
			}
		}
	}
	if err := w.flushHead(); err != nil {
		return 0, err
	}
	if err := w.flushBatch(); err != nil {
		return 0, err
	}
	if w.window > 0 {
		// The range waits for room as a write does, so calls in a row cannot
		// pile ranges up in the queue; one longer than the window, or running
		// to the file's end, waits for the queue to drain.
		room := w.window
		if count >= 0 && count < int64(room) {
			room = int(count)
		}
		if err := w.waitForRoom(room); err != nil {
			return 0, w.recordWriteErr(err)
		}
	}
	n, err := uio.SendFile(w.conn, file, offset, count)
	if w.window > 0 && n == 0 && count < 0 && errors.Is(err, uio.ErrOutboundOverflow) {
		// An unsized or synthetic file (whose length fstat cannot report)
		// cannot be lazily ranged and exceeds the queue room: an async
		// handler waits for room and streams it in pieces.
		return w.sendFileStreamPieces(file, offset)
	}
	w.wrote += n
	return n, w.recordWriteErr(err)
}

// ReadFrom implements io.ReaderFrom on the concrete responseWriter (without
// widening the public ResponseWriter interface) so io.CopyN / io.LimitReader
// over regular *os.File sources — including net/http.ServeContent via
// AdaptHandler — fast-path through SendFile when the response is not chunked.
func (w *responseWriter) ReadFrom(r io.Reader) (int64, error) {
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	file, limit := fileOf(r)
	if file == nil {
		return io.Copy(responseWriterOnly{w}, r)
	}
	fi, err := file.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return io.Copy(responseWriterOnly{w}, r)
	}
	off, err := file.Seek(0, io.SeekCurrent)
	if err != nil {
		return io.Copy(responseWriterOnly{w}, r)
	}
	rem := fi.Size() - off
	if rem <= 0 {
		return 0, nil
	}
	want := rem
	if limit != nil {
		if limit.N <= 0 {
			return 0, nil
		}
		if limit.N < want {
			want = limit.N
		}
	}
	// Only take the SendFile fast path when Content-Length (or an already
	// committed non-chunked head) is present; otherwise fall through to Write so
	// small files can still infer automatic Content-Length instead of forcing chunked.
	if w.autoCL || (!w.wroteHeader && w.header.Get("Content-Length") == "") {
		return io.Copy(responseWriterOnly{w}, r)
	}
	if err := w.ensureHeader(); err != nil {
		return 0, err
	}
	if w.noBody || w.chunked {
		return io.Copy(responseWriterOnly{w}, r)
	}
	if w.hasCL && w.wrote+want > w.contentLen {
		return 0, ErrContentLength
	}
	n, err := w.SendFile(file, -1, want)
	if limit != nil {
		limit.N -= n
	}
	return n, err
}

func fileOf(r io.Reader) (*os.File, *io.LimitedReader) {
	switch v := r.(type) {
	case *os.File:
		return v, nil
	case *io.LimitedReader:
		if f, ok := v.R.(*os.File); ok {
			return f, v
		}
	}
	return nil, nil
}

// responseWriterOnly hides ReadFrom so fallback io.Copy writes through Write.
type responseWriterOnly struct{ io.Writer }

var _ io.ReaderFrom = (*responseWriter)(nil)

// sendFileStreamPieces reads an unsized or synthetic file to EOF in gated
// pooled pieces, keeping SendFile's offset/seek contract.
func (w *responseWriter) sendFileStreamPieces(file *os.File, offset int64) (sent int64, err error) {
	fromPosition := offset < 0
	pos := offset
	if fromPosition {
		pos, err = file.Seek(0, io.SeekCurrent)
		if err != nil {
			return 0, err
		}
	}
	defer func() {
		if fromPosition && sent > 0 {
			_, _ = file.Seek(pos+sent, io.SeekStart)
		}
		w.wrote += sent
	}()
	piece := w.writePiece()
	for {
		buf := uio.AcquireBuffer(piece)
		n, rerr := file.ReadAt(buf.AvailableBuffer()[:piece], pos+sent)
		if n > 0 {
			buf.CommitWrite(n)
			if err = w.waitForRoom(n); err != nil {
				uio.ReleaseBuffer(buf)
				return sent, err
			}
			nw, werr := w.conn.WriteOwned(buf)
			if errors.Is(werr, uio.ErrOutboundOverflow) {
				uio.ReleaseBuffer(buf)
			}
			sent += int64(nw)
			if werr != nil {
				return sent, werr
			}
		} else {
			uio.ReleaseBuffer(buf)
		}
		if rerr == io.EOF || (rerr == nil && n == 0) {
			return sent, nil
		}
		if rerr != nil {
			return sent, rerr
		}
	}
}

func (w *responseWriter) WriteShared(sb *uio.SharedBuffer) (int, error) {
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	if sb == nil {
		return 0, nil
	}
	if w.autoCL {
		if err := w.commitAutoChunked(); err != nil {
			return 0, err
		}
	}
	if err := w.ensureHeader(); err != nil {
		return 0, err
	}
	if w.noBody {
		return sb.Len(), nil
	}
	if w.chunked {
		return 0, ErrUnsupported // zero-copy shared write cannot chunk-frame; set Content-Length
	}
	if w.hasCL && w.wrote+int64(sb.Len()) > w.contentLen {
		return 0, ErrContentLength
	}
	if err := w.flushHead(); err != nil {
		return 0, err
	}
	if err := w.flushBatch(); err != nil {
		return 0, err
	}
	if w.window > 0 {
		if err := w.waitForRoom(sb.Len()); err != nil {
			return 0, w.recordWriteErr(err)
		}
	}
	n, err := uio.WriteShared(w.conn, sb)
	w.wrote += int64(n)
	return n, w.recordWriteErr(err)
}

func (w *responseWriter) Hijack() (uio.Conn, error) {
	if w.wroteHeader || w.status != 0 || w.hijacked {
		return nil, ErrUnsupported
	}
	if w.hc != nil && w.hc.srv.shuttingDown.Load() {
		return nil, http.ErrServerClosed
	}
	if w.req != nil {
		if a := w.req.async; a != nil && a.body != nil && !a.consumed.Load() {
			return nil, ErrUnsupported
		}
	}
	if err := w.flushBatch(); err != nil {
		return nil, err
	}
	if w.hc != nil && !w.hc.claimHandoff() {
		return nil, net.ErrClosed
	}
	conn := w.finishHijack()
	if len(w.batchTrailing) > 0 {
		prefix := append([]byte(nil), w.batchTrailing...)
		w.batchTrailing = nil
		return &hijackPrefixConn{Conn: conn, buf: prefix}, nil
	}
	return conn, nil
}

func (w *responseWriter) SwitchProtocols(protocol string) (uio.Conn, error) {
	if w.wroteHeader || w.headPending || w.status != 0 || w.hijacked || !w.req.Upgrade {
		return nil, ErrUnsupported
	}
	if w.hc != nil && w.hc.srv.shuttingDown.Load() {
		return nil, http.ErrServerClosed
	}
	if w.req != nil {
		if a := w.req.async; a != nil && a.body != nil && !a.consumed.Load() {
			return nil, ErrUnsupported
		}
	}
	if !validToken(s2b(protocol)) {
		return nil, ErrUnsupported // a protocol token, not a header-injection vector
	}
	if err := w.flushBatch(); err != nil {
		return nil, err
	}
	if w.hc != nil && !w.hc.claimHandoff() {
		return nil, net.ErrClosed
	}
	buf := w.buf[:0]
	buf = append(buf, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: "...)
	buf = append(buf, protocol...)
	buf = append(buf, "\r\nConnection: upgrade\r\n\r\n"...)
	if _, err := w.conn.Write(buf); err != nil {
		err = w.recordWriteErr(err)
		if w.hc != nil {
			// claimHandoff() already detached hc from the HTTP registry and
			// timers; close the connection here so a concurrent post-Defer
			// panic cannot leave an unowned socket hanging Shutdown.
			_ = w.conn.Close()
		}
		return nil, err
	}
	return w.finishHijack(), nil
}

// finishHijack marks the response hijacked after claimHandoff() has detached
// the connection from HTTP ownership before returning the raw uio.Conn to the
// new driver. When the request was deferred via Defer(w), deferState is
// intentionally left untouched: ownership of w, r, and any middleware wrappers
// stays with the caller until Deferred.Complete() runs, preventing an async
// Hijack/SwitchProtocols racing ahead of ServeHTTP's return from finalizing or
// recycling wrappers early.
func (w *responseWriter) finishHijack() uio.Conn {
	w.hijacked = true
	w.writeErr = ErrUnsupported
	if w.req != nil && w.req.async != nil {
		if a := w.req.async; a.body != nil {
			a.body.release()
		}
	}
	if w.hc == nil {
		_ = w.conn.SetWriteDeadline(time.Time{})
	}
	return w.conn
}

// hijackPrefixConn preserves unconsumed pipelined bytes that were already
// discarded from hc.conn into a pipeline batch when a non-last request calls
// Hijack(). Zero-sized capability accessors forward off-turn state, backpressure,
// peer-address, and boxed-userdata queries to the underlying connection.
type hijackPrefixConn struct {
	hijackReadAccess
	hijackWriteAccess
	hijackPeerAddrAccess
	hijackUserdataAccess
	uio.Conn
	mu  sync.Mutex
	buf []byte
}

type (
	hijackReadAccess     = readcontrol.Access[hijackPrefixReadGetter]
	hijackWriteAccess    = writecontrol.Access[hijackPrefixWriteGetter]
	hijackPeerAddrAccess = peeraddr.Access[hijackPrefixPeerAddrGetter]
	hijackUserdataAccess = userdata.Access[hijackPrefixUserdataSetter]
)

type hijackPrefixReadGetter struct{}

func (hijackPrefixReadGetter) GetReadControl(source any) *readcontrol.Control {
	if c, ok := source.(*hijackPrefixConn); ok {
		return readcontrol.ControlOf(c.Conn)
	}
	return nil
}

type hijackPrefixWriteGetter struct{}

func (hijackPrefixWriteGetter) GetWriteControl(source any) *writecontrol.Control {
	if c, ok := source.(*hijackPrefixConn); ok {
		return writecontrol.ControlOf(c.Conn)
	}
	return nil
}

func (hijackPrefixWriteGetter) GetDirectSender(source any) writecontrol.DirectSender {
	if c, ok := source.(*hijackPrefixConn); ok {
		return writecontrol.DirectSenderOf(c.Conn)
	}
	return nil
}

func (hijackPrefixWriteGetter) GetWriteState(source any) (writecontrol.StateBits, bool) {
	if c, ok := source.(*hijackPrefixConn); ok {
		return writecontrol.StateOf(c.Conn)
	}
	return 0, false
}

type hijackPrefixPeerAddrGetter struct{}

func (hijackPrefixPeerAddrGetter) GetPeerAddrPort(source any) (netip.AddrPort, bool) {
	if c, ok := source.(*hijackPrefixConn); ok {
		return peeraddr.RemoteAddrPort(c.Conn)
	}
	return netip.AddrPort{}, false
}

type hijackPrefixUserdataSetter struct{}

func (hijackPrefixUserdataSetter) SetUserdataBox(target any, box *any) bool {
	if c, ok := target.(*hijackPrefixConn); ok {
		return userdata.SetBox(c.Conn, box)
	}
	return false
}

func (c *hijackPrefixConn) Unwrap() uio.Conn { return c.Conn }

func (c *hijackPrefixConn) State() uio.ConnState {
	s := c.Conn.State()
	c.mu.Lock()
	hasPrefix := len(c.buf) > 0
	c.mu.Unlock()
	if hasPrefix {
		s &^= uio.StateReadEnded
	}
	return s
}

func (c *hijackPrefixConn) InboundBuffered() int {
	c.mu.Lock()
	n := len(c.buf)
	c.mu.Unlock()
	return n + c.Conn.InboundBuffered()
}

func (c *hijackPrefixConn) PeekChunk() []byte {
	c.mu.Lock()
	b := c.buf
	c.mu.Unlock()
	if len(b) > 0 {
		return b
	}
	return c.Conn.PeekChunk()
}

func (c *hijackPrefixConn) ReserveInbound(n int) error {
	if n <= 0 {
		return nil
	}
	c.mu.Lock()
	held := len(c.buf)
	if held == 0 {
		c.mu.Unlock()
		return c.Conn.ReserveInbound(n)
	}
	if held >= n {
		c.mu.Unlock()
		return nil
	}
	need := n - held
	if avail := c.Conn.InboundBuffered(); avail > 0 {
		take := min(need, avail)
		tmp := make([]byte, take)
		got, err := c.Conn.Read(tmp)
		if got > 0 {
			c.buf = append(c.buf, tmp[:got]...)
		}
		if err != nil && got == 0 {
			c.mu.Unlock()
			return err
		}
	}
	c.mu.Unlock()
	return nil
}

func (c *hijackPrefixConn) Discard(n int) (int, error) {
	if n == 0 {
		return 0, nil
	}
	if n < 0 {
		c.mu.Lock()
		held := len(c.buf)
		c.buf = nil
		c.mu.Unlock()
		m, err := c.Conn.Discard(-1)
		return held + m, err
	}
	c.mu.Lock()
	if len(c.buf) > 0 {
		take := min(n, len(c.buf))
		c.buf = c.buf[take:]
		if len(c.buf) == 0 {
			c.buf = nil
		}
		c.mu.Unlock()
		if take == n {
			return take, nil
		}
		m, err := c.Conn.Discard(n - take)
		return take + m, err
	}
	c.mu.Unlock()
	return c.Conn.Discard(n)
}

func (c *hijackPrefixConn) Peek(b []byte) []byte {
	c.mu.Lock()
	if len(c.buf) > 0 {
		n := copy(b, c.buf)
		c.mu.Unlock()
		if n == len(b) {
			return b
		}
		tail := c.Conn.Peek(b[n:])
		return b[:n+len(tail)]
	}
	c.mu.Unlock()
	return c.Conn.Peek(b)
}

func (c *hijackPrefixConn) WriteTo(w io.Writer) (int64, error) {
	c.mu.Lock()
	prefix := c.buf
	c.buf = nil
	c.mu.Unlock()
	var total int64
	if len(prefix) > 0 {
		n, err := w.Write(prefix)
		if n < 0 {
			n = 0
		} else if n > len(prefix) {
			n = len(prefix)
		}
		total = int64(n)
		if n < len(prefix) {
			c.mu.Lock()
			if len(c.buf) == 0 {
				c.buf = prefix[n:]
			} else {
				c.buf = append(append([]byte(nil), prefix[n:]...), c.buf...)
			}
			c.mu.Unlock()
			if err == nil {
				err = io.ErrShortWrite
			}
			return total, err
		}
		if err != nil {
			return total, err
		}
	}
	m, err := c.Conn.WriteTo(w)
	return total + m, err
}

func (c *hijackPrefixConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	if len(c.buf) > 0 {
		if len(p) == 0 {
			c.mu.Unlock()
			return 0, nil
		}
		n := copy(p, c.buf)
		c.buf = c.buf[n:]
		if len(c.buf) == 0 {
			c.buf = nil
		}
		c.mu.Unlock()
		return n, nil
	}
	c.mu.Unlock()
	return c.Conn.Read(p)
}

// ensureHeader serializes and sends the head once, choosing body framing.
func (w *responseWriter) ensureHeader() error {
	if w.wroteHeader {
		return nil
	}
	w.wroteHeader = true
	if w.status == 0 {
		w.status = StatusOK
	}
	if w.useOwned && w.batch == nil && w.ownedBuf == nil {
		// On plain stdio connections without DirectSender, serialize into a
		// pooled uio.Buffer so off-turn writes hand it to WriteOwned without
		// CloneBuffer's extra copy. Layered connections (e.g. utls) serialize
		// into the reusable per-conn baseBuf instead since layerNode.WriteOwned
		// transforms and releases pooled buffers anyway.
		ob := uio.AcquireBuffer(512)
		w.ownedBuf = ob
		w.buf = ob.AvailableBuffer()[:0]
	}
	// Single-pass fast path for the common HTTP/1.1 200 OK keep-alive response
	// with a body: builds the wire head while validating framing in one walk
	// over w.header.kv. Special headers (Date, Transfer-Encoding, duplicate or
	// non-plain Content-Length) rewind w.buf and fall back to ensureHeaderSlow.
	if w.status == StatusOK && !w.req.Close && w.req.ProtoMinor == 1 && w.req.Method != MethodHead {
		if w.ensureHeaderFastOK() {
			return nil
		}
	}
	return w.ensureHeaderSlow()
}

func (w *responseWriter) ensureHeaderFastOK() bool {
	var head string
	if s := coarseState.Load(); s != nil {
		head = s.okDate
	} else {
		head = loadCachedDate().okDate
	}
	b := append(w.buf[:0], head...)
	var hasCL bool
	for i := range w.header.kv {
		k := w.header.kv[i].key
		v := w.header.kv[i].value
		switch k {
		case "Content-Type":
			switch v {
			case "text/plain":
				b = append(b, "Content-Type: text/plain\r\n"...)
			case "application/json":
				b = append(b, "Content-Type: application/json\r\n"...)
			case "application/octet-stream":
				b = append(b, "Content-Type: application/octet-stream\r\n"...)
			case "text/plain; charset=utf-8":
				b = append(b, "Content-Type: text/plain; charset=utf-8\r\n"...)
			case "application/json; charset=utf-8":
				b = append(b, "Content-Type: application/json; charset=utf-8\r\n"...)
			default:
				b = appendFastHeaderVal(b, k, v)
			}
		case "Content-Length":
			if hasCL {
				goto slow
			}
			n, ok := parsePlainDecimal(v)
			if !ok {
				goto slow
			}
			hasCL = true
			w.hasCL = true
			w.contentLen = n
			// parsePlainDecimal already proved every byte of v is '0'..'9'.
			b = append(b, "Content-Length: "...)
			b = append(b, v...)
			b = append(b, '\r', '\n')
		case "Content-Encoding":
			switch v {
			case "gzip":
				b = append(b, "Content-Encoding: gzip\r\n"...)
			case "br":
				b = append(b, "Content-Encoding: br\r\n"...)
			default:
				b = appendFastHeaderVal(b, k, v)
			}
		default:
			var ok bool
			b, ok = appendFastHeaderOther(b, k, v)
			if !ok {
				goto slow
			}
		}
	}
	if !hasCL {
		w.chunked = true
		w.header.kv = append(w.header.kv, headerKV{key: "Transfer-Encoding", value: "chunked"})
		w.header.flags |= hdrHasTE
		b = append(b, "Transfer-Encoding: chunked\r\n"...)
	}
	b = append(b, '\r', '\n')
	w.buf = b
	w.headPending = true
	return true
slow:
	w.hasCL = false
	w.contentLen = 0
	w.buf = b[:0]
	return false
}

//go:noinline
func appendFastHeaderVal(b []byte, k, v string) []byte {
	if isCleanASCIIHeaderVal(v) {
		return appendCleanHeader(b, k, v)
	}
	return appendSanitizedHeaderStr(b, k, v)
}

//go:noinline
func appendFastHeaderOther(b []byte, k, v string) ([]byte, bool) {
	switch len(k) {
	case 4:
		if equalFoldStrLower(k, "date") {
			return b, false
		}
	case 7:
		if equalFoldStrLower(k, "trailer") {
			return b, false
		}
	case 10:
		if equalFoldStrLower(k, "connection") {
			return b, false
		}
	case 14:
		if equalFoldStrLower(k, "content-length") {
			return b, false
		}
	case 17:
		if equalFoldStrLower(k, "transfer-encoding") {
			return b, false
		}
	}
	if len(k) > len(TrailerPrefix) && k[0] == 'T' && k[:len(TrailerPrefix)] == TrailerPrefix {
		return b, false
	}
	return appendSanitizedHeaderStr(b, k, v), true
}

func (w *responseWriter) ensureHeaderSlow() error {
	w.noBody = w.req.Method == MethodHead ||
		w.status < 200 || w.status == StatusNoContent || w.status == StatusNotModified

	// Framing and header presence decision in a single pass over w.header.kv.
	var (
		clVal        string
		teVal        string
		hasCL        bool
		hasTE        bool
		hasDate      bool
		hasConn      bool
		hasConnClose bool
		hasTrailer   bool
	)
	for i := range w.header.kv {
		k := w.header.kv[i].key
		switch len(k) {
		case 4:
			if !hasDate && equalFoldStrLower(k, "date") {
				hasDate = true
			}
		case 7:
			if equalFoldStrLower(k, "trailer") {
				hasTrailer = true
			}
		case 10:
			if equalFoldStrLower(k, "connection") {
				hasConn = true
				if containsToken(s2b(w.header.kv[i].value), "close") {
					w.req.Close = true
					hasConnClose = true
				}
			}
		case 14:
			if !hasCL && equalFoldStrLower(k, "content-length") {
				hasCL = true
				clVal = w.header.kv[i].value
			}
		case 17:
			if !hasTE && equalFoldStrLower(k, "transfer-encoding") {
				hasTE = true
				teVal = w.header.kv[i].value
			}
		}
		if len(k) > len(TrailerPrefix) && k[0] == 'T' && k[:len(TrailerPrefix)] == TrailerPrefix {
			hasTrailer = true
		}
	}
	if hasCL {
		if n, err := parseContentLength(s2b(clVal)); err == nil {
			w.hasCL = true
			w.contentLen = n
		}
	}
	if hasTE && equalFoldLower(trimOWS(s2b(teVal)), "chunked") {
		w.chunked = true
		w.hasCL = false
	}
	// Response trailers require chunked transfer coding in HTTP/1.1; drop any
	// Content-Length so trailers are not silently suppressed.
	if hasTrailer && !w.noBody && w.req.ProtoMinor == 1 && !w.chunked {
		w.chunked = true
		w.hasCL = false
		if !hasTE {
			w.header.Set("Transfer-Encoding", "chunked")
			hasTE = true
		}
	}
	if !w.hasCL && !w.chunked && !w.noBody {
		if w.req.ProtoMinor == 1 {
			w.chunked = true
			w.header.Set("Transfer-Encoding", "chunked")
			hasTE = true
		} else {
			w.req.Close = true // HTTP/1.0 close-delimited
		}
	}

	// Reconcile the handler's framing headers with the chosen framing so the
	// wire never carries contradictory fields (RFC 9112 §6.1, RFC 9110 §6.4.1):
	// no Content-Length alongside chunked or when it was not accepted, and none
	// on 1xx/204. HEAD/304 keep a valid Content-Length (the would-be body size).
	if hasCL && (w.chunked || !w.hasCL || w.status < 200 || w.status == StatusNoContent) {
		w.header.Del("Content-Length")
	}
	if hasTE && (w.status < 200 || w.status == StatusNoContent) {
		w.header.Del("Transfer-Encoding")
	}

	activeTrailer := hasTrailer && w.chunked && !w.noBody
	w.serializeHead(hasDate, hasConn, hasConnClose, hasTrailer, activeTrailer)
	w.headPending = true // sent with the first body write (or Flush/finish)
	return nil
}

// tryBeginAutoCL starts buffering a small unsized response so finish() can emit
// an exact Content-Length instead of chunked framing. Returns false when
// framing is already explicit, the status forbids a body, trailers are present,
// or p exceeds the auto-CL buffer budget.
func (w *responseWriter) tryBeginAutoCL(p []byte) bool {
	if len(p) > autoCLMax || w.req.Method == MethodHead {
		return false
	}
	status := w.status
	if status == 0 {
		status = StatusOK
	}
	if status < 200 || status == StatusNoContent || status == StatusNotModified {
		return false
	}
	if w.connClosing() {
		return false
	}
	if w.window > 0 && len(p)+autoCLGap+128 > w.window {
		return false
	}
	if status == StatusOK && !w.req.Close && w.req.ProtoMinor == 1 && !w.useOwned {
		if ok, handled := w.tryBeginAutoCLFastOK(p); handled {
			return ok
		}
	}
	var hasDate, hasConn, hasConnClose bool
	for i := range w.header.kv {
		k := w.header.kv[i].key
		switch len(k) {
		case 4:
			if !hasDate && equalFoldStrLower(k, "date") {
				hasDate = true
			}
		case 7:
			if equalFoldStrLower(k, "trailer") {
				return false
			}
		case 10:
			if equalFoldStrLower(k, "connection") {
				hasConn = true
				if containsToken(s2b(w.header.kv[i].value), "close") {
					w.req.Close = true
					hasConnClose = true
				}
			}
		case 14:
			if equalFoldStrLower(k, "content-length") {
				return false
			}
		case 17:
			if equalFoldStrLower(k, "transfer-encoding") {
				return false
			}
		}
		if len(k) > len(TrailerPrefix) && k[0] == 'T' && k[:len(TrailerPrefix)] == TrailerPrefix {
			return false
		}
	}
	w.status = status
	w.wroteHeader = true
	if w.useOwned && w.batch == nil && w.ownedBuf == nil {
		ob := uio.AcquireBuffer(max(512, 256+autoCLGap+len(p)))
		w.ownedBuf = ob
		w.buf = ob.AvailableBuffer()[:0]
	} else {
		w.buf = w.buf[:0]
	}
	w.serializeHeadLines(hasDate, hasConn, hasConnClose, false, false)
	headEnd := len(w.buf)
	need := headEnd + autoCLGap + len(p)
	if w.window > 0 && need > w.window {
		w.wroteHeader = false
		w.buf = w.buf[:0]
		return false
	}
	if w.ownedBuf != nil {
		w.ensureOwnedCap(need)
	}
	if cap(w.buf) < need {
		nb := make([]byte, headEnd+autoCLGap, max(cap(w.buf)*2, need))
		copy(nb, w.buf)
		w.buf = nb
	} else {
		w.buf = w.buf[:headEnd+autoCLGap]
	}
	w.buf = append(w.buf, p...)
	w.autoHeadEnd = headEnd
	w.autoCL = true
	w.wrote = int64(len(p))
	return true
}

func (w *responseWriter) tryBeginAutoCLFastOK(p []byte) (ok, handled bool) {
	var head string
	if s := coarseState.Load(); s != nil {
		head = s.okDate
	} else {
		head = loadCachedDate().okDate
	}
	b := append(w.buf[:0], head...)
	for i := range w.header.kv {
		k := w.header.kv[i].key
		v := w.header.kv[i].value
		switch k {
		case "Content-Type":
			switch v {
			case "text/plain":
				b = append(b, "Content-Type: text/plain\r\n"...)
			case "application/json":
				b = append(b, "Content-Type: application/json\r\n"...)
			case "application/octet-stream":
				b = append(b, "Content-Type: application/octet-stream\r\n"...)
			case "text/plain; charset=utf-8":
				b = append(b, "Content-Type: text/plain; charset=utf-8\r\n"...)
			case "application/json; charset=utf-8":
				b = append(b, "Content-Type: application/json; charset=utf-8\r\n"...)
			case "text/html; charset=utf-8":
				b = append(b, "Content-Type: text/html; charset=utf-8\r\n"...)
			default:
				b = appendFastHeaderVal(b, k, v)
			}
		case "Content-Encoding":
			switch v {
			case "gzip":
				b = append(b, "Content-Encoding: gzip\r\n"...)
			case "br":
				b = append(b, "Content-Encoding: br\r\n"...)
			default:
				b = appendFastHeaderVal(b, k, v)
			}
		case "Content-Length", "Transfer-Encoding", "Trailer":
			w.buf = b[:0]
			return false, true
		default:
			var clean bool
			b, clean = appendFastHeaderOther(b, k, v)
			if !clean {
				w.buf = b[:0]
				return false, false
			}
		}
	}
	headEnd := len(b)
	need := headEnd + autoCLGap + len(p)
	if w.window > 0 && need > w.window {
		w.buf = b[:0]
		return false, true
	}
	if cap(b) < need {
		nb := make([]byte, headEnd+autoCLGap, max(cap(b)*2, need))
		copy(nb, b)
		b = nb
	} else {
		b = b[:headEnd+autoCLGap]
	}
	b = append(b, p...)
	w.status = StatusOK
	w.wroteHeader = true
	w.buf = b
	w.autoHeadEnd = headEnd
	w.autoCL = true
	w.wrote = int64(len(p))
	return true, true
}

func writeAutoCLHeader(buf []byte, off, n int) int {
	copy(buf[off:], "Content-Length: ")
	off += len("Content-Length: ")
	switch {
	case n < 10:
		buf[off] = byte('0' + n)
		off++
	case n < 100:
		buf[off] = byte('0' + n/10)
		buf[off+1] = byte('0' + n%10)
		off += 2
	default:
		b := strconv.AppendInt(buf[off:off], int64(n), 10)
		off += len(b)
	}
	buf[off] = '\r'
	buf[off+1] = '\n'
	buf[off+2] = '\r'
	buf[off+3] = '\n'
	return off + 4
}

// commitAutoChunked transitions an autoCL-buffered response to chunked (HTTP/1.1)
// or close-delimited (HTTP/1.0) when the handler calls Flush, overflows
// autoCLMax, or adds a TrailerPrefix entry after Write.
//
//go:noinline
func (w *responseWriter) commitAutoChunked() error {
	bodyStart := w.autoHeadEnd + autoCLGap
	var tmp [autoCLMax]byte
	body := tmp[:copy(tmp[:], w.buf[bodyStart:])]
	w.autoCL = false
	if w.req.ProtoMinor == 1 {
		copy(w.buf[w.autoHeadEnd:bodyStart], "Transfer-Encoding: chunked\r\n\r\n")
		w.buf = w.buf[:bodyStart]
		w.chunked = true
		w.headPending = true
		w.wrote = 0
		if len(body) > 0 {
			_, err := w.writeChunk(body)
			return err
		}
		return nil
	}
	// HTTP/1.0 cannot chunk: patch the frozen serialized head to close-delimited
	// without re-reading w.header (so post-Write header mutations stay ignored).
	head := w.buf[:w.autoHeadEnd]
	if !w.req.Close {
		w.req.Close = true
		const ka = "\r\nConnection: keep-alive\r\n"
		const cl = "\r\nConnection: close\r\n"
		if idx := bytes.Index(head, s2b(ka)); idx >= 0 {
			copy(head[idx:], cl)
			copy(head[idx+len(cl):], head[idx+len(ka):])
			head = head[:len(head)-(len(ka)-len(cl))]
		} else {
			head = append(head, "Connection: close\r\n"...)
		}
	}
	head = append(head, crlf...)
	w.buf = head
	w.headPending = true
	w.wrote = 0
	if len(body) > 0 {
		_, err := w.writeGated(body)
		return err
	}
	return nil
}

func (w *responseWriter) canAutoZeroCL() bool {
	if w.req.Method == MethodHead {
		return false
	}
	status := w.status
	if status == 0 {
		status = StatusOK
	}
	if status < 200 || status == StatusNoContent || status == StatusNotModified {
		return false
	}
	for i := range w.header.kv {
		k := w.header.kv[i].key
		switch len(k) {
		case 7:
			if equalFoldStrLower(k, "trailer") {
				return false
			}
		case 14:
			if equalFoldStrLower(k, "content-length") {
				return false
			}
		case 17:
			if equalFoldStrLower(k, "transfer-encoding") {
				return false
			}
		}
		if len(k) > len(TrailerPrefix) && k[0] == 'T' && k[:len(TrailerPrefix)] == TrailerPrefix {
			return false
		}
	}
	return true
}

func hasTrailerPrefix(h *Header) bool {
	for i := range h.kv {
		k := h.kv[i].key
		if len(k) > len(TrailerPrefix) && k[0] == 'T' && k[:len(TrailerPrefix)] == TrailerPrefix {
			return true
		}
	}
	return false
}

// serializeHead builds the status line and headers into w.buf (zero-alloc
// beyond the pooled buffer's growth).
func (w *responseWriter) serializeHead(hasDate, hasConn, hasConnClose, hasTrailer, activeTrailer bool) {
	w.serializeHeadLines(hasDate, hasConn, hasConnClose, hasTrailer, activeTrailer)
	w.buf = append(w.buf, crlf...)
}

func (w *responseWriter) serializeHeadLines(hasDate, hasConn, hasConnClose, hasTrailer, activeTrailer bool) {
	b := w.buf[:0]
	if w.status == StatusOK && !w.req.Close && w.req.ProtoMinor == 1 && !hasDate {
		b = append(b, cachedDateOK()...)
	} else {
		if w.status == StatusOK {
			b = append(b, "HTTP/1.1 200 OK\r\n"...)
		} else {
			b = append(b, "HTTP/1.1 "...)
			b = strconv.AppendInt(b, int64(w.status), 10)
			b = append(b, ' ')
			if t := statusText(w.status); t != "" {
				b = append(b, t...)
			}
			b = append(b, crlf...)
		}

		// Connection: close when the request or framing requires it; an HTTP/1.0
		// keep-alive response must advertise keep-alive (1.0 closes by default).
		if w.req.Close && !hasConnClose {
			b = append(b, "Connection: close\r\n"...)
		} else if !w.req.Close && w.req.ProtoMinor == 0 && !hasConn {
			b = append(b, "Connection: keep-alive\r\n"...)
		}
		// Date (cached per second).
		if !hasDate {
			b = append(b, cachedDateLine()...)
		}
	}
	// Handler headers in order, sanitized against CRLF injection. When trailers
	// are active (HTTP/1.1 chunked with body), skip TrailerPrefix entries and
	// pre-declared trailer keys so they appear only in the chunked trailer
	// section, and strip forbidden/invalid names from Trailer header values.
	// On non-chunked HTTP/1.0 or bodyless responses, omit Trailer declarations
	// and TrailerPrefix entries altogether (RFC 9110 §6.5 / RFC 9112 §7.1.2).
	for i := range w.header.kv {
		k := w.header.kv[i].key
		if hasTrailer {
			if equalFoldStrLower(k, "trailer") {
				if activeTrailer {
					b = appendSanitizedTrailerHeader(b, w.header.kv[i].value)
				}
				continue
			}
			if activeTrailer && isResponseTrailerKey(&w.header, k) {
				continue
			}
			if !activeTrailer && len(k) > len(TrailerPrefix) && k[0] == 'T' && k[:len(TrailerPrefix)] == TrailerPrefix {
				continue
			}
		}
		b = appendSanitizedHeaderStr(b, k, w.header.kv[i].value)
	}
	w.buf = b
}

// appendSanitizedTrailerHeader writes a Trailer header line containing only
// valid, non-forbidden comma-separated field names. If none remain, nothing is
// appended.
func appendSanitizedTrailerHeader(b []byte, v string) []byte {
	start := len(b)
	wroteAny := false
	for len(v) > 0 {
		elem := v
		if c := bytes.IndexByte(s2b(v), ','); c >= 0 {
			elem = v[:c]
			v = v[c+1:]
		} else {
			v = ""
		}
		elem = b2s(trimOWS(s2b(elem)))
		if len(elem) == 0 || !validTokenStr(elem) || forbiddenTrailer(s2b(elem)) {
			continue
		}
		if !wroteAny {
			b = append(b, "Trailer: "...)
			wroteAny = true
		} else {
			b = append(b, ", "...)
		}
		b = append(b, elem...)
	}
	if !wroteAny {
		return b[:start]
	}
	return append(b, crlf...)
}

// isResponseTrailerKey reports whether k should be withheld from the initial
// response headers because it uses TrailerPrefix or was declared in a Trailer
// header (and is permitted as a trailer field).
func isResponseTrailerKey(h *Header, k string) bool {
	if len(k) > len(TrailerPrefix) && k[0] == 'T' && k[:len(TrailerPrefix)] == TrailerPrefix {
		return true
	}
	if equalFoldStrLower(k, "trailer") || forbiddenTrailer(s2b(k)) {
		return false
	}
	for i := range h.kv {
		if !equalFoldStrLower(h.kv[i].key, "trailer") {
			continue
		}
		if headerListContains(h.kv[i].value, k) {
			return true
		}
	}
	return false
}

// headerListContains reports whether the comma-separated header list v contains
// token key (case-insensitive, OWS-trimmed).
func headerListContains(v, key string) bool {
	for len(v) > 0 {
		elem := v
		if c := bytes.IndexByte(s2b(v), ','); c >= 0 {
			elem = v[:c]
			v = v[c+1:]
		} else {
			v = ""
		}
		elem = b2s(trimOWS(s2b(elem)))
		if len(elem) > 0 && equalFoldStr(elem, key) {
			return true
		}
	}
	return false
}

// isStandardHeaderKey fast-paths common canonical response header names that
// are already known valid RFC 9110 tokens, avoiding a per-byte validTokenStr
// scan on every response.
func isStandardHeaderKey(k string) bool {
	switch k {
	case "Content-Type", "Content-Length", "Content-Encoding", "Connection", "Date", "Server", "Cache-Control", "Vary":
		return true
	}
	return false
}

// appendCleanHeader appends "key: value\r\n" assuming key is a valid token and
// value contains only printable ASCII bytes.
func appendCleanHeader(b []byte, key, value string) []byte {
	lk, lv := len(key), len(value)
	need := lk + lv + 4
	n := len(b)
	if cap(b)-n < need {
		b = append(b, make([]byte, need)...)
		b = b[:n]
	}
	dst := b[n : n+need]
	copy(dst, key)
	dst[lk] = ':'
	dst[lk+1] = ' '
	copy(dst[lk+2:], value)
	dst[lk+2+lv] = '\r'
	dst[lk+3+lv] = '\n'
	return b[:n+need]
}

// appendSanitizedHeaderStr appends "key: value\r\n", dropping a field whose
// name is not a token and stripping CRLF/control bytes from the value, so a
// handler reflecting user input into a header cannot inject extra fields
// (response splitting, RFC 9112 §5.2).
func appendSanitizedHeaderStr(b []byte, key, value string) []byte {
	if !isStandardHeaderKey(key) && !validTokenStr(key) {
		return b
	}
	if isCleanASCIIHeaderVal(value) {
		return appendCleanHeader(b, key, value)
	}
	b = append(b, key...)
	b = append(b, ':', ' ')
	for j := 0; j < len(value); j++ {
		ch := value[j]
		if (ch < 0x20 && ch != '\t') || ch == 0x7f {
			continue
		}
		b = append(b, ch)
	}
	return append(b, crlf...)
}

func appendSanitizedHeader(b, key, value []byte) []byte {
	return appendSanitizedHeaderStr(b, b2s(key), b2s(value))
}

// writeChunk writes p as one HTTP chunk, or for an async handler as chunks of
// half the gate's window, each once the connection's output has room for it
// and for a head still pending, which goes out first.
func (w *responseWriter) writeChunk(p []byte) (int, error) {
	if w.window <= 0 {
		return w.writeChunkFrame(p)
	}
	if len(p) == 0 {
		return 0, nil
	}
	// Coalesce small chunked writes into w.buf while headPending so the
	// headers, chunk(s), and final "0\r\n\r\n" flush in a single write.
	if w.headPending && !w.connClosing() {
		limit := w.coalesceCap()
		if need := len(w.buf) + len(p) + chunkFraming + 5; need <= limit {
			w.ensureOwnedCap(need)
			b := strconv.AppendInt(w.buf, int64(len(p)), 16)
			b = append(b, crlf...)
			b = append(b, p...)
			b = append(b, crlf...)
			w.buf = b
			w.wrote += int64(len(p))
			return len(p), nil
		}
	}
	if w.batch != nil {
		if err := w.flushBatch(); err != nil {
			return 0, err
		}
	}
	written := 0
	maxPiece := max(min(w.writePiece(), w.window-chunkFraming), 1)
	for len(p) > 0 {
		piece := p[:min(len(p), maxPiece)]
		if w.headPending {
			head := len(w.buf)
			if head+len(piece)+chunkFraming > w.window {
				if err := w.flushHeadWire(); err != nil {
					return written, err
				}
				continue
			}
			if err := w.waitForRoom(head + len(piece) + chunkFraming); err != nil {
				return written, w.recordWriteErr(err)
			}
		} else {
			if err := w.waitForRoom(len(piece) + chunkFraming); err != nil {
				return written, w.recordWriteErr(err)
			}
		}
		n, err := w.writeChunkFrame(piece)
		written += n
		if err != nil {
			return written, err
		}
		p = p[len(piece):]
	}
	return written, nil
}

// chunkFraming bounds a chunk's framing: a hex size line and two CRLFs.
const chunkFraming = 16 + 2 + 2

// writeChunkFrame writes p as one HTTP chunk (size CRLF data CRLF), coalescing
// a pending response head into the same write when present.
func (w *responseWriter) writeChunkFrame(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if w.batch != nil {
		if err := w.flushBatch(); err != nil {
			return 0, err
		}
	}
	var hdr []byte
	if w.headPending {
		w.headPending = false
		if len(p) <= 384 {
			w.ensureOwnedCap(len(w.buf) + len(p) + chunkFraming)
			b := strconv.AppendInt(w.buf, int64(len(p)), 16)
			b = append(b, crlf...)
			b = append(b, p...)
			b = append(b, crlf...)
			w.buf = b
			if _, err := w.writeBuf(); err != nil {
				return 0, err
			}
			w.wrote += int64(len(p))
			return len(p), nil
		}
		hdr = strconv.AppendInt(w.buf, int64(len(p)), 16)
		hdr = append(hdr, crlf...)
	} else {
		hdr = strconv.AppendInt(w.buf[:0], int64(len(p)), 16)
		hdr = append(hdr, crlf...)
	}
	w.buf = hdr
	// Send header + body + CRLF as one stream write; the body is not copied
	// into a frame buffer.
	w.vec[0], w.vec[1], w.vec[2] = hdr, p, crlf
	_, err := w.writeVec(w.vec[:3])
	w.releaseOwned()
	if err != nil {
		return 0, err
	}
	w.wrote += int64(len(p))
	return len(p), nil
}

// appendChunkTail appends the terminating chunk, any declared or
// TrailerPrefix-prefixed trailers, and the final CRLF onto b.
func (w *responseWriter) appendChunkTail(b []byte) []byte {
	b = append(b, '0')
	b = append(b, crlf...)
	var seenBuf [8]string
	seen := seenBuf[:0]
	for i := range w.header.kv {
		if !equalFoldStrLower(w.header.kv[i].key, "trailer") {
			continue
		}
		declared := w.header.kv[i].value
		for len(declared) > 0 {
			key := declared
			if c := bytes.IndexByte(s2b(declared), ','); c >= 0 {
				key = declared[:c]
				declared = declared[c+1:]
			} else {
				declared = ""
			}
			key = b2s(trimOWS(s2b(key)))
			if len(key) == 0 || forbiddenTrailer(s2b(key)) {
				continue
			}
			dup := false
			for _, prev := range seen {
				if equalFoldStr(prev, key) {
					dup = true
					break
				}
			}
			if dup {
				continue
			}
			seen = append(seen, key)
			for j := range w.header.kv {
				if equalFoldStr(w.header.kv[j].key, key) {
					b = appendSanitizedHeaderStr(b, key, w.header.kv[j].value)
				}
			}
		}
	}
	for i := range w.header.kv {
		k := w.header.kv[i].key
		if len(k) <= len(TrailerPrefix) || k[0] != 'T' || k[:len(TrailerPrefix)] != TrailerPrefix {
			continue
		}
		name := k[len(TrailerPrefix):]
		if len(name) == 0 || forbiddenTrailer(s2b(name)) {
			continue
		}
		b = appendSanitizedHeaderStr(b, name, w.header.kv[i].value)
	}
	return append(b, crlf...)
}

// clearCustomDeadlines resets per-request deadlines set via ResponseController
// so they never poison subsequent requests on a keep-alive connection.
func (w *responseWriter) clearCustomDeadlines() {
	if w.hijacked {
		return
	}
	if w.customReadDL {
		w.customReadDL = false
		if w.conn != nil {
			_ = w.conn.SetReadDeadline(time.Time{})
		}
	}
	if w.customWriteDL {
		w.customWriteDL = false
		if w.hc != nil {
			w.hc.clearCustomWriteDeadline()
		} else if w.conn != nil {
			_ = w.conn.SetWriteDeadline(time.Time{})
		}
	}
}

// finish completes the response body framing after the handler returns.
func (w *responseWriter) finish() (retErr error) {
	if w.hijacked {
		return nil
	}
	if w.customReadDL || w.customWriteDL {
		defer func() {
			if w.customWriteDL && w.batch != nil && w.writeErr == nil {
				if ferr := w.flushBatch(); ferr != nil && retErr == nil {
					retErr = ferr
				}
			}
			w.clearCustomDeadlines()
		}()
	}
	if w.writeErr != nil {
		w.releaseOwned()
		return w.writeErr
	}
	if w.autoCL {
		if w.req.ProtoMinor == 1 && hasTrailerPrefix(&w.header) {
			if err := w.commitAutoChunked(); err != nil {
				return err
			}
		} else {
			bodyStart := w.autoHeadEnd + autoCLGap
			bodyLen := len(w.buf) - bodyStart
			clEnd := writeAutoCLHeader(w.buf, w.autoHeadEnd, bodyLen)
			copy(w.buf[clEnd:], w.buf[bodyStart:bodyStart+bodyLen])
			w.buf = w.buf[:clEnd+bodyLen]
			w.autoCL = false
			w.hasCL = true
			w.contentLen = int64(bodyLen)
			w.headPending = true
			return w.flushHead()
		}
	}
	if !w.wroteHeader && w.canAutoZeroCL() {
		w.header.Set("Content-Length", "0")
	}
	// Send the head even if the handler only called WriteHeader (or nothing):
	// every request gets a response.
	if err := w.ensureHeader(); err != nil {
		return err
	}
	if w.headPending {
		// Response head (and any coalesced small body) is still in w.buf:
		// append the chunked terminator if needed and send in one write.
		var shortErr error
		if w.chunked && !w.noBody {
			if w.ownedBuf != nil {
				w.ensureOwnedCap(len(w.buf) + 5)
			}
			w.buf = w.appendChunkTail(w.buf)
		} else if w.hasCL && !w.noBody && w.wrote != w.contentLen {
			shortErr = io.ErrShortWrite
		}
		if err := w.flushHead(); err != nil {
			return err
		}
		return shortErr
	}
	if w.chunked && !w.noBody {
		// Terminating chunk + trailers + final CRLF, built in the reused head
		// buffer (no alloc). Flush any pending batch prefix first and wait on
		// the write gate so tight MaxOutboundBuffered bounds do not reject the
		// terminator with ErrOutboundOverflow.
		if w.batch != nil {
			if err := w.flushBatch(); err != nil {
				return err
			}
		}
		tail := w.appendChunkTail(w.buf[:0])
		if w.window > 0 {
			if err := w.waitForRoom(len(tail)); err != nil {
				return w.recordWriteErr(err)
			}
		}
		_, err := w.writeSlice(tail)
		w.buf = tail
		return err
	}
	if w.hasCL && !w.noBody && w.wrote != w.contentLen {
		return io.ErrShortWrite // body length mismatch: connection must close
	}
	return nil
}

// dateCache caches the current RFC1123 GMT Date header strings, refreshed at
// most once a second and shared across responses (no per-request allocation).
var dateCache atomic.Pointer[cachedDateValue]

type cachedDateValue struct {
	sec      int64
	dateLine string
	okDate   string
}

//go:noinline
func loadCachedDate() *cachedDateValue {
	now := time.Now()
	sec := now.Unix()
	if v := dateCache.Load(); v != nil && v.sec == sec {
		return v
	}
	text := now.UTC().Format("Mon, 02 Jan 2006 15:04:05 GMT")
	dateLine := "Date: " + text + "\r\n"
	v := &cachedDateValue{
		sec:      sec,
		dateLine: dateLine,
		okDate:   "HTTP/1.1 200 OK\r\n" + dateLine,
	}
	dateCache.Store(v)
	return v
}

func cachedDateLine() string {
	if s := coarseState.Load(); s != nil {
		return s.dateLine
	}
	return loadCachedDate().dateLine
}

func cachedDateOK() string {
	if s := coarseState.Load(); s != nil {
		return s.okDate
	}
	return loadCachedDate().okDate
}
