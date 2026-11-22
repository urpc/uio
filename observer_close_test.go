package uio

import (
	"bytes"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// holdFirstWriteReport holds the first report of bytes written until the
// connection's OnClose has run, or for hold at most, so a close racing the
// report gets the time to overtake it if anything lets it.
func holdFirstWriteReport(t *testing.T, closed <-chan struct{}, hold time.Duration) <-chan struct{} {
	t.Helper()
	entered := make(chan struct{})
	var held atomic.Bool
	hook := func(Conn) {
		if !held.CompareAndSwap(false, true) {
			return
		}
		close(entered)
		select {
		case <-closed:
		case <-time.After(hold):
		}
	}
	testHookReportBytesWritten.Store(&hook)
	t.Cleanup(func() { testHookReportBytesWritten.Store(nil) })
	return entered
}

// A graceful close lets the output leave first; every byte of it is reported
// before OnClose, which is the connection's last callback, the observer's
// included.
func TestOnBytesWrittenNeverFollowsOnCloseOfAStream(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 16<<10)
	var reported atomic.Int64
	var afterClose atomic.Bool
	var closedFlag atomic.Bool
	closed := make(chan struct{})
	events := &Events{Pollers: 1}
	fh := funcs(events)
	fh.Open = func(c Conn) {
		if _, err := c.Write(payload); err != nil {
			t.Errorf("write: %v", err)
		}
		_ = c.Close()
	}
	fh.BytesWritten = func(_ Conn, n int) {
		if closedFlag.Load() {
			afterClose.Store(true)
		}
		reported.Add(int64(n))
	}
	fh.Close = func(Conn, error) {
		closedFlag.Store(true)
		close(closed)
	}
	holdFirstWriteReport(t, closed, 200*time.Millisecond)
	addr, _ := serveLoopback(t, events)
	client, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_ = client.SetReadDeadline(time.Now().Add(10 * time.Second))
	got, err := io.ReadAll(client)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("client read %d bytes, want %d", len(got), len(payload))
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("OnClose never ran")
	}
	if afterClose.Load() {
		t.Fatal("OnBytesWritten ran after OnClose")
	}
	if n := reported.Load(); n != int64(len(payload)) {
		t.Fatalf("OnBytesWritten reported %d bytes before OnClose, want %d", n, len(payload))
	}
}

// A datagram is reported on the goroutine that sent it; a close that comes
// meanwhile waits for that report before OnClose runs.
func TestOnBytesWrittenNeverFollowsOnCloseOfADatagram(t *testing.T) {
	receiver, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	var afterClose, closedFlag atomic.Bool
	var reported atomic.Int64
	closed := make(chan struct{})
	started := make(chan struct{})
	events := withFuncs(&Events{Pollers: 1}, FuncHandler{
		Start: func(*Events) { close(started) },
		BytesWritten: func(_ Conn, n int) {
			if closedFlag.Load() {
				afterClose.Store(true)
			}
			reported.Add(int64(n))
		},
		Close: func(Conn, error) {
			closedFlag.Store(true)
			close(closed)
		},
	})
	done := make(chan error, 1)
	go func() { done <- events.Serve() }()
	t.Cleanup(func() {
		_ = events.Close(nil)
		<-done
	})
	<-started
	conn, err := events.Dial("udp://" + receiver.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	entered := holdFirstWriteReport(t, closed, 300*time.Millisecond)
	written := make(chan error, 1)
	go func() {
		_, err := conn.Write([]byte("datagram"))
		written <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the datagram was never reported")
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-written; err != nil {
		t.Fatalf("write: %v", err)
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("OnClose never ran")
	}
	if afterClose.Load() {
		t.Fatal("OnBytesWritten ran after OnClose")
	}
	if n := reported.Load(); n != int64(len("datagram")) {
		t.Fatalf("OnBytesWritten reported %d bytes before OnClose, want %d", n, len("datagram"))
	}
}
