//go:build (linux || darwin || netbsd || freebsd || openbsd || dragonfly) && !stdio && !race

package uio

import (
	"testing"
)

func TestUnixWriteOwnedReusesAllocation(t *testing.T) {
	loop := &eventLoop{}
	conn := &fdConn{fd: -1}
	conn.entry = (&Events{WriteBufferedThreshold: 2048, MaxOutboundBuffered: -1}).plainEntry()
	conn.ioOwner.Store(currentGoroutineID())
	conn.loop = loop
	payload := make([]byte, 1024)
	write := func() {
		buffer := AcquireBuffer(len(payload))
		dst := buffer.AvailableBuffer()[:len(payload)]
		buffer.CommitWrite(copy(dst, payload))
		if _, err := conn.WriteOwned(buffer); err != nil {
			panic(err)
		}
		conn.out.bytes.Reset()
		conn.pending.Store(0)
	}
	write()
	if allocations := testing.AllocsPerRun(1000, write); allocations != 0 {
		t.Fatalf("WriteOwned allocations = %v, want 0", allocations)
	}
}

func TestUnixRejectedWriteOwnedReleasesBuffer(t *testing.T) {
	conn := &fdConn{}
	conn.entry = bareEntry()
	conn.close.phase.Store(closeRequested)
	payload := make([]byte, 1024)
	write := func() {
		buffer := AcquireBuffer(len(payload))
		_, _ = buffer.Write(payload)
		if _, err := conn.WriteOwned(buffer); err == nil {
			panic("closed connection accepted owned buffer")
		}
	}
	write()
	if allocations := testing.AllocsPerRun(1000, write); allocations != 0 {
		t.Fatalf("rejected WriteOwned allocations = %v, want 0", allocations)
	}
}

func TestUnixExternalLargeWritevReusesAllocation(t *testing.T) {
	loop := &eventLoop{}
	conn := &fdConn{fd: -1}
	conn.entry = (&Events{MaxOutboundBuffered: -1}).plainEntry()
	// Leave ioOwner and writeOpenedFlag unset so Write/Writev take the off-loop
	// CloneBuffer(s) path and queue without kicking an unstarted loop.
	conn.loop = loop
	hdr := []byte{0x81, 0x7E, 0x00, 0x00}
	payload := make([]byte, 128<<10)
	vec := [][]byte{hdr, payload}
	writev := func() {
		if _, err := conn.Writev(vec); err != nil {
			panic(err)
		}
		conn.out.bytes.Reset()
		conn.pending.Store(0)
	}
	writev()
	if allocations := testing.AllocsPerRun(200, writev); allocations != 0 {
		t.Fatalf("external large Writev allocations = %v, want 0", allocations)
	}
	write := func() {
		if _, err := conn.Write(payload); err != nil {
			panic(err)
		}
		conn.out.bytes.Reset()
		conn.pending.Store(0)
	}
	write()
	if allocations := testing.AllocsPerRun(200, write); allocations != 0 {
		t.Fatalf("external large Write allocations = %v, want 0", allocations)
	}
}
