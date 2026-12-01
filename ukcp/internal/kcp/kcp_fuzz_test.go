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

package kcp

import (
	"encoding/binary"
	"testing"
)

func encodeRawKCPSeg(conv uint32, cmd, frg uint8, wnd uint16, ts, sn, una uint32, payload []byte) []byte {
	b := make([]byte, IKCP_OVERHEAD+len(payload))
	binary.LittleEndian.PutUint32(b[0:4], conv)
	b[4] = cmd
	b[5] = frg
	binary.LittleEndian.PutUint16(b[6:8], wnd)
	binary.LittleEndian.PutUint32(b[8:12], ts)
	binary.LittleEndian.PutUint32(b[12:16], sn)
	binary.LittleEndian.PutUint32(b[16:20], una)
	binary.LittleEndian.PutUint32(b[20:24], uint32(len(payload)))
	copy(b[24:], payload)
	return b
}

// FuzzKCPInputNeverPanics feeds arbitrary, truncated, out-of-order, and
// multi-segment datagrams into KCP in both stream and message modes and verifies
// that InputBatch, PopStreamSegment/Recv, and Flush never panic or overflow
// receive window bounds.
func FuzzKCPInputNeverPanics(f *testing.F) {
	const conv = uint32(0x11223344)
	f.Add([]byte{}, []byte{}, true)
	f.Add(encodeRawKCPSeg(conv, IKCP_CMD_PUSH, 0, 32, 10, 0, 0, []byte("hello")),
		encodeRawKCPSeg(conv, IKCP_CMD_ACK, 0, 32, 10, 0, 1, nil), true)
	f.Add(encodeRawKCPSeg(conv, IKCP_CMD_PUSH, 1, 32, 10, 0, 0, []byte("part1")),
		encodeRawKCPSeg(conv, IKCP_CMD_PUSH, 0, 32, 10, 1, 0, []byte("part2")), false)
	f.Add(encodeRawKCPSeg(conv, IKCP_CMD_WASK, 0, 0, 1, 0, 0, nil),
		encodeRawKCPSeg(conv, IKCP_CMD_WINS, 0, 64, 2, 0, 0, nil), true)
	// Bogus cmd, wrong conv, truncated header, oversized length field.
	f.Add(encodeRawKCPSeg(conv, 0xff, 0, 1, 0, 0, 0, []byte("x")),
		encodeRawKCPSeg(conv+1, IKCP_CMD_PUSH, 0, 32, 0, 0, 0, []byte("y")), true)
	badLen := encodeRawKCPSeg(conv, IKCP_CMD_PUSH, 0, 32, 0, 0, 0, []byte("short"))
	binary.LittleEndian.PutUint32(badLen[20:24], 0x7fffffff)
	f.Add(badLen, badLen[:12], false)

	f.Fuzz(func(t *testing.T, pkt1, pkt2 []byte, streamMode bool) {
		if len(pkt1) > 4096 {
			pkt1 = pkt1[:4096]
		}
		if len(pkt2) > 4096 {
			pkt2 = pkt2[:4096]
		}

		k := NewKCP(conv, func(buf []byte, size int) {
			if size < 0 || size > len(buf) {
				t.Fatalf("invalid output size=%d len=%d", size, len(buf))
			}
		})
		k.SetStreamMode(streamMode)
		k.NoDelay(1, 10, 2, 1)
		k.WndSize(32, 32)
		_ = k.Send([]byte("ping"))
		_ = k.Flush()

		needFlush1, _ := k.InputBatch(pkt1)
		needFlush2, _ := k.InputBatch(pkt2)

		// Receive buffer must stay bounded by rcv_wnd.
		if k.rcv_buf.Len() > int(k.rcv_wnd) {
			t.Fatalf("rcv_buf len %d > rcv_wnd %d", k.rcv_buf.Len(), k.rcv_wnd)
		}

		if streamMode {
			for {
				seg, ok := k.PopStreamSegment()
				if !ok {
					break
				}
				ReleasePayload(seg)
			}
		} else {
			var scratch [4096]byte
			for k.PeekSize() >= 0 {
				if n := k.Recv(scratch[:]); n < 0 {
					break
				}
			}
		}

		if needFlush1 || needFlush2 {
			_ = k.Flush()
		} else if k.HasPendingAckOrProbe() {
			k.FlushAckOnly()
		}
	})
}
