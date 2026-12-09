//go:build !windows

package uio_test

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/urpc/uio"
)

func shortUnixDir(t *testing.T) string {
	t.Helper()
	// macOS caps sun_path at 104 bytes; t.TempDir() can exceed that.
	dir, err := os.MkdirTemp("/tmp", "ug-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestUnixgramListenEchoMultiPeerAndUnlink(t *testing.T) {
	dir := shortUnixDir(t)
	srvPath := filepath.Join(dir, "srv.sock")

	var opened atomic.Int32
	var closed atomic.Int32
	var burstCount atomic.Int32
	burstDone := make(chan struct{})
	var mu sync.Mutex
	var firstPeer uio.Conn
	peerClosed := make(chan string, 4)
	woken := make(chan struct{}, 1)

	started := make(chan struct{})
	h := uio.FuncHandler{
		Start: func(*uio.Events) { close(started) },
		Open: func(c uio.Conn) {
			opened.Add(1)
			if err := c.CloseWrite(); !errors.Is(err, uio.ErrUnsupported) {
				t.Errorf("CloseWrite on unixgram = %v, want ErrUnsupported", err)
			}
			mu.Lock()
			if firstPeer == nil {
				firstPeer = c
			}
			mu.Unlock()
		},
		Read: func(c uio.Conn) error {
			if c.InboundBuffered() == 0 {
				select {
				case woken <- struct{}{}:
				default:
				}
				return nil
			}
			buf := make([]byte, c.InboundBuffered())
			n, _ := c.Read(buf)
			if n == 0 {
				return nil
			}
			if bytes.Equal(buf[:n], []byte("writev")) {
				p1 := bytes.Repeat([]byte("a"), 600)
				p2 := bytes.Repeat([]byte("b"), 600)
				_, err := c.Writev([][]byte{p1, p2})
				return err
			}
			if bytes.Equal(buf[:n], []byte("close-me")) {
				_ = c.Close()
				return nil
			}
			if bytes.Equal(buf[:n], []byte("err-me")) {
				return errors.New("peer-read-error")
			}
			if bytes.Equal(buf[:n], []byte("burst")) {
				if burstCount.Add(1) == 260 {
					close(burstDone)
				}
				return nil
			}
			_, err := c.Write(buf[:n])
			return err
		},
		Close: func(c uio.Conn, _ error) {
			closed.Add(1)
			if r := c.RemoteAddr(); r != nil {
				peerClosed <- r.String()
			}
		},
	}
	ev := &uio.Events{
		ReusePort: true, // must not break unixgram bind with multi-socket group
		Handler:   h,
		Hooks:     h,
	}

	serveDone := make(chan error, 1)
	go func() { serveDone <- ev.Serve() }()
	<-started
	defer func() {
		_ = ev.Close(nil)
		<-serveDone
	}()

	ln, err := ev.Listen("unixgram://" + srvPath)
	if err != nil {
		t.Fatalf("Listen unixgram: %v", err)
	}
	if ln.Addr().Network() != "unixgram" || ln.Addr().String() != srvPath {
		t.Fatalf("listener Addr = (%q, %q), want (unixgram, %q)", ln.Addr().Network(), ln.Addr().String(), srvPath)
	}

	// PacketListener IP-only methods must refuse cleanly without panicking.
	if pl, ok := ln.(uio.PacketListener); ok {
		addr := netip.MustParseAddrPort("127.0.0.1:9999")
		if _, err := pl.DialPeer(addr, nil); !errors.Is(err, syscall.EAFNOSUPPORT) {
			t.Fatalf("DialPeer on unixgram = %v, want EAFNOSUPPORT", err)
		}
		if _, err := pl.WriteTo([]byte("x"), addr); !errors.Is(err, syscall.EAFNOSUPPORT) {
			t.Fatalf("WriteTo on unixgram = %v, want EAFNOSUPPORT", err)
		}
	}

	// Layer chains must be rejected on unixgram.
	passLayer := uio.LayerFunc(func(uio.LayerContext) uio.LayerHandler { return nil })
	if _, err := ev.Listen("unixgram://"+filepath.Join(dir, "layered.sock"), uio.WithLayers(passLayer)); !errors.Is(err, uio.ErrLayersNeedStream) {
		t.Fatalf("Listen unixgram with layers = %v, want ErrLayersNeedStream", err)
	}

	srvAddr := &net.UnixAddr{Name: srvPath, Net: "unixgram"}
	cli1Path := filepath.Join(dir, "c1.sock")
	cli2Path := filepath.Join(dir, "c2.sock")

	c1, err := net.DialUnix("unixgram", &net.UnixAddr{Name: cli1Path, Net: "unixgram"}, srvAddr)
	if err != nil {
		t.Fatalf("DialUnix c1: %v", err)
	}
	defer c1.Close()

	c2, err := net.DialUnix("unixgram", &net.UnixAddr{Name: cli2Path, Net: "unixgram"}, srvAddr)
	if err != nil {
		t.Fatalf("DialUnix c2: %v", err)
	}
	defer c2.Close()

	roundTrip := func(c *net.UnixConn, msg string) {
		t.Helper()
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := c.Write([]byte(msg)); err != nil {
			t.Fatalf("Write %q: %v", msg, err)
		}
		buf := make([]byte, 2048)
		n, err := c.Read(buf)
		if err != nil {
			t.Fatalf("Read %q: %v", msg, err)
		}
		if string(buf[:n]) != msg {
			t.Fatalf("echo = %q, want %q", buf[:n], msg)
		}
	}

	roundTrip(c1, "hello-1")
	roundTrip(c2, "hello-2")
	roundTrip(c1, "again-1")

	// Verify LocalAddr/RemoteAddr on server child.
	mu.Lock()
	fp := firstPeer
	mu.Unlock()
	if fp == nil {
		t.Fatal("expected firstPeer to be recorded")
	}
	if fp.LocalAddr().Network() != "unixgram" || fp.LocalAddr().String() != srvPath {
		t.Fatalf("child LocalAddr = (%q, %q)", fp.LocalAddr().Network(), fp.LocalAddr().String())
	}
	if fp.RemoteAddr() == nil || fp.RemoteAddr().Network() != "unixgram" {
		t.Fatalf("child RemoteAddr = %v", fp.RemoteAddr())
	}

	// Verify Wake on a unixgram server child invokes OnRead cleanly.
	if err := fp.Wake(); err != nil {
		t.Fatalf("fp.Wake: %v", err)
	}
	select {
	case <-woken:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for unixgram child Wake")
	}

	// Exercise Writev (>512B packets) on unixgram child.
	_ = c1.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := c1.Write([]byte("writev")); err != nil {
		t.Fatalf("Write writev trigger: %v", err)
	}
	buf := make([]byte, 2048)
	n1, err := c1.Read(buf)
	if err != nil {
		t.Fatalf("Read writev pkt 1: %v", err)
	}
	if !bytes.Equal(buf[:n1], bytes.Repeat([]byte("a"), 600)) {
		t.Fatalf("writev pkt 1 len=%d mismatch", n1)
	}
	n2, err := c1.Read(buf)
	if err != nil {
		t.Fatalf("Read writev pkt 2: %v", err)
	}
	if !bytes.Equal(buf[:n2], bytes.Repeat([]byte("b"), 600)) {
		t.Fatalf("writev pkt 2 len=%d mismatch", n2)
	}

	// Close peer 1 from server handler, verify peer 2 still works.
	if _, err := c1.Write([]byte("close-me")); err != nil {
		t.Fatalf("Write close-me: %v", err)
	}
	select {
	case who := <-peerClosed:
		if who != cli1Path {
			t.Fatalf("closed peer = %q, want %q", who, cli1Path)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for c1 peer close")
	}

	roundTrip(c2, "still-alive")

	// Send >256 datagrams to exercise per-turn packet budget re-arm on native.
	for i := 0; i < 260; i++ {
		for attempt := 0; ; attempt++ {
			_, err := c2.Write([]byte("burst"))
			if err == nil {
				break
			}
			if errors.Is(err, syscall.ENOBUFS) && attempt < 200 {
				time.Sleep(time.Millisecond)
				continue
			}
			t.Fatalf("burst write %d: %v", i, err)
		}
	}
	select {
	case <-burstDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("burst delivered %d/260 datagrams", burstCount.Load())
	}

	// Peer 3 returns an error from OnRead; verify it closes cleanly.
	cli3Path := filepath.Join(dir, "c3.sock")
	c3, err := net.DialUnix("unixgram", &net.UnixAddr{Name: cli3Path, Net: "unixgram"}, srvAddr)
	if err != nil {
		t.Fatalf("DialUnix c3: %v", err)
	}
	defer c3.Close()
	if _, err := c3.Write([]byte("err-me")); err != nil {
		t.Fatalf("Write err-me: %v", err)
	}
	select {
	case who := <-peerClosed:
		if who != cli3Path {
			t.Fatalf("closed peer = %q, want %q", who, cli3Path)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for c3 error close")
	}

	// Close listener: remaining peer must close and socket path must be removed.
	if err := ln.Close(); err != nil {
		t.Fatalf("ln.Close: %v", err)
	}
	select {
	case who := <-peerClosed:
		if who != cli2Path {
			t.Fatalf("closed peer = %q, want %q", who, cli2Path)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for c2 peer close on listener close")
	}
	if _, err := os.Stat(srvPath); !os.IsNotExist(err) {
		t.Fatalf("expected unixgram socket %q to be removed on Close, stat err = %v", srvPath, err)
	}
	if opened.Load() != 3 || closed.Load() != 3 {
		t.Fatalf("opened=%d closed=%d, want 3/3", opened.Load(), closed.Load())
	}
}

func TestUnixgramDialClientAndUnboundSender(t *testing.T) {
	dir := shortUnixDir(t)
	srvPath := filepath.Join(dir, "srv.sock")
	cliPath := filepath.Join(dir, "cli.sock")

	anonReceived := make(chan string, 1)
	anonWriteErr := make(chan error, 1)
	clientReplies := make(chan []byte, 4)
	clientClosed := make(chan struct{}, 1)

	started := make(chan struct{})
	h := uio.FuncHandler{
		Start: func(*uio.Events) { close(started) },
		Read: func(c uio.Conn) error {
			buf := make([]byte, c.InboundBuffered())
			n, _ := c.Read(buf)
			if n == 0 {
				return nil
			}
			if c.Userdata() == "client" {
				if bytes.Equal(buf[:n], []byte("client-err")) {
					return errors.New("client-read-error")
				}
				clientReplies <- append([]byte(nil), buf[:n]...)
				return nil
			}
			// Server side.
			if c.RemoteAddr() == nil {
				anonReceived <- string(buf[:n])
				_, werr := c.Write([]byte("cannot-reply"))
				anonWriteErr <- werr
				return nil
			}
			_, err := c.Write(buf[:n])
			return err
		},
		Close: func(c uio.Conn, _ error) {
			if c.Userdata() == "client" {
				select {
				case clientClosed <- struct{}{}:
				default:
				}
			}
		},
	}
	ev := &uio.Events{
		Handler: h,
		Hooks:   h,
	}

	serveDone := make(chan error, 1)
	go func() { serveDone <- ev.Serve("unixgram://" + srvPath) }()
	<-started

	// Dial with layers must be refused.
	passLayer := uio.LayerFunc(func(uio.LayerContext) uio.LayerHandler { return nil })
	if _, err := ev.Dial("unixgram://"+srvPath, uio.WithLayers(passLayer)); !errors.Is(err, uio.ErrLayersNeedStream) {
		t.Fatalf("Dial unixgram with layers = %v, want ErrLayersNeedStream", err)
	}

	// 1. Bound dialed unixgram client -> two-way echo + Writev.
	conn, err := ev.Dial("unixgram://"+srvPath, uio.WithLocalAddr(cliPath), uio.WithUserdata("client"))
	if err != nil {
		t.Fatalf("Dial unixgram bound: %v", err)
	}
	if _, err := conn.Write([]byte("ping-bound")); err != nil {
		t.Fatalf("client Write: %v", err)
	}
	select {
	case got := <-clientReplies:
		if string(got) != "ping-bound" {
			t.Fatalf("client reply = %q, want ping-bound", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for bound unixgram reply")
	}

	// Writev on connected unixgram client (>512B packets to test Linux sendmmsg fallback).
	p1 := bytes.Repeat([]byte("x"), 600)
	p2 := bytes.Repeat([]byte("y"), 600)
	if n, err := conn.Writev([][]byte{p1, p2}); err != nil || n != 1200 {
		t.Fatalf("client Writev = (%d, %v), want (1200, nil)", n, err)
	}
	for i, want := range [][]byte{p1, p2} {
		select {
		case got := <-clientReplies:
			if !bytes.Equal(got, want) {
				t.Fatalf("client Writev reply %d len=%d mismatch", i, len(got))
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for client Writev reply %d", i)
		}
	}

	// Trigger an OnRead error on the dialed unixgram client to verify clean teardown.
	if _, err := conn.Write([]byte("client-err")); err != nil {
		t.Fatalf("client Write client-err: %v", err)
	}
	select {
	case <-clientClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for client OnClose after OnRead error")
	}

	// 2. Unbound dialed unixgram client -> one-way delivery, Write back fails cleanly.
	anonConn, err := ev.Dial("unixgram://" + srvPath)
	if err != nil {
		t.Fatalf("Dial unixgram unbound: %v", err)
	}
	if _, err := anonConn.Write([]byte("one-way-log")); err != nil {
		t.Fatalf("unbound Write: %v", err)
	}
	select {
	case got := <-anonReceived:
		if got != "one-way-log" {
			t.Fatalf("anon received = %q, want one-way-log", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for unbound unixgram delivery")
	}
	select {
	case werr := <-anonWriteErr:
		if werr == nil {
			t.Fatal("expected Write to unbound unixgram peer to fail")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for anonWriteErr")
	}
	_ = anonConn.Close()

	// Closing Events must remove the unixgram socket bound via Serve(addrs...).
	if err := ev.Close(nil); err != nil {
		t.Fatalf("ev.Close: %v", err)
	}
	<-serveDone
	if _, err := os.Stat(srvPath); !os.IsNotExist(err) {
		t.Fatalf("expected unixgram socket %q to be removed on Events.Close, stat err = %v", srvPath, err)
	}
}

func TestUnixgramServerSurvivesConcurrentPeerChurn(t *testing.T) {
	dir := shortUnixDir(t)
	srvPath := filepath.Join(dir, "srv.sock")

	started := make(chan struct{})
	ev := &uio.Events{
		ReadBufferSize: 16 << 10,
		Hooks: uio.FuncHandler{
			Start: func(*uio.Events) { close(started) },
		},
		Handler: uio.FuncHandler{
			Read: func(c uio.Conn) error {
				chunk := c.PeekChunk()
				if len(chunk) == 0 {
					return nil
				}
				_, err := c.Write(chunk)
				_, _ = c.Discard(len(chunk))
				return err
			},
		},
	}

	serveDone := make(chan error, 1)
	go func() { serveDone <- ev.Serve() }()
	<-started
	defer func() {
		_ = ev.Close(nil)
		<-serveDone
	}()

	if _, err := ev.Listen("unixgram://"+srvPath, uio.WithListenControl(func(_, _ string, fd uintptr) error {
		_ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 256<<10)
		return nil
	})); err != nil {
		t.Fatalf("Listen unixgram: %v", err)
	}

	srvAddr := &net.UnixAddr{Name: srvPath, Net: "unixgram"}
	steadyPath := filepath.Join(dir, "steady.sock")
	steady, err := net.DialUnix("unixgram", &net.UnixAddr{Name: steadyPath, Net: "unixgram"}, srvAddr)
	if err != nil {
		t.Fatalf("DialUnix steady: %v", err)
	}
	defer steady.Close()

	// Churn connected unixgram peers that send and close immediately; on
	// macOS/BSD a closing peer can surface ECONNRESET on the shared server
	// socket, which must not tear down the listener or other peers.
	var wg sync.WaitGroup
	for g := range 6 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 80 {
				cliPath := filepath.Join(dir, fmt.Sprintf("c-%d-%d.sock", id, i))
				c, err := net.DialUnix("unixgram", &net.UnixAddr{Name: cliPath, Net: "unixgram"}, srvAddr)
				if err != nil {
					t.Errorf("DialUnix churn (%d,%d): %v", id, i, err)
					_ = os.Remove(cliPath)
					return
				}
				_, _ = c.Write([]byte("churn"))
				_ = c.Close()
				_ = os.Remove(cliPath)
			}
		}(g)
	}
	wg.Wait()

	// The shared listener and an unrelated peer must still echo cleanly.
	_ = steady.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := steady.Write([]byte("still-alive")); err != nil {
		t.Fatalf("steady Write after churn: %v", err)
	}
	buf := make([]byte, 64)
	n, err := steady.Read(buf)
	if err != nil {
		t.Fatalf("steady Read after churn: %v", err)
	}
	if string(buf[:n]) != "still-alive" {
		t.Fatalf("steady reply = %q, want still-alive", buf[:n])
	}
}
