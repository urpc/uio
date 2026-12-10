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

package ukcp

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/ukcp/internal/kcp"
)

// tightWriteCapLayer rejects individual Lower().Write calls larger than limit
// with ErrOutboundOverflow, modeling a bounded stream transport below ukcp.
type tightWriteCapLayer struct{ limit int }

func (l tightWriteCapLayer) Attach(uio.LayerContext) uio.LayerHandler {
	return tightWriteCapHandler{limit: l.limit}
}

type tightWriteCapHandler struct {
	uio.PassThrough
	limit int
}

func (h tightWriteCapHandler) OnWrite(ctx uio.LayerContext, p []byte) (int, error) {
	if len(p) > h.limit {
		return 0, uio.ErrOutboundOverflow
	}
	return ctx.Lower().Write(p)
}

// TestStreamLowerTightOutboundLimitDoesNotDropIntoDeadLink reproduces H6: when
// ukcp runs over a stream lower transport whose single-write limit is smaller
// than SendWindow*MTU, a burst of OnWrite calls accepted into KCP's send window
// must be flushed in bounded batches rather than coalesced into one oversized
// Lower().Write(c.out) that overflows and silently drops all segments.
func TestStreamLowerTightOutboundLimitDoesNotDropIntoDeadLink(t *testing.T) {
	const totalPayload = 64 << 10
	want := bytes.Repeat([]byte("K"), totalPayload)

	gotCh := make(chan []byte, 1)
	errCh := make(chan error, 2)
	var recvBuf bytes.Buffer

	opts := Options{
		SendWindow:  128,
		RecvWindow:  128,
		MaxBuffered: 256 << 10,
	}

	srvEv := &uio.Events{
		Handler: uio.FuncHandler{
			Read: func(c uio.Conn) error {
				for {
					chunk := c.PeekChunk()
					if len(chunk) == 0 {
						break
					}
					recvBuf.Write(chunk)
					_, _ = c.Discard(len(chunk))
				}
				if recvBuf.Len() >= totalPayload {
					select {
					case gotCh <- append([]byte(nil), recvBuf.Bytes()...):
					default:
					}
				}
				return nil
			},
			Close: func(_ uio.Conn, err error) {
				if err != nil {
					select {
					case errCh <- err:
					default:
					}
				}
			},
		},
	}
	srvStarted := make(chan struct{})
	srvEv.Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(srvStarted) }}
	srvDone := make(chan error, 1)
	go func() { srvDone <- srvEv.Serve() }()
	<-srvStarted
	t.Cleanup(func() {
		_ = srvEv.Close(nil)
		<-srvDone
	})

	ln, err := srvEv.Listen("tcp://127.0.0.1:0", uio.WithLayers(ServerLayer(opts)))
	if err != nil {
		t.Fatal(err)
	}

	cliEv := &uio.Events{
		Handler: uio.FuncHandler{
			Close: func(_ uio.Conn, err error) {
				if err != nil {
					select {
					case errCh <- err:
					default:
					}
				}
			},
		},
	}
	cliStarted := make(chan struct{})
	cliEv.Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(cliStarted) }}
	cliDone := make(chan error, 1)
	go func() { cliDone <- cliEv.Serve() }()
	<-cliStarted
	t.Cleanup(func() {
		_ = cliEv.Close(nil)
		<-cliDone
	})

	cliConn, err := cliEv.Dial("tcp://"+ln.Addr().String(),
		uio.WithLayers(tightWriteCapLayer{limit: 16 << 10}, ClientLayer(opts)))
	if err != nil {
		t.Fatal(err)
	}
	defer cliConn.Close()

	// Write four 16 KiB chunks (each <= 24 KiB MaxOutboundBuffered, total 64 KiB > 24 KiB).
	for off := 0; off < len(want); off += 16 << 10 {
		if _, err := cliConn.Write(want[off : off+(16<<10)]); err != nil {
			t.Fatalf("Write at %d: %v", off, err)
		}
	}

	select {
	case got := <-gotCh:
		if !bytes.Equal(got, want) {
			t.Fatalf("received payload mismatch (len=%d, want %d)", len(got), len(want))
		}
	case cerr := <-errCh:
		t.Fatalf("connection failed prematurely under tight stream MaxOutboundBuffered: %v", cerr)
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("ukcp over stream lower deadlocked/dropped segments on Lower().Write ErrOutboundOverflow")
	}
}

// TestCompoundPacketDuplicateAckPushBounded reproduces M4: feeding a compound
// packet containing 50 duplicate PUSH segments for the same sn must not bloat
// acklist with 50 duplicate ACK entries.
func TestCompoundPacketDuplicateAckPushBounded(t *testing.T) {
	const conv = uint32(0x11223344)
	engine := kcp.NewKCP(conv, func([]byte, int) {})
	engine.WndSize(128, 128)

	// Build a single 25-byte PUSH segment (24B header + 1B payload) for sn=0,
	// repeated 50 times in one compound datagram.
	var seg [25]byte
	binary.LittleEndian.PutUint32(seg[0:4], conv)
	seg[4] = kcp.IKCP_CMD_PUSH
	seg[5] = 0
	binary.LittleEndian.PutUint16(seg[6:8], 128)
	binary.LittleEndian.PutUint32(seg[8:12], 100) // ts
	binary.LittleEndian.PutUint32(seg[12:16], 0)  // sn = 0
	binary.LittleEndian.PutUint32(seg[16:20], 0)  // una = 0
	binary.LittleEndian.PutUint32(seg[20:24], 1)  // len = 1
	seg[24] = 'x'

	compound := bytes.Repeat(seg[:], 50)
	if _, ret := engine.InputBatch(compound); ret != 0 {
		t.Fatalf("InputBatch ret = %d, want 0", ret)
	}
	if got := engine.PendingAckCount(); got != 1 {
		t.Fatalf("PendingAckCount after 50 duplicate PUSH segments in one packet = %d, want 1", got)
	}
}
