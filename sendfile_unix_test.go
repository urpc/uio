//go:build (linux || darwin || netbsd || freebsd || openbsd || dragonfly) && !stdio

package uio

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/urpc/uio/internal/socket"
)

// The queue pops its front without moving the rest, reuses that room before
// it grows, and takes a range at its front.
func TestFileQueueKeepsOrderAcrossPopsAndPushes(t *testing.T) {
	var q fileQueue
	next := int64(0)
	push := func() {
		next++
		q.pushBack(fileSegment{fd: -1, offset: next})
	}
	want := int64(1)
	for round := 0; round < 100; round++ {
		push()
		push()
		if q.front().offset != want {
			t.Fatalf("round %d: front %d, want %d", round, q.front().offset, want)
		}
		q.popFront()
		want++
	}
	if q.len() != 100 || cap(q.segs) > 256 {
		t.Fatalf("queue of %d ranges holds %d slots", q.len(), cap(q.segs))
	}
	q.pushFront(fileSegment{fd: -1, offset: -1})
	if q.front().offset != -1 || q.back().offset != next {
		t.Fatalf("after pushFront: front %d, back %d", q.front().offset, q.back().offset)
	}
	for q.len() > 0 {
		q.popFront()
	}
	if q.head != 0 || len(q.segs) != 0 {
		t.Fatalf("an emptied queue kept head %d and %d slots in use", q.head, len(q.segs))
	}
	q.pushFront(fileSegment{fd: -1, offset: 7})
	if q.len() != 1 || q.front().offset != 7 {
		t.Fatal("pushFront into an empty queue")
	}
}

func socketPairForFiles(t *testing.T) (sender, receiver int) {
	t.Helper()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Close(fds[0])
		_ = syscall.Close(fds[1])
	})
	if err := syscall.SetNonblock(fds[0], true); err != nil {
		t.Fatal(err)
	}
	return fds[0], fds[1]
}

func dupSegment(t *testing.T, f *os.File, remain int64) fileSegment {
	t.Helper()
	fd, err := socket.Dup(int(f.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	return fileSegment{fd: fd, remain: remain}
}

// drainReceiver reads the receiving end until it ends and returns what came.
func drainReceiver(receiver int) <-chan []byte {
	got := make(chan []byte, 1)
	go func() {
		var out bytes.Buffer
		buf := make([]byte, 1<<20)
		for {
			n, err := syscall.Read(receiver, buf)
			if n <= 0 || err != nil {
				got <- out.Bytes()
				return
			}
			out.Write(buf[:n])
		}
	}()
	return got
}

// One flush sends no more than its budget of queued ranges, a step over at
// most, so a write turn hands on rather than streaming a large file alone.
func TestSendQueuedFilesStopsAtItsBudget(t *testing.T) {
	sender, receiver := socketPairForFiles(t)
	_ = syscall.SetsockoptInt(sender, syscall.SOL_SOCKET, syscall.SO_SNDBUF, 4<<20)
	_ = syscall.SetsockoptInt(receiver, syscall.SOL_SOCKET, syscall.SO_RCVBUF, 4<<20)
	// A socket that takes less than the budget at once would stop the flush
	// at EAGAIN first, and the budget would go unmeasured.
	if sndbuf, err := syscall.GetsockoptInt(sender, syscall.SOL_SOCKET, syscall.SO_SNDBUF); err != nil || sndbuf < fileFlushBudget+sendfileStepMax {
		t.Skipf("the socket buffers %d bytes, too few to hold the budget", sndbuf)
	}
	got := drainReceiver(receiver)
	path := filepath.Join(t.TempDir(), "big")
	if err := os.WriteFile(path, make([]byte, 8<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	var c fdConn
	c.fd = int32(sender)
	zc := c.zeroCopyState()
	zc.files.pushBack(dupSegment(t, f, 8<<20))
	c.writeState.Or(writeFileTailFlag)
	c.pending.Store(8 << 20)
	n, more, err := c.sendQueuedFiles(fileFlushBudget)
	if err != nil || more {
		t.Fatalf("sendQueuedFiles = (%d, %v, %v)", n, more, err)
	}
	if n == 0 || n > fileFlushBudget+sendfileStepMax || zc.files.len() != 1 {
		t.Fatalf("one flush sent %d bytes and left %d ranges, want at most %d and the range still queued",
			n, zc.files.len(), fileFlushBudget+sendfileStepMax)
	}
	c.clearFilesLocked()
	_ = syscall.Shutdown(sender, syscall.SHUT_WR)
	<-got
}

// A file truncated after its range was queued fails the stream: the flush
// reports io.ErrUnexpectedEOF and marks the write failed, so nothing written
// after the range follows the part that went out.
func TestSendQueuedFilesFailsAtATruncatedFile(t *testing.T) {
	sender, _ := socketPairForFiles(t)
	f, err := os.CreateTemp(t.TempDir(), "trunc-*")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	var c fdConn
	c.fd = int32(sender)
	zc := c.zeroCopyState()
	zc.files.pushBack(dupSegment(t, f, 64))
	zc.files.pushBack(dupSegment(t, f, 32))
	c.writeState.Or(writeFileTailFlag)
	c.pending.Store(96)
	if _, _, err := c.sendQueuedFiles(fileFlushBudget); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("sendQueuedFiles on an emptied file = %v, want io.ErrUnexpectedEOF", err)
	}
	if !c.writeFailed() {
		t.Fatal("a truncated range left the stream open to later bytes")
	}
	if n, err := c.flushWrite(); n != 0 || err != nil {
		t.Fatalf("flush after the failure = (%d, %v), want nothing sent", n, err)
	}
	c.clearFilesLocked()
}
