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
	"os"

	"github.com/urpc/uio/internal/bytebuf"
	"github.com/urpc/uio/internal/filerange"
)

const (
	sendfileReadChunk = 32 << 10
	// sendfileReadMax is the most a SendFile that cannot use sendfile(2)
	// reads into memory, on a connection without MaxOutboundBuffered.
	sendfileReadMax = 4 << 20
)

// SendFile transmits count bytes of file starting at offset over conn without
// mutating file's seek position when offset >= 0. If offset < 0, SendFile
// starts at file's current seek position and advances it past what it sends.
// If count < 0, bytes from the starting offset through the end of file are
// sent. A count that runs past the end of the file fails with
// io.ErrUnexpectedEOF, before anything is sent when fstat knows the file's
// size.
//
// file must support reading at an offset (pread); pipes and sockets do not.
// The end of file is the size fstat reports for a regular file of an ordinary
// file system. Files of synthetic file systems (procfs, sysfs and the like),
// whose sizes say nothing of what they hold, are read to their end instead.
//
// On a native stream connection SendFile sends with sendfile(2), behind the
// bytes written before it and ahead of those written after it. Outside the
// connection's turns, a range that finds nothing queued goes straight to the
// socket, and what the socket does not take is queued; inside a turn, short
// ranges (up to 16 KiB) queue behind any pending replies, while longer ranges
// flush pending replies first and send directly via sendfile(2) (queueing only
// any unsent tail). A queued range
// holds a duplicate of file's descriptor, not memory — one of 16 KiB or less
// is read into memory instead — so the caller may close file as soon as
// SendFile returns. It is admitted whole, however long, while the queue is
// under MaxOutboundBuffered, and counts toward the limit until sent: writes
// that follow it are refused with ErrOutboundOverflow while the queue is full.
// A file sendfile(2) cannot serve is read instead.
//
// On layered and portable stdio connections, regular files are likewise
// admitted whole while the queue is under MaxOutboundBuffered, duplicating
// the file descriptor/handle and streaming in pooled 32 KiB chunks in FIFO
// order with surrounding writes so memory stays bounded regardless of file
// size. Short ranges (up to 16 KiB) and files fstat does not size (synthetic
// file systems or non-regular files) are read into pooled buffers before
// SendFile returns, bounded by the queue room under MaxOutboundBuffered (or
// 4 MiB without a limit), refusing a longer unsized range with
// ErrOutboundOverflow before queueing anything.
func SendFile(conn Lower, file *os.File, offset, count int64) (int64, error) {
	if conn == nil {
		return 0, ErrUnsupported
	}
	base := unwrapBase(conn)
	if sl, ok := base.(socketLower); ok {
		base = sl.Conn
	}
	switch c := base.(type) {
	case *fdConn:
		return c.sendFile(file, offset, count)
	case *layerNode:
		return c.sendFile(file, offset, count)
	}
	return sendFileUserspace(base, file, offset, count)
}

func sendFileUserspace(dst Lower, file *os.File, offset, count int64) (int64, error) {
	r, err := filerange.Resolve(file, offset, count)
	if err != nil || r.Len == 0 {
		return 0, err
	}
	n, err := sendFileBuffered(dst, file, r.Start, r.Len)
	r.Finish(file, n)
	return n, err
}

func writeOwnedForSendFile(dst Lower, buf *Buffer) (int, error) {
	if ln, ok := dst.(*layerNode); ok {
		return ln.writeOwnedPreservePartial(buf)
	}
	return dst.WriteOwned(buf)
}

// sendFileBudget is how much a SendFile on dst may read into memory: the
// room its queue has under MaxOutboundBuffered, or sendfileReadMax.
func sendFileBudget(dst Lower) int64 {
	limit := 0
	switch c := dst.(type) {
	case *fdConn:
		limit = c.payloadLimit()
	case *layerNode:
		limit = c.stack.limit
	}
	if limit <= 0 {
		return sendfileReadMax
	}
	return int64(limit - dst.OutboundBuffered())
}

func sendFileOverflow(dst Lower) error {
	if fdc, ok := dst.(*fdConn); ok {
		return fdc.errOutboundOverflow()
	}
	if ln, ok := dst.(*layerNode); ok {
		if fdc, ok := ln.stack.socket.(*fdConn); ok {
			return fdc.errOutboundOverflow()
		}
	}
	return ErrOutboundOverflow
}

// sendFileBuffered queues count bytes of file from offset, or all it holds
// there when count is negative, read into pooled buffers before it returns.
// It reads the range whole before queueing any of it, and no more than
// sendFileBudget allows: a longer range is refused with ErrOutboundOverflow,
// and a file that ends before count bytes with io.ErrUnexpectedEOF, with
// nothing queued. Another writer filling the queue while it queues the
// buffers cuts it short, as it would a Write: the count is what it queued.
func sendFileBuffered(dst Lower, file *os.File, offset, count int64) (int64, error) {
	budget := sendFileBudget(dst)
	if count > budget {
		return 0, sendFileOverflow(dst)
	}
	var bufs []*bytebuf.Buffer
	defer func() {
		for _, buf := range bufs {
			bytebuf.ReleaseBuffer(buf)
		}
	}()
	var size int64
	for count < 0 || size < count {
		chunk := int64(sendfileReadChunk)
		if count >= 0 {
			chunk = min(chunk, count-size)
		}
		buf := bytebuf.AcquireBuffer(int(chunk))
		nr, err := file.ReadAt(buf.AvailableBuffer()[:chunk], offset+size)
		if nr > 0 {
			buf.CommitWrite(nr)
			bufs = append(bufs, buf)
			size += int64(nr)
		} else {
			bytebuf.ReleaseBuffer(buf)
		}
		if size > budget {
			return 0, sendFileOverflow(dst)
		}
		if err == io.EOF || (err == nil && nr == 0) {
			break
		}
		if err != nil {
			return 0, err
		}
	}
	if count >= 0 && size < count {
		return 0, io.ErrUnexpectedEOF
	}
	var sent int64
	for len(bufs) > 0 {
		buf := bufs[0]
		bufs = bufs[1:]
		nw, err := writeOwnedForSendFile(dst, buf)
		if errors.Is(err, ErrOutboundOverflow) {
			bytebuf.ReleaseBuffer(buf)
		}
		sent += int64(nw)
		if err != nil {
			return sent, err
		}
	}
	return sent, nil
}
