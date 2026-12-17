//go:build (windows || stdio) && !race

package uio

import (
	"testing"
)

func TestStdWriteOwnedReusesAllocation(t *testing.T) {
	conn := &fdConn{commonConn: commonConn{entry: (&Events{MaxOutboundBuffered: -1}).plainEntry()}, writeSig: make(chan struct{}, 1)}
	payload := make([]byte, 1024)
	write := func() {
		buffer := AcquireBuffer(len(payload))
		dst := buffer.AvailableBuffer()[:len(payload)]
		buffer.CommitWrite(copy(dst, payload))
		if _, err := conn.WriteOwned(buffer); err != nil {
			panic(err)
		}
		conn.outbound.Reset()
		select {
		case <-conn.writeSig:
		default:
		}
	}
	write()
	if allocations := testing.AllocsPerRun(1000, write); allocations != 0 {
		t.Fatalf("WriteOwned allocations = %v, want 0", allocations)
	}
}

func TestStdDrainOutboundAllocatesNothing(t *testing.T) {
	raw := newStdRegistrationConn(30004)
	raw.openReturned.Store(true)
	conn := &fdConn{commonConn: commonConn{entry: (&Events{MaxOutboundBuffered: -1}).plainEntry()}, conn: raw, writeSig: make(chan struct{}, 1)}
	payload := make([]byte, 64)
	drain := func() {
		if _, err := conn.Write(payload); err != nil {
			panic(err)
		}
		if err := conn.drainOutbound(); err != nil {
			panic(err)
		}
		select {
		case <-conn.writeSig:
		default:
		}
	}
	drain()
	if allocations := testing.AllocsPerRun(1000, drain); allocations != 0 {
		t.Fatalf("drain allocations = %v, want 0", allocations)
	}
}

func TestStdLargeWritevReusesAllocation(t *testing.T) {
	conn := &fdConn{commonConn: commonConn{entry: (&Events{MaxOutboundBuffered: -1}).plainEntry()}, writeSig: make(chan struct{}, 1)}
	hdr := []byte{0x81, 0x7E, 0x00, 0x00}
	payload := make([]byte, 128<<10)
	vec := [][]byte{hdr, payload}
	writev := func() {
		if _, err := conn.Writev(vec); err != nil {
			panic(err)
		}
		conn.outbound.Reset()
		select {
		case <-conn.writeSig:
		default:
		}
	}
	writev()
	if allocations := testing.AllocsPerRun(200, writev); allocations != 0 {
		t.Fatalf("std large Writev allocations = %v, want 0", allocations)
	}
	write := func() {
		if _, err := conn.Write(payload); err != nil {
			panic(err)
		}
		conn.outbound.Reset()
		select {
		case <-conn.writeSig:
		default:
		}
	}
	write()
	if allocations := testing.AllocsPerRun(200, write); allocations != 0 {
		t.Fatalf("std large Write allocations = %v, want 0", allocations)
	}
}
