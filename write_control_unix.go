//go:build (linux || darwin || netbsd || freebsd || openbsd || dragonfly) && !stdio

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

package uio

import (
	"errors"
	"io"
	"net"

	"github.com/urpc/uio/internal/bytebuf"
	"github.com/urpc/uio/internal/socket"
	"github.com/urpc/uio/internal/writecontrol"
)

func (conn *fdConn) currentWriteControl() *writecontrol.Control {
	if w := conn.wake.Load(); w != nil {
		return w.writeControl.Load()
	}
	return nil
}

func (conn *fdConn) ensureWriteControl() *writecontrol.Control {
	w := conn.wakeState()
	if c := w.writeControl.Load(); c != nil {
		return c
	}
	c := writecontrol.NewWithLimit(false, conn.payloadLimit())
	c.SetStateFunc(conn.offTurnWriteState)
	if w.writeControl.CompareAndSwap(nil, c) {
		return c
	}
	return w.writeControl.Load()
}

func (conn *fdConn) offTurnWriteState() writecontrol.StateBits {
	var s writecontrol.StateBits
	if conn.writeState.Load()&writeShutFlag != 0 {
		s |= writecontrol.StateWriteEnded
	}
	phase := conn.close.phase.Load()
	if phase >= closeDraining {
		s |= writecontrol.StateClosing
	}
	if phase >= closeResourcesReleased {
		s |= writecontrol.StateClosed
	}
	return s
}

func (conn *fdConn) ReserveTurnWrite(n int) ([]byte, bool, error) {
	if n <= 0 || conn.isDatagram() || !conn.directOwner() || conn.scratch == nil || conn.turn&turnFlushing != 0 {
		return nil, false, nil
	}
	holder := conn.scratch
	if conn.outputClosed() {
		return nil, true, net.ErrClosed
	}
	took := !conn.turnHoldsWrite()
	if took && !conn.tryClaimWrite(writeTurnHeldFlag) {
		return nil, false, nil
	}
	var newPending int64
	if conn.payloadLimit() <= 0 {
		newPending = conn.pending.Add(int64(n))
	} else {
		reserved, err := conn.reservePendingAfterFlush(int64(n))
		if err == nil && !reserved {
			err = conn.errOutboundOverflow()
		}
		if err != nil {
			if took {
				conn.releaseWriteAndKick()
			}
			return nil, true, err
		}
		newPending = conn.pending.Load()
	}
	out := holder.out
	used := 0
	if out != nil {
		used = out.Len()
	}
	if newPending == int64(used+n) {
		if out == nil {
			out = bytebuf.AcquireBuffer(conn.coalesceBlockSize())
			holder.out = out
		}
		if out.Available() >= n {
			dst := out.AvailableBuffer()[:n:n]
			out.CommitWrite(n)
			return dst, true, nil
		}
		conn.handOverScratch()
	}
	conn.submitMu.Lock()
	dst := conn.outReserve(n, conn.coalesceBlockSize())
	conn.submitMu.Unlock()
	return dst, true, nil
}

// BorrowTurnWrite lends the connection's turn-local scratch buffer directly for
// a batch of callback writes when nothing else is queued ahead of it and at
// least minCap bytes fit without crossing payloadLimit. The caller must call
// CommitTurnWrite with the exact byte count written before the turn returns or
// before any other write to this transport.
func (conn *fdConn) BorrowTurnWrite(minCap int) (*bytebuf.Buffer, bool) {
	if minCap <= 0 || conn.isDatagram() || !conn.directOwner() || conn.scratch == nil || conn.turn&turnFlushing != 0 || conn.outputClosed() {
		return nil, false
	}
	limit := int64(conn.payloadLimit())
	var borrowFlag uint32
	if limit > 0 {
		borrowFlag = writeBorrowFlag
	}
	took := !conn.turnHoldsWrite()
	if took {
		if !conn.tryClaimWrite(writeTurnHeldFlag | borrowFlag) {
			return nil, false
		}
	} else if borrowFlag != 0 {
		// Publish writeBorrowFlag before reading conn.pending (Dekker paired
		// with reservePendingOutside) so concurrent external writers see either
		// the flag or we see their pending increment below.
		conn.writeState.Or(borrowFlag)
	}
	releaseOnFail := func() {
		if took {
			conn.releaseWriteAndKick()
		} else if borrowFlag != 0 {
			conn.writeState.And(^borrowFlag)
			conn.notifyWriteSpace()
		}
	}
	holder := conn.scratch
	out := holder.out
	used := 0
	if out != nil {
		used = out.Len()
	}
	pending := conn.pending.Load()
	if pending != int64(used) {
		releaseOnFail()
		return nil, false
	}
	if out == nil {
		out = bytebuf.AcquireBuffer(conn.coalesceBlockSize())
		holder.out = out
	}
	avail := out.Available()
	if avail < minCap {
		releaseOnFail()
		return nil, false
	}
	if limit > 0 && (avail > conn.borrowHeadroom() || pending+int64(avail) > limit) {
		releaseOnFail()
		return nil, false
	}
	holder.borrowBasePlusOne.Store(int64(used) + 1)
	return out, true
}

// CommitTurnWrite accounts n bytes appended directly to a borrowed turn-local
// scratch buffer into conn.pending.
func (conn *fdConn) CommitTurnWrite(n int) {
	if n > 0 {
		conn.pending.Add(int64(n))
	}
	if holder := conn.scratch; holder != nil {
		holder.borrowBasePlusOne.Store(0)
	}
	if conn.writeState.Load()&writeBorrowFlag != 0 {
		conn.writeState.And(^writeBorrowFlag)
		conn.notifyWriteSpace()
	}
}

func (conn *fdConn) closingOrDraining() bool {
	return conn.close.phase.Load() >= closeDraining
}

// notifyWriteSpace reports write progress to the connection's write-progress
// watchers (writecontrol), used by backpressure.
func (conn *fdConn) notifyWriteSpace() {
	if w := conn.wake.Load(); w != nil {
		if ctrl := w.writeControl.Load(); ctrl != nil {
			ctrl.Notify(0)
		}
	}
}

type unixDirectSender struct {
	*fdConn
}

var (
	_ writecontrol.DirectSender = unixDirectSender{}
	_ writecontrol.DirectSocket = unixDirectSender{}
)

func (conn *fdConn) connDirectSender() writecontrol.DirectSender {
	if conn == nil {
		return nil
	}
	return unixDirectSender{conn}
}

func directSocketOf(c Conn) writecontrol.DirectSocket {
	if conn, ok := c.(*fdConn); ok && conn != nil {
		return unixDirectSender{conn}
	}
	return nil
}

func (conn *fdConn) directSendClosed() bool {
	if conn.outputClosed() || conn.loop == nil || conn.loop.stopping.Load() {
		return true
	}
	ev := conn.events()
	return ev != nil && ev.closing.Load()
}

// claimDirectSendOutside acquires loop I/O liveness and the write claim for an
// off-turn zero-copy send (sendfile or splice), re-checking close/CloseWrite
// state after claiming so an off-turn syscall never races shutdown(SHUT_WR) or
// loop teardown. When claimed is true, the caller holds both loop.acquireIO()
// and the write claim and must call conn.loop.releaseIO() after finishDirectSend.
func (conn *fdConn) claimDirectSendOutside() (claimed, closed bool) {
	if conn.loop == nil || conn.directSendClosed() {
		return false, true
	}
	if !conn.outboundEmpty() ||
		conn.writeState.Load()&(writeOwnerFlag|writeBlockedFlag|writeFailedFlag|writeOpenedFlag) != writeOpenedFlag {
		return false, false
	}
	if !conn.loop.acquireIO() {
		return false, conn.directSendClosed()
	}
	if !conn.claimDirectSend() {
		conn.loop.releaseIO()
		return false, conn.directSendClosed()
	}
	if conn.directSendClosed() || conn.writeFailed() {
		conn.releaseWriteAndKick()
		conn.loop.releaseIO()
		return false, true
	}
	return true, false
}

// acquireDirectSend runs the shared eligibility, shutdown, budget, loop-IO,
// and write-claim checks for off-turn direct sends. When ok is true, the caller
// holds both loop.acquireIO() and the write claim and must release both.
func (conn *fdConn) acquireDirectSend(total int) (ok bool, direct bool, err error) {
	if conn.isDatagram() || conn.directOwner() || conn.loop == nil {
		return false, false, nil
	}
	if conn.directSendClosed() {
		return false, true, net.ErrClosed
	}
	if limit := conn.payloadLimit(); limit > 0 && total > limit {
		return false, true, conn.errOutboundOverflow()
	}
	if threshold := conn.events().WriteBufferedThreshold; threshold > 0 && total < threshold {
		return false, false, nil
	}
	if !conn.outboundEmpty() ||
		conn.writeState.Load()&(writeOwnerFlag|writeBlockedFlag|writeFailedFlag|writeOpenedFlag) != writeOpenedFlag {
		return false, false, nil
	}
	if !conn.loop.acquireIO() {
		return false, false, nil
	}
	if !conn.claimDirectSend() {
		conn.loop.releaseIO()
		return false, false, nil
	}
	if conn.directSendClosed() || conn.writeFailed() {
		conn.releaseWriteAndKick()
		conn.loop.releaseIO()
		return false, true, net.ErrClosed
	}
	return true, true, nil
}

// WriteDirect sends data straight to the socket from outside the connection's
// turn when the outbound queue is empty and the write claim is free, reporting
// OnBytesWritten inline under the write claim (never overlapping another report
// or OnClose). Callers must guarantee they hold no lock taken by OnBytesWritten.
func (s unixDirectSender) WriteDirect(data []byte) (int, bool, error) {
	n, written, direct, claimed, err := s.WriteDirectNoReport(data)
	if claimed {
		s.FinishDirectReport(written, err != nil && errors.Is(err, io.ErrShortWrite))
	}
	return n, direct, err
}

func (s unixDirectSender) WriteState() writecontrol.StateBits {
	return s.fdConn.offTurnWriteState()
}

// WriteDirectNoReport sends data straight to the socket from outside the
// connection's turn while deferring OnBytesWritten. When claimed is true, the
// write claim and loop I/O hold remain held and the caller MUST invoke
// FinishDirectReport(written, errors.Is(err, io.ErrShortWrite)) after releasing
// any locks that OnBytesWritten might acquire.
func (s unixDirectSender) WriteDirectNoReport(data []byte) (int, int, bool, bool, error) {
	if len(data) == 0 {
		return 0, 0, true, false, nil
	}
	conn := s.fdConn
	ok, direct, err := conn.acquireDirectSend(len(data))
	if !ok {
		return 0, 0, direct, false, err
	}

	written, err := socket.Send(int(conn.fd), data)
	if written < 0 {
		written = 0
	}
	if err != nil {
		if isWouldBlock(err) {
			written, err = 0, nil
		} else {
			conn.failDirectWrite(err)
			conn.releaseWriteAndKick()
			conn.loop.releaseIO()
			return written, 0, true, false, err
		}
	}
	if written == len(data) {
		if conn.callbacks().onBytesWritten != nil || conn.hasWriteControl() {
			return written, written, true, true, nil
		}
		conn.releaseWriteAndKick()
		conn.loop.releaseIO()
		return written, 0, true, false, nil
	}
	remaining := data[written:]
	if !conn.reservePending(int64(len(remaining))) {
		if written == 0 {
			conn.releaseWriteAndKick()
			conn.loop.releaseIO()
			return 0, 0, true, false, conn.errOutboundOverflow()
		}
		if conn.callbacks().onBytesWritten != nil || conn.hasWriteControl() {
			return written, written, true, true, io.ErrShortWrite
		}
		conn.failDirectWrite(ErrOutboundOverflow)
		conn.releaseWriteAndKick()
		conn.loop.releaseIO()
		return written, 0, true, false, io.ErrShortWrite
	}
	conn.queueDirectSuffix(bytebuf.CloneBuffer(remaining))
	if written == 0 {
		if hook := testHookDirectSendRefused; hook != nil {
			hook(conn)
		}
		// Off-turn EAGAIN can race with a concurrent poller writable edge:
		// markWriteBlocked consumes writeEdgeFlag instead of masking it so
		// releaseWriteAndKick starts a write turn instead of stalling.
		_ = conn.markWriteBlocked()
	}
	if written > 0 && (conn.callbacks().onBytesWritten != nil || conn.hasWriteControl()) {
		return len(data), written, true, true, nil
	}
	conn.releaseWriteAndKick()
	conn.loop.releaseIO()
	return len(data), 0, true, false, nil
}

// FinishDirectReport completes a claimed WriteDirectNoReport by reporting
// written bytes under the write claim, closing on partial overflow if flagged,
// and releasing the write claim and loop I/O hold (even if OnBytesWritten
// panics and is recovered).
func (s unixDirectSender) FinishDirectReport(written int, overflow bool) {
	conn := s.fdConn
	defer func() {
		if overflow {
			conn.failDirectWrite(ErrOutboundOverflow)
		}
		conn.releaseWriteAndKick()
		conn.loop.releaseIO()
	}()
	if written > 0 {
		conn.events().onSocketBytesWrite(conn, written)
	}
}

// WritevDirect mirrors WriteDirect for scatter/gather vectors.
func (s unixDirectSender) WritevDirect(vec [][]byte) (int, bool, error) {
	total := 0
	for _, segment := range vec {
		if len(segment) > int(^uint(0)>>1)-total {
			return 0, true, s.fdConn.errOutboundOverflow()
		}
		total += len(segment)
	}
	if total == 0 {
		return 0, true, nil
	}
	conn := s.fdConn
	ok, direct, err := conn.acquireDirectSend(total)
	if !ok {
		return 0, direct, err
	}

	written, err := socket.Writev(int(conn.fd), vec)
	if written < 0 {
		written = 0
	}
	if err != nil {
		if isWouldBlock(err) {
			written, err = 0, nil
		} else {
			conn.failDirectWrite(err)
			conn.releaseWriteAndKick()
			conn.loop.releaseIO()
			return written, true, err
		}
	}
	if written == total {
		if conn.callbacks().onBytesWritten != nil || conn.hasWriteControl() {
			s.FinishDirectReport(written, false)
			return written, true, nil
		}
		conn.releaseWriteAndKick()
		conn.loop.releaseIO()
		return written, true, nil
	}
	remaining := total - written
	if !conn.reservePending(int64(remaining)) {
		if written == 0 {
			conn.releaseWriteAndKick()
			conn.loop.releaseIO()
			return 0, true, conn.errOutboundOverflow()
		}
		s.FinishDirectReport(written, true)
		return written, true, io.ErrShortWrite
	}
	owned := bytebuf.CloneBuffersFrom(vec, written, remaining)
	conn.queueDirectSuffix(owned)
	if written == 0 {
		if hook := testHookDirectSendRefused; hook != nil {
			hook(conn)
		}
		_ = conn.markWriteBlocked()
	}
	if written > 0 && (conn.callbacks().onBytesWritten != nil || conn.hasWriteControl()) {
		s.FinishDirectReport(written, false)
		return total, true, nil
	}
	conn.releaseWriteAndKick()
	conn.loop.releaseIO()
	return total, true, nil
}
