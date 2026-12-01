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

package utls

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// FuzzRecordCursor verifies that recordCursor never panics, preserves every
// byte across arbitrary input chunking and destination buffer sizes, and stops
// at every TLS record boundary without crossing into the next record.
func FuzzRecordCursor(f *testing.F) {
	makeRecord := func(typ byte, body []byte) []byte {
		rec := make([]byte, 5+len(body))
		rec[0] = typ
		rec[1], rec[2] = 0x03, 0x03
		binary.BigEndian.PutUint16(rec[3:5], uint16(len(body)))
		copy(rec[5:], body)
		return rec
	}

	f.Add([]byte{}, uint64(0), uint16(16))
	f.Add([]byte{0x16, 0x03, 0x03}, uint64(0x1111), uint16(1))
	f.Add(makeRecord(0x17, nil), uint64(0x01010101), uint16(5))
	f.Add(makeRecord(0x17, []byte("hello tls")), uint64(0x03020105), uint16(7))
	f.Add(append(makeRecord(0x16, []byte("abc")), makeRecord(0x17, []byte("defgh"))...), uint64(0x04070201), uint16(64))
	f.Add([]byte{0x17, 0x03, 0x03, 0xff, 0xff, 0x01, 0x02}, uint64(0x02020202), uint16(3))

	f.Fuzz(func(t *testing.T, data []byte, splitSeed uint64, dstLen uint16) {
		if len(data) > 64<<10 {
			data = data[:64<<10]
		}
		bufLen := int(dstLen%4096) + 1
		dst := make([]byte, bufLen)

		// Collect record boundary offsets implied by the raw stream.
		var wantBoundaries []int
		for pos := 0; pos+5 <= len(data); {
			recLen := int(binary.BigEndian.Uint16(data[pos+3 : pos+5]))
			end := pos + 5 + recLen
			if end > len(data) {
				break
			}
			wantBoundaries = append(wantBoundaries, end)
			pos = end
		}

		// Drive cursor with arbitrary input chunks.
		var cur recordCursor
		var out []byte
		var gotBoundaries []int
		seed := splitSeed
		for off := 0; off < len(data); {
			step := int(seed&0x1f) + 1
			seed = (seed >> 5) | (seed << 59)
			if off+step > len(data) {
				step = len(data) - off
			}
			chunk := data[off : off+step]
			for len(chunk) > 0 {
				n := cur.take(dst, chunk)
				if n <= 0 || n > len(chunk) || n > len(dst) {
					t.Fatalf("invalid take return n=%d (chunk=%d dst=%d)", n, len(chunk), len(dst))
				}
				out = append(out, dst[:n]...)
				chunk = chunk[n:]
				if cur.atBoundary() {
					gotBoundaries = append(gotBoundaries, len(out))
				}
			}
			off += step
		}

		if !bytes.Equal(out, data) {
			t.Fatalf("byte mismatch: got %d bytes, want %d bytes", len(out), len(data))
		}
		if len(gotBoundaries) != len(wantBoundaries) {
			t.Fatalf("boundary count = %d (%v), want %d (%v)", len(gotBoundaries), gotBoundaries, len(wantBoundaries), wantBoundaries)
		}
		for i := range wantBoundaries {
			if gotBoundaries[i] != wantBoundaries[i] {
				t.Fatalf("boundary[%d] = %d, want %d", i, gotBoundaries[i], wantBoundaries[i])
			}
		}
	})
}
