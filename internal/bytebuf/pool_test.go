package bytebuf

import (
	"fmt"
	"testing"
)

func TestBufferPoolSizeClasses(t *testing.T) {
	for _, test := range []struct {
		requested int
		capacity  int
	}{
		{1, 512},
		{16, 512},
		{17, 512},
		{64, 512},
		{65, 512},
		{1024, 1024},
		{65536, 65536},
		{65537, 65537},
	} {
		buffer := getBuffer(test.requested)
		if got := buffer.Cap(); got != test.capacity {
			t.Errorf("getBuffer(%d) capacity = %d, want %d", test.requested, got, test.capacity)
		}
		putBuffer(buffer)
	}
}

func TestLargeOwnedSubClassAvoidsDoubleBloat(t *testing.T) {
	for _, tc := range []struct {
		req  int
		want int
	}{
		{64<<10 + 11, 72 << 10},    // 64KiB+11B -> 72KiB (instead of 128KiB)
		{128 << 10, 128 << 10},     // exact 128KiB -> 128KiB
		{128<<10 + 1, 144 << 10},   // 128KiB+1B -> 144KiB (instead of 256KiB)
		{256<<10 + 11, 288 << 10},  // 256KiB+11B -> 288KiB (instead of 512KiB)
		{1<<20 + 14, 1152 << 10},   // 1MiB+14B -> 1.125MiB (instead of 2MiB)
		{2<<20 + 11, 2304 << 10},   // 2MiB+11B -> 2.25MiB (instead of 4MiB)
		{4<<20 + 11, 4608 << 10},   // 4MiB+11B -> 4.5MiB (instead of 8MiB)
		{16 << 20, 16 << 20},       // exact 16MiB max pooled class
		{16<<20 + 17, 16<<20 + 17}, // > 16MiB allocates exact size and is not retained
	} {
		b := AcquireBuffer(tc.req)
		if got := b.Cap(); got != tc.want {
			t.Fatalf("AcquireBuffer(%d) cap = %d, want %d", tc.req, got, tc.want)
		}
		if tc.req <= maxOwnedBlock && b.Cap()%8192 != 0 {
			t.Fatalf("AcquireBuffer(%d) cap %d is not 8KiB page-aligned", tc.req, b.Cap())
		}
		ReleaseBuffer(b)

		// Also verify getBlock (used by CompositeBuffer.Gather / ReserveInbound).
		blk := getBlock(tc.req)
		if got := blk.Cap(); got != tc.want {
			t.Fatalf("getBlock(%d) cap = %d, want %d", tc.req, got, tc.want)
		}
		ReleaseBuffer(blk)
	}

	// Non-class grown buffer is safely ignored on ReleaseBuffer without corrupting buckets.
	odd := NewBuffer(make([]byte, 0, 100000))
	odd.poolKind = ownedBufferPool
	ReleaseBuffer(odd)
}

func TestCloneHelpersPoolLargeBlocks(t *testing.T) {
	// Small sizes stay on power-of-two bufferPool; (64KiB, 16MiB] use
	// 1/8-octave largeOwnedPools; >16MiB allocate exact size and are dropped.
	for _, tc := range []struct {
		name    string
		size    int
		wantCap int
	}{
		{"small_64B", 64, 512},
		{"boundary_64KiB", maxCopiedBlock, maxCopiedBlock},
		{"just_above_64KiB", maxCopiedBlock + 4, 72 << 10},
		{"ws_large_110KiB", 110 << 10, 112 << 10},
		{"ws_large_128KiB_hdr", 128<<10 + 4, 144 << 10},
		{"large_1MiB_hdr", 1<<20 + 14, 1152 << 10},
		{"over_max_owned", maxOwnedBlock + 19, maxOwnedBlock + 19},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := make([]byte, tc.size)
			payload[0] = 0xAA
			payload[tc.size-1] = 0x55

			// 1. CloneBuffer
			b := CloneBuffer(payload)
			if b.Cap() != tc.wantCap || b.Len() != tc.size {
				t.Fatalf("CloneBuffer(%d): cap=%d len=%d, want cap=%d", tc.size, b.Cap(), b.Len(), tc.wantCap)
			}
			if got := b.Bytes(); got[0] != 0xAA || got[len(got)-1] != 0x55 {
				t.Fatalf("CloneBuffer(%d) content mismatch", tc.size)
			}
			ReleaseBuffer(b)

			// 2. CloneBuffers (WS frame header + payload shape)
			hdr := []byte{0x81, 0x7E, 0x00, 0x00}
			body := payload[:tc.size-len(hdr)]
			vec := [][]byte{hdr, body}
			vb := CloneBuffers(vec, tc.size)
			if vb.Cap() != tc.wantCap || vb.Len() != tc.size {
				t.Fatalf("CloneBuffers(%d): cap=%d len=%d, want cap=%d", tc.size, vb.Cap(), vb.Len(), tc.wantCap)
			}
			if got := vb.Bytes(); got[0] != 0x81 || got[len(hdr)] != 0xAA {
				t.Fatalf("CloneBuffers(%d) content mismatch", tc.size)
			}
			ReleaseBuffer(vb)

			// 3. CloneBuffersFrom (partial direct writev suffix)
			const skip = 3
			rem := tc.size - skip
			wantRemCap := tc.wantCap
			if rem <= maxCopiedBlock {
				if rem <= 512 {
					wantRemCap = 512
				} else {
					wantRemCap = maxCopiedBlock
				}
			} else if rem <= maxOwnedBlock {
				wantRemCap, _ = largeSubClass(rem)
			} else {
				wantRemCap = rem
			}
			fb := CloneBuffersFrom(vec, skip, rem)
			if fb.Cap() != wantRemCap || fb.Len() != rem {
				t.Fatalf("CloneBuffersFrom(%d, skip=%d): cap=%d len=%d, want cap=%d len=%d", tc.size, skip, fb.Cap(), fb.Len(), wantRemCap, rem)
			}
			if got := fb.Bytes(); got[0] != hdr[skip] || got[len(hdr)-skip] != 0xAA {
				t.Fatalf("CloneBuffersFrom(%d) content mismatch", tc.size)
			}
			ReleaseBuffer(fb)
		})
	}
}

func TestCloneAndCompositeWriteReuseLargeBlocks(t *testing.T) {
	// Verify pointer reuse across ReleaseBuffer / CompositeBuffer.Reset with
	// bounded retries so the check remains deterministic even under -race
	// (where sync.Pool randomly drops ~25% of Puts).
	const size = 110 << 10 // 110 KiB -> 112 KiB sub-class
	payload := make([]byte, size)
	payload[0], payload[size-1] = 0x11, 0x22
	hdr := []byte{0x81, 0x7E, 0x00, 0x00}
	vec := [][]byte{hdr, payload[len(hdr):]}

	reused := false
	for range 64 {
		b1 := CloneBuffers(vec, size)
		ptr1 := &b1.Bytes()[0]
		ReleaseBuffer(b1)
		b2 := CloneBuffers(vec, size)
		ptr2 := &b2.Bytes()[0]
		ReleaseBuffer(b2)
		if ptr1 == ptr2 {
			reused = true
			break
		}
	}
	if !reused {
		t.Fatalf("CloneBuffers(%d) never reused pooled backing array", size)
	}

	// CompositeBuffer.Write & WriteString must also reuse largeOwnedPools.
	var cb CompositeBuffer
	strPayload := string(payload)
	cbReused := false
	for range 64 {
		if _, err := cb.Write(payload); err != nil {
			t.Fatal(err)
		}
		if capBytes := cb.Cap(); capBytes != 112<<10 {
			t.Fatalf("CompositeBuffer.Write(%d) cap = %d, want %d", size, capBytes, 112<<10)
		}
		ptr1 := &cb.PeekChunk()[0]
		cb.Reset()

		if _, err := cb.WriteString(strPayload); err != nil {
			t.Fatal(err)
		}
		ptr2 := &cb.PeekChunk()[0]
		cb.Reset()
		if ptr1 == ptr2 {
			cbReused = true
			break
		}
	}
	if !cbReused {
		t.Fatalf("CompositeBuffer.Write/WriteString(%d) never reused pooled backing array", size)
	}
}

var poolSink int

// BenchmarkAcquireRelease borrows a block the way a write batch does: acquire,
// fill a little, release.
func BenchmarkAcquireRelease(b *testing.B) {
	for _, size := range []int{1024, 8 << 10, 64 << 10, 1<<20 + 14, 4<<20 + 11} {
		b.Run(fmt.Sprintf("%d", size), func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				buffer := AcquireBuffer(size)
				buffer.AvailableBuffer()[:64][0] = 1
				buffer.CommitWrite(64)
				poolSink += buffer.Len()
				ReleaseBuffer(buffer)
			}
		})
	}
}

// BenchmarkCloneRelease copies a write into a pooled block and releases it
// after the send, as a Write from outside the connection's turn does.
func BenchmarkCloneRelease(b *testing.B) {
	for _, size := range []int{64, 1024, 100 << 10, 128<<10 + 4} {
		payload := make([]byte, size)
		b.Run(fmt.Sprintf("%d", size), func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				buffer := CloneBuffer(payload)
				poolSink += buffer.Len()
				ReleaseBuffer(buffer)
			}
		})
	}
}

// BenchmarkCloneBuffersRelease mirrors off-loop uws/Writev framing a header
// plus payload into a pooled outbound block.
func BenchmarkCloneBuffersRelease(b *testing.B) {
	hdr := []byte{0x81, 0x7E, 0x00, 0x00}
	for _, size := range []int{1024, 100 << 10, 128<<10 + 4} {
		vec := [][]byte{hdr, make([]byte, size-len(hdr))}
		b.Run(fmt.Sprintf("%d", size), func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				buffer := CloneBuffers(vec, size)
				poolSink += buffer.Len()
				ReleaseBuffer(buffer)
			}
		})
	}
}
