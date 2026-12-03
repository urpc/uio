package uws

import (
	"bytes"
	"testing"
	"time"
)

func TestCopyShortAllLengths(t *testing.T) {
	for n := 0; n <= 32; n++ {
		src := make([]byte, n)
		for i := range src {
			src[i] = byte(i*17 + 3)
		}
		dst := make([]byte, n+4)
		for i := range dst {
			dst[i] = 0xAA
		}
		copyShort(dst[2:2+n], src)
		if dst[0] != 0xAA || dst[1] != 0xAA || dst[2+n] != 0xAA || dst[3+n] != 0xAA {
			t.Fatalf("len=%d: guard bytes corrupted: %x", n, dst)
		}
		if !bytes.Equal(dst[2:2+n], src) {
			t.Fatalf("len=%d: got %x, want %x", n, dst[2:2+n], src)
		}
	}
}

func TestDeadlineShardIntrusiveListLifecycle(t *testing.T) {
	shard := deadlineShard{started: true, poke: make(chan struct{}, 1)}
	now := time.Now().UnixNano()
	far := now + int64(time.Hour)
	later := far + int64(time.Minute)

	var n1, n2, n3 deadlineNode
	c1, c2, c3 := &Conn{}, &Conn{}, &Conn{}

	shard.armNode(&n1, c1, deadlineKindHandshake, far, 1, true)
	shard.armNode(&n2, c2, deadlineKindClose, later, 1, true)
	shard.armNode(&n3, c3, deadlineKindHandshake, later, 1, true)
	if !shard.hasNode(&n1) || !shard.hasNode(&n2) || !shard.hasNode(&n3) {
		t.Fatal("armed nodes not reported active")
	}

	// replace=false keeps the existing deadline and epoch and does not poke.
	select {
	case <-shard.poke:
	default:
	}
	shard.armNode(&n1, c1, deadlineKindHandshake, now, 2, false)
	select {
	case <-shard.poke:
		t.Fatal("replace=false on active node poked scanner")
	default:
	}
	shard.mu.Lock()
	if n1.at != far || n1.epoch != 1 {
		shard.mu.Unlock()
		t.Fatalf("replace=false mutated node: at=%d epoch=%d", n1.at, n1.epoch)
	}
	shard.mu.Unlock()

	// replace=true updates in place without duplicating the node.
	shard.armNode(&n1, c1, deadlineKindHandshake, later, 2, true)
	shard.mu.Lock()
	count := 0
	for p := shard.head; p != nil; p = p.next {
		count++
	}
	shard.mu.Unlock()
	if count != 3 {
		t.Fatalf("list length after in-place replace = %d, want 3", count)
	}

	// Canceling with a stale epoch must leave the node linked.
	shard.cancelNode(&n1, 1)
	if !shard.hasNode(&n1) {
		t.Fatal("stale epoch cancel unlinked node")
	}

	// Exercise middle (n2), tail (n3), and sole/head (n1) unlinking.
	shard.cancelNode(&n2, 1)
	if shard.hasNode(&n2) || !shard.hasNode(&n1) || !shard.hasNode(&n3) {
		t.Fatalf("unexpected active state after canceling middle node")
	}
	shard.cancelNode(&n3, 1)
	if shard.hasNode(&n3) || !shard.hasNode(&n1) {
		t.Fatalf("unexpected active state after canceling tail node")
	}
	shard.cancelNode(&n1, 2)
	if shard.hasNode(&n1) {
		t.Fatal("n1 still active after cancel")
	}
	shard.mu.Lock()
	empty := shard.head == nil && shard.tail == nil
	shard.mu.Unlock()
	if !empty {
		t.Fatal("shard head/tail not cleared after canceling all nodes")
	}
}
