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

// Layered SendFile queue: regular file ranges sent over a layered connection
// (such as utls) are admitted whole while the queue is under
// MaxOutboundBuffered — matching plain native and stdio sockets — and pumped
// through the layer's OnWrite in pooled 32 KiB chunks on the stack's turns,
// keeping memory O(1) and wire order strictly FIFO with writes accepted after
// the range.

package uio

import (
	"errors"
	"io"
	"math"
	"net"
	"os"
	"sync"
	"sync/atomic"

	"github.com/urpc/uio/internal/bytebuf"
	"github.com/urpc/uio/internal/filerange"
)

const (
	// layerSendfileInlineMax matches native/stdio: short regular ranges go
	// straight through OnWrite as bytes instead of duplicating a descriptor.
	layerSendfileInlineMax = 16 << 10
	// layerFileFlushBudget bounds how many file/trailing bytes one stack turn
	// pumps into OnWrite before yielding so other connections share workers.
	layerFileFlushBudget = 256 << 10
	// layerFileDefaultWindow caps bytes held below the layer when
	// MaxOutboundBuffered is unlimited (0), keeping SendFile memory O(1) even
	// against a slow peer.
	layerFileDefaultWindow = 256 << 10
)

type layerFileSeg struct {
	file     *os.File
	offset   int64
	remain   int64
	dev, ino uint64
	trailing bytebuf.CompositeBuffer
}

type layerFileQueue struct {
	mu            sync.Mutex
	segs          []layerFileSeg
	head          int
	fileBytes     int64
	trailingBytes int64
	pending       atomic.Int64 // fileBytes + trailingBytes
	active        bool         // counted in stack.filePumps
}

func (q *layerFileQueue) lenLocked() int { return len(q.segs) - q.head }

func (q *layerFileQueue) frontLocked() *layerFileSeg { return &q.segs[q.head] }

func (q *layerFileQueue) backLocked() *layerFileSeg { return &q.segs[len(q.segs)-1] }

func (q *layerFileQueue) pushBackLocked(seg layerFileSeg) {
	if q.head > 0 && len(q.segs) == cap(q.segs) {
		n := copy(q.segs, q.segs[q.head:])
		clear(q.segs[n:])
		q.segs, q.head = q.segs[:n], 0
	}
	q.segs = append(q.segs, seg)
}

func (q *layerFileQueue) popFrontLocked() {
	q.segs[q.head] = layerFileSeg{}
	q.head++
	if q.head == len(q.segs) {
		q.segs, q.head = q.segs[:0], 0
	}
}

func (q *layerFileQueue) tryAppendBytes(p []byte) bool {
	if q.pending.Load() == 0 {
		return false
	}
	q.mu.Lock()
	if q.lenLocked() == 0 {
		q.mu.Unlock()
		return false
	}
	n := q.backLocked().trailing.WriteCoalesced(p, sendfileReadChunk)
	q.trailingBytes += int64(n)
	q.pending.Add(int64(n))
	q.mu.Unlock()
	return true
}

func (q *layerFileQueue) tryAppendVec(vec [][]byte) bool {
	if q.pending.Load() == 0 {
		return false
	}
	q.mu.Lock()
	if q.lenLocked() == 0 {
		q.mu.Unlock()
		return false
	}
	n := q.backLocked().trailing.WritevCoalesced(vec, sendfileReadChunk)
	q.trailingBytes += int64(n)
	q.pending.Add(int64(n))
	q.mu.Unlock()
	return true
}

func (q *layerFileQueue) tryAppendOwned(buf *bytebuf.Buffer) bool {
	if q.pending.Load() == 0 {
		return false
	}
	q.mu.Lock()
	if q.lenLocked() == 0 {
		q.mu.Unlock()
		return false
	}
	n := buf.Len()
	q.backLocked().trailing.AppendOwned(buf)
	q.trailingBytes += int64(n)
	q.pending.Add(int64(n))
	q.mu.Unlock()
	return true
}

// testHookLayerQueueFileAdmitted, when set, runs inside queueFileRange after
// admitFileRange succeeded under fq.mu and before the file segment is pushed.
var testHookLayerQueueFileAdmitted atomic.Pointer[func()]

func (l *layerNode) ensureFileQueue() *layerFileQueue {
	if fq := l.files.Load(); fq != nil {
		return fq
	}
	created := &layerFileQueue{}
	if l.files.CompareAndSwap(nil, created) {
		return created
	}
	return l.files.Load()
}

func (l *layerNode) queuedFileBytes() int64 {
	if fq := l.files.Load(); fq != nil {
		return fq.pending.Load()
	}
	return 0
}

// lowerHeldAndQueued reports bytes currently held by l itself or queued below l
// (excluding l.files), used by pumpFiles to pace reads into OnWrite.
func (l *layerNode) lowerHeldAndQueued() int {
	held := 0
	if l.ops&opHeld != 0 && !l.stack.closedStack() {
		held = l.conn.(OutboundHolder).OutboundHeld(layerCtx{l})
	}
	return held + l.lower.OutboundBuffered()
}

func (l *layerNode) admitFileRange() error {
	if l.refuses() || l.stack.over() {
		return net.ErrClosed
	}
	if limit := int64(l.stack.limit); limit > 0 {
		if int64(l.OutboundBuffered())+l.stack.reserved.Load() >= limit {
			err := sendFileOverflow(l)
			if l.isTop() {
				l.stack.noteRefused(err)
			}
			return err
		}
	}
	return nil
}

func (l *layerNode) sendFile(file *os.File, offset, count int64) (int64, error) {
	if l == nil {
		return 0, ErrUnsupported
	}
	if l.refuses() || l.stack.over() {
		return 0, net.ErrClosed
	}
	r, err := filerange.Resolve(file, offset, count)
	if err != nil || r.Len == 0 {
		return 0, err
	}
	var n int64
	if !r.Native || (r.Len <= layerSendfileInlineMax && (l.stack.limit <= 0 || r.Len <= int64(l.stack.limit))) {
		n, err = sendFileBuffered(l, file, r.Start, r.Len)
	} else {
		n, err = l.queueFileRange(file, r)
	}
	r.Finish(file, n)
	return n, err
}

func checkLayerFileReadable(file *os.File, off int64) error {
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

func (l *layerNode) queueFileRange(file *os.File, r filerange.Range) (int64, error) {
	if l.refuses() || l.stack.over() {
		return 0, net.ErrClosed
	}
	// Count as an in-flight writer across admission and queue publication so a
	// concurrent CloseWrite cannot observe empty files before pushBackLocked and
	// shut the writing half ahead of this range; exit()'s requestTurn() settles
	// any CloseWrite that arrived meanwhile once fq.pending is visible.
	l.writers.Add(1)
	defer l.exit()
	if err := l.admitFileRange(); err != nil {
		return 0, err
	}
	fq := l.ensureFileQueue()

	// Fast path: extend the last queued range when r continues the same file.
	if r.Dev != 0 || r.Ino != 0 {
		fq.mu.Lock()
		if err := l.admitFileRange(); err != nil {
			fq.mu.Unlock()
			return 0, err
		}
		if fq.lenLocked() > 0 {
			last := fq.backLocked()
			if last.trailing.Empty() && last.remain > 0 &&
				last.dev == r.Dev && last.ino == r.Ino && last.offset+last.remain == r.Start {
				last.remain += r.Len
				fq.fileBytes += r.Len
				fq.pending.Add(r.Len)
				fq.mu.Unlock()
				l.stack.requestTurn()
				return r.Len, nil
			}
		}
		fq.mu.Unlock()
	}

	if err := checkLayerFileReadable(file, r.Start); err != nil {
		return 0, err
	}
	dup, err := filerange.Dup(file)
	if err != nil {
		return sendFileBuffered(l, file, r.Start, r.Len)
	}

	fq.mu.Lock()
	if err := l.admitFileRange(); err != nil {
		fq.mu.Unlock()
		_ = dup.Close()
		return 0, err
	}
	if hook := testHookLayerQueueFileAdmitted.Load(); hook != nil {
		(*hook)()
	}
	fq.pushBackLocked(layerFileSeg{
		file:   dup,
		offset: r.Start,
		remain: r.Len,
		dev:    r.Dev,
		ino:    r.Ino,
	})
	fq.fileBytes += r.Len
	fq.pending.Add(r.Len)
	if !fq.active {
		fq.active = true
		l.stack.filePumps.Add(1)
	}
	fq.mu.Unlock()

	l.stack.enableWriteWatch()
	l.stack.requestTurn()
	return r.Len, nil
}

// pumpFiles drains queued file ranges on every layer that holds one, up to a
// per-turn budget. It returns pumped=true when any queued file/trailing bytes
// were retired from layerFileQueue (so write-control watchers that saw the
// lower socket drain before fq.pending decremented are notified) and more=true
// when a layer still has work and room below.
func (c *stack) pumpFiles() (pumped, more bool, err error) {
	for i := len(c.layers) - 1; i >= 0; i-- {
		layer := c.layers[i]
		if layer.files.Load() == nil {
			continue
		}
		p, m, perr := layer.pumpFiles()
		if p {
			pumped = true
		}
		if perr != nil {
			return pumped, false, perr
		}
		if m {
			more = true
		}
	}
	return pumped, more, nil
}

func (l *layerNode) pumpFiles() (didPump, more bool, err error) {
	fq := l.files.Load()
	if fq == nil {
		return false, false, nil
	}
	c := l.stack
	maxLower := c.limit
	if maxLower <= 0 {
		maxLower = layerFileDefaultWindow
	}
	var buf *bytebuf.Buffer
	defer func() {
		if buf != nil {
			bytebuf.ReleaseBuffer(buf)
		}
	}()

	pumped := 0
	for pumped < layerFileFlushBudget {
		if c.noLayerCalls() || c.state.Load()&stackPhaseMask == stackAborting {
			return pumped > 0, false, nil
		}
		if c.state.Load()&stackPhaseMask == stackDraining {
			if plan := c.closePlan.Load(); plan == nil || int32(l.index) >= plan.from {
				l.closeFiles()
				return pumped > 0, false, nil
			}
		}

		// Reap any already-finished head segment before checking lower room so
		// file descriptors close and filePumps drops to zero as soon as the
		// last byte has been handed to OnWrite.
		fq.mu.Lock()
		for fq.lenLocked() > 0 {
			seg := fq.frontLocked()
			if seg.remain > 0 || !seg.trailing.Empty() {
				break
			}
			closeMe := seg.file
			fq.popFrontLocked()
			if closeMe != nil {
				fq.mu.Unlock()
				_ = closeMe.Close()
				fq.mu.Lock()
			}
		}
		if fq.lenLocked() == 0 {
			if fq.active {
				fq.active = false
				c.filePumps.Add(-1)
			}
			fq.mu.Unlock()
			return pumped > 0, false, nil
		}
		fq.mu.Unlock()

		if l.ops&opTurnEnd != 0 && l.ops&opHeld != 0 && l.conn.(OutboundHolder).OutboundHeld(layerCtx{l}) > 0 {
			l.conn.(layerTurnEnder).OnTurnEnd(layerCtx{l})
		}
		lowerQueued := l.lowerHeldAndQueued()
		if lowerQueued >= maxLower {
			return pumped > 0, false, nil
		}
		room := maxLower - lowerQueued
		if lowerQueued > 0 && room < min(maxLower/2, sendfileReadChunk) {
			return pumped > 0, false, nil
		}

		fq.mu.Lock()
		if fq.lenLocked() == 0 {
			if fq.active {
				fq.active = false
				c.filePumps.Add(-1)
			}
			fq.mu.Unlock()
			return pumped > 0, false, nil
		}
		seg := fq.frontLocked()
		if seg.remain > 0 {
			file := seg.file
			off := seg.offset
			step := min(seg.remain, int64(sendfileReadChunk))
			if int64(room) < step {
				step = int64(room)
			}
			fq.mu.Unlock()

			if buf == nil {
				buf = bytebuf.AcquireBuffer(sendfileReadChunk)
			}
			chunk := buf.AvailableBuffer()[:step]
			nr, rerr := file.ReadAt(chunk, off)
			if nr == 0 {
				if rerr == nil || rerr == io.EOF {
					return pumped > 0, false, io.ErrUnexpectedEOF
				}
				return pumped > 0, false, rerr
			}
			nw, werr := l.conn.OnWrite(layerCtx{l}, chunk[:nr])
			if nw > 0 {
				var closeMe *os.File
				fq.mu.Lock()
				if fq.lenLocked() > 0 {
					seg := fq.frontLocked()
					seg.offset += int64(nw)
					seg.remain -= int64(nw)
					fq.fileBytes -= int64(nw)
					fq.pending.Add(-int64(nw))
					if seg.remain == 0 && seg.trailing.Empty() {
						closeMe = seg.file
						fq.popFrontLocked()
						if fq.lenLocked() == 0 && fq.active {
							fq.active = false
							c.filePumps.Add(-1)
						}
					}
				}
				fq.mu.Unlock()
				if closeMe != nil {
					_ = closeMe.Close()
				}
				pumped += nw
			}
			if werr != nil {
				if errors.Is(werr, ErrOutboundOverflow) {
					if l.isTop() {
						c.noteRefused(werr)
					}
					return pumped > 0, false, nil
				}
				if c.state.Load()&stackPhaseMask == stackDraining && errors.Is(werr, net.ErrClosed) {
					l.closeFiles()
					return pumped > 0, false, nil
				}
				return pumped > 0, false, werr
			}
			if nw < nr {
				return pumped > 0, false, io.ErrShortWrite
			}
			if int64(nr) < step {
				if rerr == nil || rerr == io.EOF {
					return pumped > 0, false, io.ErrUnexpectedEOF
				}
				return pumped > 0, false, rerr
			}
			continue
		}

		// File range finished; close its descriptor before draining trailing bytes.
		var closeMe *os.File
		if seg.file != nil {
			closeMe = seg.file
			seg.file = nil
		}
		if !seg.trailing.Empty() {
			// Keep trailingBytes and pending accounted until OnWrite completes:
			// decrementing beforehand would let a concurrent Write see pending==0
			// and bypass the queue ahead of blk (violating FIFO) or leave a
			// transient hole in OutboundBuffered.
			blk := seg.trailing.PopBlock()
			blen := int64(blk.Len())
			fq.mu.Unlock()
			if closeMe != nil {
				_ = closeMe.Close()
			}
			nw, werr := l.conn.OnWrite(layerCtx{l}, blk.Bytes())
			if werr != nil {
				if errors.Is(werr, ErrOutboundOverflow) {
					if nw > 0 {
						blk.Discard(nw)
						pumped += nw
					}
					fq.mu.Lock()
					if fq.lenLocked() > 0 {
						if nw > 0 {
							fq.trailingBytes -= int64(nw)
							fq.pending.Add(-int64(nw))
						}
						fq.frontLocked().trailing.PrependOwned(blk)
					} else {
						bytebuf.ReleaseBuffer(blk)
					}
					fq.mu.Unlock()
					if l.isTop() {
						c.noteRefused(werr)
					}
					return pumped > 0, false, nil
				}
				fq.mu.Lock()
				if fq.lenLocked() > 0 {
					fq.trailingBytes -= blen
					fq.pending.Add(-blen)
				}
				fq.mu.Unlock()
				bytebuf.ReleaseBuffer(blk)
				if c.state.Load()&stackPhaseMask == stackDraining && errors.Is(werr, net.ErrClosed) {
					l.closeFiles()
					return pumped > 0, false, nil
				}
				return pumped > 0, false, werr
			}
			bytebuf.ReleaseBuffer(blk)
			fq.mu.Lock()
			if fq.lenLocked() > 0 {
				fq.trailingBytes -= blen
				fq.pending.Add(-blen)
				front := fq.frontLocked()
				if front.remain == 0 && front.trailing.Empty() {
					fq.popFrontLocked()
					if fq.lenLocked() == 0 && fq.active {
						fq.active = false
						c.filePumps.Add(-1)
					}
				}
			}
			fq.mu.Unlock()
			if nw < int(blen) {
				return pumped > 0, false, io.ErrShortWrite
			}
			pumped += nw
			continue
		}

		fq.popFrontLocked()
		drainedAll := fq.lenLocked() == 0
		if drainedAll && fq.active {
			fq.active = false
			c.filePumps.Add(-1)
		}
		fq.mu.Unlock()
		if closeMe != nil {
			_ = closeMe.Close()
		}
		if drainedAll {
			return pumped > 0, false, nil
		}
	}

	// Hit per-turn budget; if more remains and lower still has room, ask for
	// another turn once this one leaves.
	return pumped > 0, fq.pending.Load() > 0 && l.lowerHeldAndQueued() < maxLower, nil
}

func (l *layerNode) closeFiles() {
	fq := l.files.Load()
	if fq == nil {
		return
	}
	fq.mu.Lock()
	var files []*os.File
	for i := fq.head; i < len(fq.segs); i++ {
		seg := &fq.segs[i]
		if seg.file != nil {
			files = append(files, seg.file)
			seg.file = nil
		}
		seg.trailing.Reset()
	}
	fq.segs = nil
	fq.head = 0
	fq.fileBytes = 0
	fq.trailingBytes = 0
	fq.pending.Store(0)
	if fq.active {
		fq.active = false
		l.stack.filePumps.Add(-1)
	}
	fq.mu.Unlock()
	for _, f := range files {
		_ = f.Close()
	}
}

func clampInt64ToInt(v int64) int {
	if v > int64(math.MaxInt) {
		return math.MaxInt
	}
	if v < 0 {
		return 0
	}
	return int(v)
}
