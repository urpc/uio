//go:build windows || stdio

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

// The portable backend's outbound side: the write queue, its coalescing,
// owned buffers, batches and the write scratch.

package uio

import (
	"errors"
	"io"
	"net"
	"runtime"
	"time"
	"unsafe"

	"github.com/urpc/uio/internal/bytebuf"
)

func (fc *fdConn) WriteByte(b byte) error {
	var bb [1]byte
	bb[0] = b
	_, err := fc.Write(bb[:])
	return err
}

func (fc *fdConn) WriteString(s string) (n int, err error) {
	var data = unsafe.Slice(unsafe.StringData(s), len(s))
	return fc.Write(data)
}

// Write copies tiny payloads into the shared outbound tail and transfers larger
// payloads as owned blocks, keeping allocation and copying outside mux.
// coalesceBlockSize is the block size queued writes pack into while the peer
// is slow to drain: two read buffers' worth, capped at 64 KiB.
func (fc *fdConn) coalesceBlockSize() int {
	return min(64<<10, fc.events().readBufSize*2)
}

func (fc *fdConn) Write(p []byte) (n int, err error) {
	if fc.isClosing() {
		return 0, net.ErrClosed
	}

	if fc.udp != nil {
		if limit := fc.payloadLimit(); limit > 0 && len(p) > limit {
			return 0, fc.errOutboundOverflow()
		}

		if fc.udp.svr == nil {
			// connected datagram client.
			n, err = fc.udp.sock.Write(p)
		} else if fc.remoteAddr.IsValid() {
			// udp child connection.
			n, err = fc.udp.sock.WriteTo(p, net.UDPAddrFromAddrPort(fc.remoteAddr))
		} else {
			// unixgram child connection (RemoteAddr may be nil for unbound peers).
			n, err = fc.udp.sock.WriteTo(p, fc.RemoteAddr())
		}

		if n > 0 {
			fc.reportOutbound(n)
		}
		return
	}
	if len(p) == 0 {
		return 0, nil
	}
	if len(p) >= stdOwnedWriteThreshold {
		if limit := fc.payloadLimit(); limit > 0 && len(p) > limit {
			return 0, fc.errOutboundOverflow()
		}
		owned := bytebuf.CloneBuffer(p)
		n, err := fc.WriteOwned(owned)
		if errors.Is(err, ErrOutboundOverflow) {
			// The clone never entered the queue, so Write still owns it.
			bytebuf.ReleaseBuffer(owned)
		}
		return n, err
	}

	fc.mux.Lock()
	if fc.isClosing() || fc.draining.Load() || fc.writeShut {
		fc.mux.Unlock()
		return 0, net.ErrClosed
	}
	if limit := fc.payloadLimit(); limit > 0 && fc.queuedBytesLocked() > int64(limit-len(p)) {
		fc.mux.Unlock()
		return 0, fc.errOutboundOverflow()
	}
	n = fc.outWriteCoalescedLocked(p)
	fc.mux.Unlock()

	select {
	case fc.writeSig <- struct{}{}:
	default:
	}

	return
}

// reportOutbound runs OnBytesWritten for a datagram send. Datagrams are sent on
// whichever goroutine writes them, so the calls for one connection go through
// a claim: a sender adds its bytes and reports them itself if it takes the
// claim, and otherwise leaves them to the holder, which reports until nothing
// is pending, so the calls never overlap and a send made inside OnBytesWritten is
// reported once that call returns. Nobody waits for the claim, so OnBytesWritten
// callbacks that write to each other cannot deadlock. Reports end before
// OnClose (see retireOutboundReports): a datagram sent concurrently with the
// close may go unreported.
func (fc *fdConn) reportOutbound(n int) {
	if fc.callbacks().onBytesWritten == nil && !fc.hasWriteControl() {
		return
	}
	udp := fc.udp
	udp.outboundPending.Add(int64(n))
	for !udp.outboundRetired.Load() && udp.outboundClaim.CompareAndSwap(false, true) {
		fc.drainOutboundReports()
		// Bytes added between the last drain and the release found the
		// claim taken; look again.
		if udp.outboundPending.Load() == 0 {
			return
		}
	}
}

// drainOutboundReports reports pending bytes while holding the claim, and
// releases it even when OnBytesWritten panics.
func (fc *fdConn) drainOutboundReports() {
	udp := fc.udp
	defer udp.outboundClaim.Store(false)
	for !udp.outboundRetired.Load() {
		pending := udp.outboundPending.Swap(0)
		if pending == 0 {
			return
		}
		fc.events().reportBytesWritten(fc, int(pending))
	}
}

// retireOutboundReports ends a datagram connection's reports before its
// OnClose: once it returns no report is running, and none starts. A sender
// that took the claim before the retirement finishes its report first.
func (fc *fdConn) retireOutboundReports() {
	udp := fc.udp
	udp.outboundRetired.Store(true)
	for spins := 0; udp.outboundClaim.Load(); spins++ {
		if spins < 64 {
			runtime.Gosched()
		} else {
			time.Sleep(50 * time.Microsecond)
		}
	}
}

// Writev preserves large source segments as separate owned blocks when the
// fixed writer vector can carry them; larger segment counts collapse into one
// block to avoid retaining an unbounded pointer list.
func (fc *fdConn) Writev(vec [][]byte) (n int, err error) {
	if fc.isClosing() {
		return 0, net.ErrClosed
	}

	if fc.udp != nil {
		if limit := fc.payloadLimit(); limit > 0 {
			for _, segment := range vec {
				if len(segment) > limit {
					return 0, fc.errOutboundOverflow()
				}
			}
		}
		// Each buffer is one datagram; the standard library exposes no
		// batched datagram send.
		written := 0
		for _, segment := range vec {
			if len(segment) == 0 {
				continue
			}
			n, err := fc.Write(segment)
			written += n
			if err != nil {
				return written, err
			}
		}
		return written, nil
	}

	total := 0
	segments := 0
	for _, segment := range vec {
		if len(segment) > int(^uint(0)>>1)-total {
			return 0, fc.errOutboundOverflow()
		}
		total += len(segment)
		if len(segment) > 0 {
			segments++
		}
	}
	if total == 0 {
		return 0, nil
	}
	if total >= stdOwnedWriteThreshold {
		if limit := fc.payloadLimit(); limit > 0 && total > limit {
			return 0, fc.errOutboundOverflow()
		}
		var inline [8]*bytebuf.Buffer
		owned := inline[:0]
		if segments > len(inline) {
			owned = append(owned, bytebuf.CloneBuffers(vec, total))
		} else {
			for _, segment := range vec {
				if len(segment) > 0 {
					owned = append(owned, bytebuf.CloneBuffer(segment))
				}
			}
		}
		fc.mux.Lock()
		if fc.isClosing() || fc.draining.Load() || fc.writeShut {
			fc.mux.Unlock()
			releaseStdBuffers(owned)
			return 0, net.ErrClosed
		}
		if limit := fc.payloadLimit(); limit > 0 && fc.queuedBytesLocked() > int64(limit-total) {
			fc.mux.Unlock()
			releaseStdBuffers(owned)
			return 0, fc.errOutboundOverflow()
		}
		for _, buffer := range owned {
			fc.outAppendOwnedLocked(buffer)
		}
		fc.mux.Unlock()
		select {
		case fc.writeSig <- struct{}{}:
		default:
		}
		return total, nil
	}
	fc.mux.Lock()
	if fc.isClosing() || fc.draining.Load() || fc.writeShut {
		fc.mux.Unlock()
		return 0, net.ErrClosed
	}
	if limit := fc.payloadLimit(); limit > 0 && fc.queuedBytesLocked() > int64(limit-total) {
		fc.mux.Unlock()
		return 0, fc.errOutboundOverflow()
	}
	n = fc.outWritevCoalescedLocked(vec)
	fc.mux.Unlock()

	select {
	case fc.writeSig <- struct{}{}:
	default:
	}

	return
}

func (fc *fdConn) WriteOwned(owned *Buffer) (n int, err error) {
	if owned == nil {
		return 0, nil
	}
	size := owned.Len()
	if size == 0 {
		bytebuf.ReleaseBuffer(owned)
		return 0, nil
	}
	if fc.isClosing() {
		bytebuf.ReleaseBuffer(owned)
		return 0, net.ErrClosed
	}
	if fc.udp != nil {
		n, err := fc.Write(owned.Bytes())
		if !errors.Is(err, ErrOutboundOverflow) {
			bytebuf.ReleaseBuffer(owned)
		}
		return n, err
	}

	fc.mux.Lock()
	if fc.isClosing() || fc.draining.Load() || fc.writeShut {
		fc.mux.Unlock()
		bytebuf.ReleaseBuffer(owned)
		return 0, net.ErrClosed
	}
	if limit := fc.payloadLimit(); limit > 0 && fc.queuedBytesLocked() > int64(limit-size) {
		fc.mux.Unlock()
		// An overflowed buffer was never accepted, so it remains the caller's.
		return 0, fc.errOutboundOverflow()
	}
	fc.outAppendOwnedLocked(owned)
	fc.mux.Unlock()

	select {
	case fc.writeSig <- struct{}{}:
	default:
	}
	return size, nil
}

func (fc *fdConn) Flush() error {
	if fc.isClosing() {
		return net.ErrClosed
	}
	// Writes are FIFO in outbound. A coalesced wake is enough to make the
	// dedicated writer drain everything accepted before this call.
	select {
	case fc.writeSig <- struct{}{}:
	default:
	}
	return nil
}

// stdWriteScratch is the fixed scratch one drain fills and hands over. It
// lives in a pool rather than on the writer goroutine's stack: both the
// vector and the net.Buffers wrapper reach net.Buffers.WriteTo as values
// whose address the compiler must assume escapes, which would move the vector
// to the heap once per connection, for the connection's whole life, and
// allocate the wrapper once per drain. Pooled, an idle connection holds
// neither.
type stdWriteScratch struct {
	vec  [stdWriteVecLimit][]byte
	bufs net.Buffers
}

// The writer reports what left after each piece, as the native backend reports
// each send: a consumer timing the flush — a write deadline — must see the
// progress, and the stall that follows, while the batch is still in flight. A
// blocking net.Conn.Write returns only once all of its bytes are out, so an
// unbounded call to a peer that stopped reading reports nothing for as long as
// it blocks.
//
// The first piece of a drain is small (stdWriteFirstPiece): default TCP buffers
// — the local send buffer and the peer's receive window together — take it
// whole even from a peer that reads nothing, so it completes and reports,
// arming the deadline, before a stalled peer can block the writer. A path that
// holds less blocks it before it reports, like any blocking write. The rest are
// large (stdWritePiece) so a fast peer is served by few syscalls rather than
// one per coalesced block.
const (
	stdWriteFirstPiece = 64 << 10
	stdWritePiece      = 1 << 20
)

// drainOutbound swaps the producer buffer into writeBatch before blocking on
// the network. Producers immediately continue on a fresh CompositeBuffer;
// writeMu prevents close cleanup from returning in-flight blocks to the pool.
// What it sent is reported before writeMu is released: the close takes
// writeMu before it releases the connection, so no OnBytesWritten can follow
// OnClose.
func (fc *fdConn) drainOutbound() error {
	scratch := stdWriteScratchPool.Get().(*stdWriteScratch)
	defer func() {
		clear(scratch.vec[:])
		scratch.bufs = nil
		stdWriteScratchPool.Put(scratch)
	}()
	fc.writeMu.Lock()
	defer fc.writeMu.Unlock()

	for {
		fc.mux.Lock()
		if fc.isClosing() {
			fc.mux.Unlock()
			return net.ErrClosed
		}
		fc.writeBytes = fc.outbound.Len()
		if fc.writeBytes == 0 {
			if fc.outboundFiles.len() > 0 {
				fc.writeBurst = true
				fc.mux.Unlock()
				if err := fc.drainFrontFile(); err != nil {
					return err
				}
				continue
			}
			fc.writeBurst = false // the queue drained: the next burst arms its deadline afresh
			emptyDrain := fc.draining.Load()
			fc.mux.Unlock()
			if emptyDrain {
				// A graceful close waits for an empty queue; the writer just
				// found one, or drained the last of it elsewhere.
				fc.finishDrain()
			}
			return nil
		}
		// The first piece of a burst is small so it reports — and arms a write
		// deadline — before a stalled peer can block the writer; once the burst is
		// under way the pieces are large, for throughput. The detached batch is
		// immutable while producers append to a fresh buffer.
		piece := stdWritePiece
		if !fc.writeBurst {
			piece = stdWriteFirstPiece
			fc.writeBurst = true
		}
		fc.outbound, fc.writeBatch = fc.writeBatch, fc.outbound
		fc.mux.Unlock()

		var writeErr error
		for !fc.writeBatch.Empty() {
			buffers, size := fc.writeBatch.PeekVecN(scratch.vec[:], len(scratch.vec))
			vec := buffers
			if size > piece {
				// Trim the vector to one piece; the rest waits for the next call.
				size = piece
				left := piece
				for i, b := range buffers {
					if len(b) >= left {
						vec = buffers[:i+1]
						vec[i] = b[:left]
						break
					}
					left -= len(b)
				}
			}
			piece = stdWritePiece
			scratch.bufs = vec
			written, err := scratch.bufs.WriteTo(fc.conn)
			clear(buffers)
			if written > 0 {
				n := int(written)
				fc.writeBatch.Discard(n)
				fc.mux.Lock()
				fc.writeBytes -= n
				if fc.draining.Load() && fc.drainTimer != nil {
					// A drain's queue is moving: its bound starts over, as the
					// native backend's does when bytes leave the socket.
					fc.drainTimer.Reset(fc.drainWait)
				}
				fc.mux.Unlock()
				fc.events().onSocketBytesWrite(fc, n)
			}
			if err != nil {
				writeErr = err
				break
			}
			if written < int64(size) {
				writeErr = io.ErrShortWrite
				break
			}
		}
		fc.writeBatch.Reset()
		fc.mux.Lock()
		fc.writeBytes = 0
		if writeErr != nil {
			fc.mux.Unlock()
			return writeErr
		}
		more := fc.queuedBytesLocked() > 0
		if !more {
			fc.writeBurst = false // nothing queued behind this batch: the burst ended
		}
		empty := fc.draining.Load() && !more
		fc.mux.Unlock()
		if empty {
			// The writer drained everything queued: a graceful close's wait is
			// over. Producers are refused while draining, so nothing follows.
			fc.finishDrain()
			return nil
		}
		if !more {
			return nil
		}
	}
}
