//go:build linux && !stdio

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
	"net"
	"runtime"
	"sync/atomic"

	"github.com/urpc/uio/internal/bytebuf"
	"github.com/urpc/uio/internal/relay"
	"github.com/urpc/uio/internal/socket"
)

// Values of zeroCopyState.spliceMode, who owns the socket's input. Setting a
// mode other than none sets spliceReadFlag, which routes the connection's
// read rounds through readRoundSplice; only a read round clears the flag,
// once it finds the mode none.
const (
	spliceModeNone uint32 = iota
	// spliceModeHandler: the Handler relays the socket's input with
	// relay.TrySplice on its turns.
	spliceModeHandler
)

const (
	// spliceStepMax is the most one relay batch moves through its pipe.
	spliceStepMax = 256 << 10
	// relayRoundMax and relayRoundCalls bound what one relay moves on a turn.
	relayRoundMax   = 1 << 20
	relayRoundCalls = 64
)

// testHookSpliceRead, when set, sees the bytes each splice(2) moved from a
// connection's socket into a pipe.
var testHookSpliceRead atomic.Pointer[func(*fdConn, int)]

// readRoundSplice is the read round of a connection whose spliceReadFlag is
// set. It reports whether the round is over.
func (conn *fdConn) readRoundSplice(zc *zeroCopyState) (bool, error) {
	for {
		switch mode := zc.spliceMode.Load(); mode {
		case spliceModeHandler:
			if !conn.inbound.Empty() || len(conn.inboundTail) > 0 || conn.isClosing() {
				return false, nil
			}
			err := conn.fireOnRead()
			relayed := conn.turn&turnRelayed != 0
			conn.turn &^= turnRelayed
			return err != nil || conn.isClosing() || conn.ReadPaused() || relayed, err
		case spliceModeNone:
			// The socket is the turns' again: this round reads it.
			conn.flags.And(^spliceReadFlag)
			if zc.spliceMode.Load() == spliceModeNone {
				return false, nil
			}
			// A relay enabled meanwhile; it keeps the flag.
			conn.flags.Or(spliceReadFlag)
		default:
			return false, nil
		}
	}
}

// spliceFromPipe sends count bytes the pipe pipeR holds through the socket:
// with splice(2) straight from the pipe when nothing is queued, and what the
// socket does not take read from the pipe and queued — at the head, ahead of
// what others queued meanwhile, when the send began on an empty queue. It
// runs outside the connection's turns, so what it sends is reported by a
// write turn (see finishDirectSend). It takes all count bytes from the pipe,
// whatever it returns: a failed connection drops them.
func (conn *fdConn) spliceFromPipe(pipeR int, count int) (int, error) {
	if conn == nil || conn.isDatagram() || count <= 0 {
		return 0, ErrUnsupported
	}
	if conn.outputClosed() {
		drainPipeDiscard(pipeR, count)
		return 0, net.ErrClosed
	}
	if conn.writeState.Load()&writeOpenedFlag == 0 || !conn.outboundEmpty() || conn.writeBlocked() ||
		!conn.claimDirectSend() {
		return conn.queuePipe(pipeR, count)
	}
	sent := 0
	blocked := false
	var serr error
	for sent < count {
		n, err := socket.Splice(pipeR, nil, int(conn.fd), nil, count-sent)
		sent += n
		if err != nil {
			if isWouldBlock(err) {
				blocked = true
			} else if !socket.IsSpliceUnsupported(err) {
				serr = err
			}
			break
		}
		if n == 0 {
			break
		}
	}
	if serr == nil && sent < count {
		serr = conn.queuePipeFirst(pipeR, count-sent)
		if serr == nil && blocked {
			conn.markWriteBlocked()
		}
	}
	if serr != nil {
		drainPipeDiscard(pipeR, count-sent)
		if sent > 0 || serr != net.ErrClosed {
			conn.failDirectWrite(serr)
		}
	}
	conn.finishDirectSend(sent)
	if serr != nil {
		return sent, serr
	}
	return count, nil
}

// queuePipeFirst queues the rest of a pipe a direct splice began, ahead of
// what others queued while it held the claim; a connection draining a close
// still takes it, as it does a sendfile range's rest.
func (conn *fdConn) queuePipeFirst(pipeR int, rest int) error {
	buf, err := readPipeIntoBuffer(pipeR, rest)
	if err != nil {
		return err
	}
	conn.submitMu.Lock()
	if !conn.acceptsDirectRestLocked() {
		conn.submitMu.Unlock()
		bytebuf.ReleaseBuffer(buf)
		return net.ErrClosed
	}
	conn.pending.Add(int64(buf.Len()))
	conn.outPrependRest(buf)
	conn.submitMu.Unlock()
	return nil
}

// queuePipe queues what the pipe holds behind everything accepted before it.
func (conn *fdConn) queuePipe(pipeR int, count int) (int, error) {
	buf, err := readPipeIntoBuffer(pipeR, count)
	if err != nil {
		return 0, err
	}
	conn.submitMu.Lock()
	if conn.refusesQueueLocked() {
		conn.submitMu.Unlock()
		bytebuf.ReleaseBuffer(buf)
		return 0, net.ErrClosed
	}
	conn.pending.Add(int64(buf.Len()))
	conn.outAppendOwned(buf)
	conn.submitMu.Unlock()
	if conn.kickWriter() && !conn.directOwner() {
		runtime.Gosched()
	}
	return count, nil
}

func readPipeIntoBuffer(pipeR int, count int) (*bytebuf.Buffer, error) {
	buf := bytebuf.AcquireBuffer(count)
	dst := buf.AvailableBuffer()[:count]
	readTotal, err := socket.ReadSplicePipe(pipeR, dst)
	if err != nil {
		bytebuf.ReleaseBuffer(buf)
		return nil, err
	}
	buf.CommitWrite(readTotal)
	return buf, nil
}

func drainPipeDiscard(pipeR int, count int) {
	if count <= 0 {
		return
	}
	buf, err := readPipeIntoBuffer(pipeR, count)
	if err == nil && buf != nil {
		bytebuf.ReleaseBuffer(buf)
	}
}

func resolveNativeSpliceConn(c any) (*fdConn, bool) {
	cur, ok := c.(Lower)
	if !ok {
		return nil, false
	}
	for cur != nil {
		if fdc, ok := cur.(*fdConn); ok {
			if fdc == nil || fdc.isDatagram() || fdc.internal {
				return nil, false
			}
			return fdc, true
		}
		if _, isLayer := cur.(*layerNode); isLayer {
			return nil, false
		}
		cur = Unwrap(cur)
	}
	return nil, false
}

// splicer is the connection's relay; see internal/relay.
func (conn *fdConn) splicer() relay.Splicer {
	if conn == nil || conn.isDatagram() || conn.internal {
		return nil
	}
	return fdRelay{conn}
}

// fdRelay relays a Linux native stream connection's input with splice(2).
type fdRelay struct{ conn *fdConn }

// EnableSplice switches the connection's turn-driven splice relay on or off.
// Switched off, the relay hands the socket back at the next read round.
func (r fdRelay) EnableSplice(enabled bool) bool {
	conn := r.conn
	zc := conn.zeroCopyState()
	if !enabled {
		zc.spliceMode.CompareAndSwap(spliceModeHandler, spliceModeNone)
		return zc.spliceMode.Load() != spliceModeHandler
	}
	if zc.spliceMode.CompareAndSwap(spliceModeNone, spliceModeHandler) {
		conn.flags.Or(spliceReadFlag)
		return true
	}
	return zc.spliceMode.Load() == spliceModeHandler
}

// TrySpliceTo moves the socket's input into dst's socket on the connection's
// own turn, while dst has nothing queued; see relay.Splicer.
func (r fdRelay) TrySpliceTo(dst any, maxBytes int) (int, bool, error) {
	conn := r.conn
	if maxBytes <= 0 {
		return 0, false, nil
	}
	dstConn, ok := resolveNativeSpliceConn(dst)
	if !ok || conn == dstConn {
		return 0, false, nil
	}
	if !conn.directOwner() || !conn.inbound.Empty() || len(conn.inboundTail) > 0 {
		return 0, false, nil
	}
	if conn.readEOF() {
		// The end of the stream was read already: nothing is left to move.
		return 0, true, nil
	}
	if !dstConn.outboundEmpty() || dstConn.writeBlocked() || dstConn.outputClosed() ||
		dstConn.writeState.Load()&(writeOpenedFlag|writeOwnerFlag) != writeOpenedFlag {
		return 0, false, nil
	}
	limit := min(maxBytes, relayRoundMax)
	if dstLim := dstConn.payloadLimit(); dstLim > 0 {
		room := dstLim - dstConn.OutboundBuffered()
		if room <= 0 {
			return 0, false, nil
		}
		limit = min(limit, room)
	}
	pipe, perr := socket.AcquireSplicePipe()
	if perr != nil {
		return 0, false, nil
	}
	moved := 0
	drained, eof := false, false
	var retErr error
	for calls := 0; calls < relayRoundCalls && moved < limit && !drained && !eof && retErr == nil; calls++ {
		inPipe := 0
		for inPipe < spliceStepMax && moved < limit {
			n, rerr := socket.Splice(int(conn.fd), nil, pipe.W, nil, min(limit-moved, spliceStepMax-inPipe))
			if n > 0 {
				inPipe += n
				moved += n
				if hook := testHookSpliceRead.Load(); hook != nil {
					(*hook)(conn, n)
				}
			}
			if rerr != nil {
				switch {
				case isWouldBlock(rerr) && inPipe > 0:
					// A full pipe refuses as an empty socket does: forward
					// what it holds and look again.
				case isWouldBlock(rerr):
					conn.turn = conn.turn&^turnReadToEnd | turnReadDrained
					drained = true
				case socket.IsSpliceUnsupported(rerr) && moved == 0:
					socket.ReleaseSplicePipe(pipe)
					return 0, false, nil
				default:
					conn.turn |= turnReadDrained
					drained = true
					retErr = rerr
				}
				break
			}
			if n == 0 {
				// The end of the stream: the round reads it again and passes
				// it on, as any end it reads.
				eof = true
				break
			}
		}
		if inPipe > 0 {
			conn.events().onSocketBytesRead(conn, inPipe)
			if _, werr := dstConn.spliceFromPipe(pipe.R, inPipe); werr != nil && retErr == nil {
				retErr = werr
			}
		}
		if !dstConn.outboundEmpty() || dstConn.writeBlocked() {
			break
		}
	}
	if retErr != nil {
		// A failed send may have left bytes in the pipe.
		socket.CloseSplicePipe(pipe)
	} else {
		socket.ReleaseSplicePipe(pipe)
	}
	handled := moved > 0 || drained
	if handled && !eof {
		// The round ends here; one that stopped short of the socket's end
		// goes on in the next.
		conn.turn |= turnRelayed
		if !drained && !conn.isClosing() && !conn.ReadPaused() && !conn.readHeld() {
			conn.taskState.Or(ioEventRead)
		}
	}
	return moved, handled, retErr
}
