package handshake

import (
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"testing"
)

func TestWriteAcceptKey24MatchesStdlib(t *testing.T) {
	// RFC 6455 section 1.3 test vector.
	var got [sha1Base64Size]byte
	writeAcceptKey24(got[:], "dGhlIHNhbXBsZSBub25jZQ==")
	if string(got[:]) != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" {
		t.Fatalf("RFC 6455 vector: got %q, want %q", got[:], "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=")
	}

	var raw [16]byte
	for i := 0; i < 2000; i++ {
		if _, err := rand.Read(raw[:]); err != nil {
			t.Fatal(err)
		}
		key := base64.StdEncoding.EncodeToString(raw[:])
		sum := sha1.Sum([]byte(key + webSocketGUID))
		want := base64.StdEncoding.EncodeToString(sum[:])

		writeAcceptKey24(got[:], key)
		if string(got[:]) != want {
			t.Fatalf("key %q: got %q, want %q", key, got[:], want)
		}
	}
}
