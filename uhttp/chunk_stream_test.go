/*
 * Copyright 2024 the urpc project
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *      http://www.apache.org/licenses/LICENSE-2.0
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
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/urpc/uio"
)

// fakeChunkConn models the real inbound: persistent blocks plus one borrowed
// tail (the latest read), so a size line can span blocks exactly as it does on
// a socket. PeekChunk sees only the first block; ReserveInbound gathers across
// them. Only the methods the decoder calls are implemented.
type fakeChunkConn struct {
	uio.Conn
	blocks [][]byte
	tail   []byte
}

func (c *fakeChunkConn) PeekChunk() []byte {
	if len(c.blocks) > 0 {
		return c.blocks[0]
	}
	return c.tail
}

func (c *fakeChunkConn) InboundBuffered() int {
	n := len(c.tail)
	for _, b := range c.blocks {
		n += len(b)
	}
	return n
}

func (c *fakeChunkConn) Discard(n int) (int, error) {
	total := 0
	for len(c.blocks) > 0 && n > 0 {
		b := c.blocks[0]
		take := min(n, len(b))
		c.blocks[0] = b[take:]
		n -= take
		total += take
		if len(c.blocks[0]) == 0 {
			c.blocks = c.blocks[1:]
		}
	}
	if n > 0 {
		take := min(n, len(c.tail))
		c.tail = c.tail[take:]
		total += take
	}
	return total, nil
}

func (c *fakeChunkConn) ReserveInbound(int) error {
	var all []byte
	for _, b := range c.blocks {
		all = append(all, b...)
	}
	all = append(all, c.tail...)
	c.blocks = [][]byte{all}
	c.tail = nil
	return nil
}

// flush models the end of a read turn: the leftover borrowed tail becomes a
// persistent block.
func (c *fakeChunkConn) flush() {
	if len(c.tail) > 0 {
		c.blocks = append(c.blocks, c.tail)
		c.tail = nil
	}
}

// runChunkStream feeds buf to a fresh decoder in reads of step bytes and returns
// whether the body completed, its error, and the decoded bytes on completion.
func runChunkStream(buf []byte, step, maxTrail int) (done bool, err error, decoded []byte) {
	fc := &fakeChunkConn{}
	body := newStreamBody(nil)
	var trailer Header
	dec := &chunkStream{max: 1 << 30, maxTrail: maxTrail, trailer: &trailer}
	for off := 0; off < len(buf); off += step {
		fc.tail = buf[off:min(off+step, len(buf))]
		_, _ = dec.feed(fc, body)
		fc.flush()
		if dec.done || dec.err != nil {
			break
		}
	}
	if dec.err != nil {
		return false, dec.err, nil
	}
	if !dec.done {
		return false, nil, nil
	}
	body.finish()
	ab := &asyncBody{src: body, remaining: -1, consumed: &atomic.Bool{}}
	out, _ := io.ReadAll(ab)
	return true, nil, out
}

// refDecode decodes a well-formed chunked body (through its 0 chunk) for
// comparison with the streaming decoder.
func refDecode(buf []byte) []byte {
	var out []byte
	for {
		i := bytes.Index(buf, crlf)
		line := buf[:i]
		buf = buf[i+2:]
		if ext := bytes.IndexByte(line, ';'); ext >= 0 {
			line = trimTrailingBWS(line[:ext])
		}
		size, _ := parseHex(line)
		if size == 0 {
			return out
		}
		out = append(out, buf[:size]...)
		buf = buf[size+2:]
	}
}

// chunkOracle is a reference whole-buffer chunked framing validator used to
// differential-test chunkStream under arbitrary read splits.
func chunkOracle(buf []byte, maxTrailer int) (end int, ok bool) {
	off := 0
	for {
		lf := bytes.IndexByte(buf[off:], '\n')
		if lf <= 0 || buf[off+lf-1] != '\r' || lf-1 > maxChunkLine {
			return 0, false
		}
		i := lf - 1
		line := buf[off : off+i]
		if ext := bytes.IndexByte(line, ';'); ext >= 0 {
			if !validChunkExt(line[ext:]) {
				return 0, false
			}
			line = trimTrailingBWS(line[:ext])
		}
		size, valid := parseHex(line)
		if !valid {
			return 0, false
		}
		off += i + 2
		if size == 0 {
			trailStart := off
			for {
				lf := bytes.IndexByte(buf[off:], '\n')
				if lf <= 0 || buf[off+lf-1] != '\r' {
					return 0, false
				}
				j := lf - 1
				field := buf[off : off+j]
				off += j + 2
				if off-trailStart > maxTrailer {
					return 0, false
				}
				if j == 0 {
					return off, true
				}
				if checkTrailerLine(field) != nil {
					return 0, false
				}
			}
		}
		if int64(len(buf)-off) < size+2 {
			return 0, false
		}
		if buf[off+int(size)] != '\r' || buf[off+int(size)+1] != '\n' {
			return 0, false
		}
		off += int(size) + 2
	}
}

// checkChunkStream compares the streaming decoder with the reference oracle
// over the same bytes: a body the oracle accepts whole, the stream accepts with
// the same decoded bytes; a body the oracle refuses, the stream never completes.
func checkChunkStream(t *testing.T, buf []byte, step, maxTrail int) {
	t.Helper()
	end, done := chunkOracle(buf, maxTrail)
	sdone, serr, decoded := runChunkStream(buf, step, maxTrail)
	if done {
		if !sdone || serr != nil {
			t.Fatalf("oracle accepts %q (end %d) but stream done=%v err=%v", buf, end, sdone, serr)
		}
		if want := refDecode(buf[:end]); !bytes.Equal(decoded, want) {
			t.Fatalf("stream decoded %q, want %q for %q", decoded, want, buf)
		}
	} else if sdone {
		t.Fatalf("oracle refuses %q but stream completed with %q", buf, decoded)
	}
}

// Generated bodies — well formed, truncated, corrupted, with extensions and
// trailers — reach the walk's conclusions however they are split into reads.
func TestChunkStreamMatchesScan(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	for n := range 3000 {
		var b bytes.Buffer
		for range rng.IntN(6) {
			size := rng.IntN(40)
			if size == 0 {
				size = 1
			}
			fmt.Fprintf(&b, "%x", size)
			if rng.IntN(4) == 0 {
				b.WriteString(";ext=v")
			}
			b.WriteString("\r\n")
			b.Write(bytes.Repeat([]byte{'a' + byte(n%26)}, size))
			b.WriteString("\r\n")
		}
		b.WriteString("0\r\n")
		for range rng.IntN(3) {
			fmt.Fprintf(&b, "X-T%d: %s\r\n", n, strings.Repeat("v", rng.IntN(30)))
		}
		b.WriteString("\r\n")
		if rng.IntN(3) == 0 {
			b.WriteString("GET / HTTP/1.1\r\n")
		}
		buf := b.Bytes()
		switch rng.IntN(4) {
		case 0:
			buf = buf[:rng.IntN(len(buf)+1)]
		case 1:
			buf[rng.IntN(len(buf))] = byte(rng.IntN(256))
		}
		for _, step := range []int{1, 2, 3, 7, 64, len(buf) + 1} {
			checkChunkStream(t, buf, max(step, 1), 1+rng.IntN(64))
		}
	}
}

func FuzzChunkStreamMatchesScan(f *testing.F) {
	for _, seed := range []string{
		"5\r\nhello\r\n0\r\n\r\n",
		"5;ext=val\r\nhello\r\n6\r\n world\r\n0\r\nX-T: v\r\n\r\n",
		"5\r\nhel",
		"0\r\n\r\nGET / HTTP/1.1\r\n",
		"5x\r\nhello\r\n0\r\n\r\n",
		"1\r\na\r\n1\r\nb\r\n0\r\n\r\n",
	} {
		f.Add([]byte(seed), uint8(1), uint8(16))
	}
	f.Fuzz(func(t *testing.T, buf []byte, step, maxTrail uint8) {
		checkChunkStream(t, buf, int(step)+1, int(maxTrail)+1)
	})
}
