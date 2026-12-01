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

package uio

import (
	"io"
	"net"
	"os"

	"github.com/urpc/uio/internal/bytebuf"
	"github.com/urpc/uio/internal/filerange"
)

// stdSendfileInlineMax matches the native backend's sendfileInlineMax: short
// ranges are read directly into pooled bytes rather than holding a duplicated
// descriptor until drained.
const stdSendfileInlineMax = 16 << 10

// stdFileSeg is a lazy file range queued behind outbound bytes on the stdio
// backend. trailing holds bytes accepted after this range so wire order stays
// strictly FIFO across mixed Write and SendFile calls.
type stdFileSeg struct {
	file     *os.File
	offset   int64
	remain   int64
	dev, ino uint64
	trailing bytebuf.CompositeBuffer
}

// stdFileQueue holds queued file ranges oldest first.
type stdFileQueue struct {
	segs []stdFileSeg
	head int
}

func (q *stdFileQueue) len() int { return len(q.segs) - q.head }

func (q *stdFileQueue) front() *stdFileSeg { return &q.segs[q.head] }

func (q *stdFileQueue) back() *stdFileSeg { return &q.segs[len(q.segs)-1] }

func (q *stdFileQueue) pushBack(seg stdFileSeg) {
	if q.head > 0 && len(q.segs) == cap(q.segs) {
		n := copy(q.segs, q.segs[q.head:])
		clear(q.segs[n:])
		q.segs, q.head = q.segs[:n], 0
	}
	q.segs = append(q.segs, seg)
}

func (q *stdFileQueue) popFront() {
	q.segs[q.head] = stdFileSeg{}
	q.head++
	if q.head == len(q.segs) {
		q.segs, q.head = q.segs[:0], 0
	}
}

func moveStdBlocks(dst, src *bytebuf.CompositeBuffer) int {
	moved := src.Len()
	if moved == 0 {
		return 0
	}
	if dst.Empty() {
		*dst, *src = *src, *dst
		return moved
	}
	for !src.Empty() {
		if blk := src.PopBlock(); blk != nil {
			dst.AppendOwned(blk)
		}
	}
	return moved
}

func (fc *fdConn) queuedBytesLocked() int64 {
	return int64(fc.outbound.Len()) + int64(fc.writeBytes) + fc.outboundFileBytes + fc.outboundTrailingBytes
}

func (fc *fdConn) outTargetLocked() (*bytebuf.CompositeBuffer, bool) {
	if fc.outboundFiles.len() > 0 {
		return &fc.outboundFiles.back().trailing, true
	}
	return &fc.outbound, false
}

func (fc *fdConn) outAppendOwnedLocked(buf *bytebuf.Buffer) {
	target, trailing := fc.outTargetLocked()
	n := buf.Len()
	target.AppendOwned(buf)
	if trailing {
		fc.outboundTrailingBytes += int64(n)
	}
}

func (fc *fdConn) outWriteCoalescedLocked(p []byte) int {
	target, trailing := fc.outTargetLocked()
	n := target.WriteCoalesced(p, fc.coalesceBlockSize())
	if trailing {
		fc.outboundTrailingBytes += int64(n)
	}
	return n
}

func (fc *fdConn) outWritevCoalescedLocked(vec [][]byte) int {
	target, trailing := fc.outTargetLocked()
	n := target.WritevCoalesced(vec, fc.coalesceBlockSize())
	if trailing {
		fc.outboundTrailingBytes += int64(n)
	}
	return n
}

func (fc *fdConn) resetOutboundFilesLocked() []*os.File {
	if fc.outboundFiles.len() == 0 {
		fc.outboundFileBytes = 0
		fc.outboundTrailingBytes = 0
		return nil
	}
	files := make([]*os.File, 0, fc.outboundFiles.len())
	for i := fc.outboundFiles.head; i < len(fc.outboundFiles.segs); i++ {
		seg := &fc.outboundFiles.segs[i]
		if seg.file != nil {
			files = append(files, seg.file)
			seg.file = nil
		}
		seg.trailing.Reset()
	}
	fc.outboundFiles.segs = nil
	fc.outboundFiles.head = 0
	fc.outboundFileBytes = 0
	fc.outboundTrailingBytes = 0
	return files
}

func (fc *fdConn) admitRangeLocked() error {
	if fc.isClosing() || fc.draining.Load() || fc.writeShut {
		return net.ErrClosed
	}
	if limit := int64(fc.payloadLimit()); limit > 0 && fc.queuedBytesLocked() >= limit {
		return fc.errOutboundOverflow()
	}
	return nil
}

func (fc *fdConn) extendLastFileRangeLocked(r filerange.Range) bool {
	if fc.outboundFiles.len() == 0 || (r.Dev == 0 && r.Ino == 0) {
		return false
	}
	last := fc.outboundFiles.back()
	if !last.trailing.Empty() || last.remain <= 0 ||
		last.dev != r.Dev || last.ino != r.Ino || last.offset+last.remain != r.Start {
		return false
	}
	last.remain += r.Len
	return true
}

func (fc *fdConn) sendFile(file *os.File, offset, count int64) (int64, error) {
	if fc == nil || fc.udp != nil {
		return 0, ErrUnsupported
	}
	if fc.writeSideClosed() || fc.closingOrDraining() {
		return 0, net.ErrClosed
	}
	r, err := filerange.Resolve(file, offset, count)
	if err != nil || r.Len == 0 {
		return 0, err
	}
	var n int64
	if r.Native {
		n, err = fc.queueStdFileRange(file, r)
	} else {
		n, err = sendFileBuffered(fc, file, r.Start, r.Len)
	}
	r.Finish(file, n)
	return n, err
}

func (fc *fdConn) queueStdFileRange(file *os.File, r filerange.Range) (int64, error) {
	if r.Len <= stdSendfileInlineMax {
		buf, err := readStdFileRange(file, r.Start, r.Len)
		if err != nil {
			return 0, err
		}
		fc.mux.Lock()
		if err := fc.admitRangeLocked(); err != nil {
			fc.mux.Unlock()
			bytebuf.ReleaseBuffer(buf)
			return 0, err
		}
		fc.outAppendOwnedLocked(buf)
		fc.mux.Unlock()
		fc.signalWrite()
		return r.Len, nil
	}

	fc.mux.Lock()
	err := fc.admitRangeLocked()
	if err == nil && fc.extendLastFileRangeLocked(r) {
		fc.outboundFileBytes += r.Len
		fc.mux.Unlock()
		fc.signalWrite()
		return r.Len, nil
	}
	fc.mux.Unlock()
	if err != nil {
		return 0, err
	}

	if err := checkStdReadable(file, r.Start); err != nil {
		return 0, err
	}
	dup, err := filerange.Dup(file)
	if err != nil {
		return sendFileBuffered(fc, file, r.Start, r.Len)
	}

	fc.mux.Lock()
	if err := fc.admitRangeLocked(); err != nil {
		fc.mux.Unlock()
		_ = dup.Close()
		return 0, err
	}
	fc.outboundFiles.pushBack(stdFileSeg{
		file:   dup,
		offset: r.Start,
		remain: r.Len,
		dev:    r.Dev,
		ino:    r.Ino,
	})
	fc.outboundFileBytes += r.Len
	fc.mux.Unlock()
	fc.signalWrite()
	return r.Len, nil
}

func (fc *fdConn) signalWrite() {
	if fc.writeSig == nil {
		return
	}
	select {
	case fc.writeSig <- struct{}{}:
	default:
	}
}

func checkStdReadable(file *os.File, off int64) error {
	var b [1]byte
	n, err := file.ReadAt(b[:], off)
	if n > 0 {
		return nil
	}
	if err == nil || err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

func readStdFileRange(file *os.File, off, n int64) (*bytebuf.Buffer, error) {
	buf := bytebuf.AcquireBuffer(int(n))
	got, err := file.ReadAt(buf.AvailableBuffer()[:n], off)
	if int64(got) < n {
		bytebuf.ReleaseBuffer(buf)
		if err == nil || err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	buf.CommitWrite(got)
	return buf, nil
}

// drainFrontFile streams the head queued file range in pooled 32 KiB chunks
// under fc.writeMu, keeping memory O(1) regardless of file size and reporting
// write progress after each chunk.
func (fc *fdConn) drainFrontFile() error {
	buf := bytebuf.AcquireBuffer(sendfileReadChunk)
	defer bytebuf.ReleaseBuffer(buf)
	for {
		fc.mux.Lock()
		if fc.isClosing() {
			fc.mux.Unlock()
			return net.ErrClosed
		}
		if fc.outboundFiles.len() == 0 {
			fc.mux.Unlock()
			return nil
		}
		seg := fc.outboundFiles.front()
		if seg.remain <= 0 {
			moved := moveStdBlocks(&fc.outbound, &seg.trailing)
			fc.outboundTrailingBytes -= int64(moved)
			closeMe := seg.file
			fc.outboundFiles.popFront()
			fc.mux.Unlock()
			if closeMe != nil {
				_ = closeMe.Close()
			}
			return nil
		}
		file := seg.file
		off := seg.offset
		step := min(seg.remain, int64(sendfileReadChunk))
		fc.mux.Unlock()

		chunk := buf.AvailableBuffer()[:step]
		nr, rerr := file.ReadAt(chunk, off)
		if nr == 0 {
			if rerr == nil || rerr == io.EOF {
				return io.ErrUnexpectedEOF
			}
			return rerr
		}
		nw, werr := fc.conn.Write(chunk[:nr])
		if nw > 0 {
			fc.mux.Lock()
			if fc.outboundFiles.len() > 0 {
				seg := fc.outboundFiles.front()
				seg.offset += int64(nw)
				seg.remain -= int64(nw)
				fc.outboundFileBytes -= int64(nw)
			}
			if fc.draining.Load() && fc.drainTimer != nil {
				fc.drainTimer.Reset(fc.drainWait)
			}
			fc.mux.Unlock()
			fc.events().onSocketBytesWrite(fc, nw)
		}
		if werr != nil {
			return werr
		}
		if nw < nr {
			return io.ErrShortWrite
		}
		if int64(nr) < step {
			if rerr == nil || rerr == io.EOF {
				return io.ErrUnexpectedEOF
			}
			return rerr
		}
	}
}
