package handshake

import (
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"testing"
	"unsafe"
)

func TestWriteAcceptKey24MatchesStdlib(t *testing.T) {
	t.Logf("useHardwareSHA1=%v", useHardwareSHA1)

	// RFC 6455 section 1.3 test vector.
	const rfcKey = "dGhlIHNhbXBsZSBub25jZQ=="
	const rfcWant = "s3pPLMBiTxaQ9kYGzzhZRbK+xOo="
	var got, gotGeneric [sha1Base64Size]byte
	writeAcceptKey24(got[:], rfcKey)
	if string(got[:]) != rfcWant {
		t.Fatalf("RFC 6455 vector: got %q, want %q", got[:], rfcWant)
	}
	var hGen [5]uint32
	sha1Accept24Generic(&hGen, rfcKey)
	encodeAcceptBase64(gotGeneric[:], hGen[0], hGen[1], hGen[2], hGen[3], hGen[4])
	if string(gotGeneric[:]) != rfcWant {
		t.Fatalf("RFC 6455 generic vector: got %q, want %q", gotGeneric[:], rfcWant)
	}

	// Verify both aligned and genuinely unaligned 24-byte pointers (matching
	// fast.go's unsafe.String zero-copy view into network read buffers) across
	// 5,000 random challenges.
	var raw [16]byte
	var pad [64]byte
	for i := 0; i < 5000; i++ {
		if _, err := rand.Read(raw[:]); err != nil {
			t.Fatal(err)
		}
		enc := base64.StdEncoding.EncodeToString(raw[:])
		off := i & 15
		copy(pad[off:off+24], enc)
		key := unsafe.String(&pad[off], 24)

		var msg [60]byte
		copy(msg[:24], pad[off:off+24])
		copy(msg[24:], webSocketGUID)
		sum := sha1.Sum(msg[:])
		want := base64.StdEncoding.EncodeToString(sum[:])

		writeAcceptKey24(got[:], key)
		if string(got[:]) != want {
			t.Fatalf("iter %d (off=%d) key %q: got %q, want %q", i, off, key, got[:], want)
		}
		sha1Accept24Generic(&hGen, key)
		encodeAcceptBase64(gotGeneric[:], hGen[0], hGen[1], hGen[2], hGen[3], hGen[4])
		if string(gotGeneric[:]) != want {
			t.Fatalf("generic iter %d key %q: got %q, want %q", i, key, gotGeneric[:], want)
		}
	}

	// Also cover the runtime software fallback branch of sha1Accept24 when
	// useHardwareSHA1 is false.
	prevHW := useHardwareSHA1
	useHardwareSHA1 = false
	defer func() { useHardwareSHA1 = prevHW }()
	clear(got[:])
	writeAcceptKey24(got[:], rfcKey)
	if string(got[:]) != rfcWant {
		t.Fatalf("software fallback dispatch: got %q, want %q", got[:], rfcWant)
	}
}

func FuzzWriteAcceptKey24(f *testing.F) {
	f.Add("dGhlIHNhbXBsZSBub25jZQ==")
	f.Add("AAAAAAAAAAAAAAAAAAAAAA==")
	f.Add("/////////////////////w==")
	f.Fuzz(func(t *testing.T, key string) {
		if len(key) < 24 {
			return
		}
		key = key[:24]
		sum := sha1.Sum([]byte(key + webSocketGUID))
		want := base64.StdEncoding.EncodeToString(sum[:])

		var got, gotGen [sha1Base64Size]byte
		writeAcceptKey24(got[:], key)
		if string(got[:]) != want {
			t.Fatalf("hw/default mismatch for %q: got %q, want %q", key, got[:], want)
		}
		var h [5]uint32
		sha1Accept24Generic(&h, key)
		encodeAcceptBase64(gotGen[:], h[0], h[1], h[2], h[3], h[4])
		if string(gotGen[:]) != want {
			t.Fatalf("generic mismatch for %q: got %q, want %q", key, gotGen[:], want)
		}
	})
}

func BenchmarkWriteAcceptKey24(b *testing.B) {
	const key = "dGhlIHNhbXBsZSBub25jZQ=="
	b.Run("default_dispatch", func(b *testing.B) {
		var out [sha1Base64Size]byte
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			writeAcceptKey24(out[:], key)
		}
	})
	b.Run("scalar_generic", func(b *testing.B) {
		var out [sha1Base64Size]byte
		var h [5]uint32
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			sha1Accept24Generic(&h, key)
			encodeAcceptBase64(out[:], h[0], h[1], h[2], h[3], h[4])
		}
	})
}
