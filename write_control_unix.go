//go:build (linux || darwin || netbsd || freebsd || openbsd || dragonfly) && !stdio

package uio

import (
	"net"

	"github.com/urpc/uio/internal/bytebuf"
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
	c := writecontrol.New(false)
	if w.writeControl.CompareAndSwap(nil, c) {
		return c
	}
	return w.writeControl.Load()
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
	}
}

func (conn *fdConn) writeSideClosed() bool {
	return conn.outputClosed()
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
