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

package blockio

import (
	"errors"
	"io"
	"os"

	"github.com/urpc/uio"
)

// ReadFrom transmits data from r to c. For regular [*os.File] sources (including
// wrapped in [*io.LimitedReader]), ReadFrom fast-paths through [uio.SendFile]
// so plain native streams use zero-copy sendfile(2), falling back automatically
// to backpressure-controlled chunked writes when the transport refuses a whole
// range (for example on layered TLS, multiplexed streams, portable stdio, or a
// small MaxOutboundBuffered). Non-file readers copy through [Conn.Write].
func (c *Conn) ReadFrom(r io.Reader) (int64, error) {
	file, limit := fileOf(r)
	if file == nil {
		return io.Copy(writerOnly{c}, r)
	}
	fi, err := file.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return io.Copy(writerOnly{c}, r)
	}
	off, err := file.Seek(0, io.SeekCurrent)
	if err != nil {
		return io.Copy(writerOnly{c}, r)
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

	if c.onTurn() {
		return 0, ErrOnTurn
	}
	c.gate.wmu.Lock()
	defer c.gate.wmu.Unlock()

	if err := c.gate.waitRoom(0, false, 0); err != nil {
		return 0, err
	}

	var total int64
	// Submit file ranges in bounded writeWindow slices so SetWriteDeadline
	// stops further queuing promptly instead of handing a multi-gigabyte file
	// to the transport before the first deadline check.
	for total < want {
		step := min(want-total, int64(writeWindow))
		fallback := false
		for attempt := range 2 {
			if err := c.gate.waitRoom(0, false, 0); err != nil {
				return total, err
			}
			beforeSeq := c.gate.seq.Load()
			sent, err := uio.SendFile(c.raw, file, -1, step)
			total += sent
			if limit != nil {
				limit.N -= sent
			}
			if err == nil {
				if sent == 0 {
					return total, c.gate.waitRoom(0, false, 0)
				}
				break
			}
			if !errors.Is(err, uio.ErrOutboundOverflow) {
				return total, err
			}
			// If the queue had bytes ahead of us on a native stream with a small
			// MaxOutboundBuffered, wait once for progress and retry SendFile before
			// falling back to userspace chunks.
			if attempt == 0 && sent == 0 && c.raw.OutboundBuffered() > 0 {
				if werr := c.gate.waitRoom(0, true, beforeSeq); werr != nil {
					return total, werr
				}
				continue
			}
			fallback = true
			break
		}
		if fallback {
			break
		}
	}
	if total >= want {
		// Wait until the range is mostly on the wire, matching socket semantics.
		return total, c.gate.waitRoom(0, false, 0)
	}

	// Fallback for transports where SendFile buffers in userspace and refused
	// the whole range (layered stacks, umux, stdio/Windows, or tiny limits).
	blk := windowBlocks.Get().(*windowBlock)
	defer func() {
		blk.r, blk.w, blk.next = 0, 0, nil
		windowBlocks.Put(blk)
	}()

	for total < want {
		step := int64(len(blk.buf))
		if left := want - total; left < step {
			step = left
		}
		nr, rerr := file.Read(blk.buf[:step])
		if nr > 0 {
			nw, werr := c.gate.writeLocked(blk.buf[:nr])
			total += int64(nw)
			if limit != nil {
				limit.N -= int64(nw)
			}
			if werr != nil {
				return total, werr
			}
		}
		if rerr == io.EOF || nr == 0 {
			break
		}
		if rerr != nil {
			return total, rerr
		}
	}
	return total, c.gate.waitRoom(0, false, 0)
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

// writerOnly hides ReadFrom so io.Copy falls back to Conn.Write without recursing.
type writerOnly struct{ io.Writer }

var _ io.ReaderFrom = (*Conn)(nil)
