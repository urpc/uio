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

package ubridge

import (
	"bytes"
	"context"
	"errors"
	"github.com/urpc/uio"
	"io"
	"net"
	"testing"
	"time"
)

// bridgeServe serves ev and listens on an ephemeral loopback port it binds
// itself: a port chosen first and bound later can be taken meanwhile by
// another process — a parallel test run, say.
func bridgeServe(t *testing.T, ev *uio.Events) string {
	t.Helper()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = ev.Serve()
	}()
	t.Cleanup(func() {
		_ = ev.Close(nil)
		<-stopped
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		ln, err := ev.Listen("tcp://127.0.0.1:0")
		if err == nil {
			return ln.Addr().String()
		}
		if time.Now().After(deadline) {
			t.Fatalf("listen: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
}

// bridgeEchoHandler echoes and half-closes when its peer ends.
var bridgeEchoHandler = uio.FuncHandler{Read: func(c uio.Conn) error {
	buf := make([]byte, 16<<10)
	for {
		n, err := c.Read(buf)
		if n > 0 {
			if _, werr := c.Write(buf[:n]); werr != nil {
				return werr
			}
			continue
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		break
	}
	if c.State()&uio.StateReadEnded != 0 {
		return c.CloseWrite()
	}
	return nil
}}

// startBridgeEcho returns its upstream address once the listener is bound.
func startBridgeEcho(t *testing.T, handler uio.Handler) string {
	t.Helper()
	if handler == nil {
		handler = bridgeEchoHandler
	}
	ready := make(chan struct{})
	ev := &uio.Events{
		Handler:       handler,
		AllowHalfOpen: true,
		Hooks:         uio.FuncHandler{Start: func(*uio.Events) { close(ready) }},
	}
	stopped := make(chan struct{})
	var serveErr error
	t.Cleanup(func() {
		_ = ev.Close(nil)
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
		}
	})
	go func() {
		defer close(stopped)
		serveErr = ev.Serve()
	}()
	select {
	case <-ready:
	case <-stopped:
		t.Fatalf("upstream Serve exited before startup: %v", serveErr)
	case <-time.After(5 * time.Second):
		t.Fatal("upstream did not start")
	}
	ln, err := ev.Listen("tcp://127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln.Addr().String()
}

// bridgeDial retries until the listener accepts.
func bridgeDial(t *testing.T, addr string) *net.TCPConn {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			return conn.(*net.TCPConn)
		}
		if time.Now().After(deadline) {
			t.Fatalf("dial %s: %v", addr, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// readN reads exactly n bytes or fails.
func readN(t *testing.T, conn net.Conn, n int) []byte {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	buf := make([]byte, n)
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("read %d bytes: %v", n, err)
	}
	return buf
}

func TestBridgeRelaysBothWays(t *testing.T) {
	upstream := startBridgeEcho(t, nil)
	br := &Bridge{Upstream: upstream}
	ev := br.Events()
	addr := bridgeServe(t, ev)

	conn := bridgeDial(t, addr)
	defer conn.Close()
	for _, size := range []int{16, 1 << 20} {
		payload := bytes.Repeat([]byte("abcdefgh"), size/8)
		payload[0], payload[len(payload)-1] = 'A', 'Z'
		if _, err := conn.Write(payload); err != nil {
			t.Fatalf("write %d: %v", size, err)
		}
		if got := readN(t, conn, len(payload)); !bytes.Equal(got, payload) {
			t.Fatalf("echo of %d bytes mismatched", size)
		}
	}
	// Half-close travels to the upstream and back.
	if err := conn.CloseWrite(); err != nil {
		t.Fatalf("close write: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.ReadFull(conn, make([]byte, 1)); err != io.EOF {
		t.Fatalf("read after half-close = %v, want EOF", err)
	}
}

func TestBridgeDialOverride(t *testing.T) {
	first := startBridgeEcho(t, nil)
	second := startBridgeEcho(t, nil)
	// Dial runs on a uio goroutine; the echo reaching the client orders
	// nothing in Go's memory model (the stdio backend writes it without the
	// race detector's syscall annotation), so its report travels by channel.
	type dialSeen struct {
		client bool
		to     string
	}
	seen := make(chan dialSeen, 1)
	br := &Bridge{
		Upstream: first, // wrong on purpose: Dial must win
		Dial: func(ctx context.Context, client uio.Conn, dial DialFunc) (uio.Conn, error) {
			seen <- dialSeen{client: client != nil, to: second}
			return dial(ctx, second)
		},
	}
	ev := br.Events()
	addr := bridgeServe(t, ev)
	conn := bridgeDial(t, addr)
	defer conn.Close()
	payload := bytes.Repeat([]byte("route"), 1024)
	if _, err := conn.Write(payload); err != nil {
		t.Fatal(err)
	}
	if got := readN(t, conn, len(payload)); !bytes.Equal(got, payload) {
		t.Fatal("dial-override echo mismatched")
	}
	select {
	case got := <-seen:
		if !got.client || got.to != second {
			t.Fatalf("Dial saw client=%v dialedTo=%q", got.client, got.to)
		}
	default:
		t.Fatal("the echo arrived without Dial having run")
	}
}

// abortUpstream closes the connection with an error on its first read.
var abortUpstream = uio.FuncHandler{Read: func(c uio.Conn) error {
	if sc, ok := uio.SocketOf(c); ok {
		_ = sc.SetLinger(0)
	}
	return errors.New("upstream aborted")
}}

func TestBridgePassesAbortOn(t *testing.T) {
	upstream := startBridgeEcho(t, abortUpstream)
	br := &Bridge{Upstream: upstream}
	ev := br.Events()
	addr := bridgeServe(t, ev)
	conn := bridgeDial(t, addr)
	defer conn.Close()
	if _, err := conn.Write([]byte("trigger")); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(conn, make([]byte, 1)); err == nil {
		t.Fatal("client read succeeded after the upstream abort")
	}
}

func TestBridgeAbortResetsUpstream(t *testing.T) {
	closed := make(chan error, 4)
	upstream := startBridgeEcho(t, uio.FuncHandler{
		Read: bridgeEchoHandler.Read,
		Close: func(_ uio.Conn, err error) {
			select {
			case closed <- err:
			default:
			}
		},
	})
	br := &Bridge{Upstream: upstream}
	ev := br.Events()
	addr := bridgeServe(t, ev)
	conn := bridgeDial(t, addr)
	if _, err := conn.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	_ = readN(t, conn, 1) // the pair is up
	_ = conn.SetLinger(0)
	_ = conn.Close() // reset, not a half-close
	select {
	case err := <-closed:
		if err == nil || errors.Is(err, io.EOF) {
			t.Fatalf("upstream close error = %v, want a reset", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("upstream leg never closed after the client reset")
	}
}

func TestBridgeWithoutUpstreamResetsClient(t *testing.T) {
	br := &Bridge{}
	ev := br.Events()
	addr := bridgeServe(t, ev)
	conn := bridgeDial(t, addr)
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(conn, make([]byte, 1)); err == nil {
		t.Fatal("client read succeeded without an upstream")
	}
}

func TestBridgeDialTimeout(t *testing.T) {
	t.Run("default-zero-no-deadline", func(t *testing.T) {
		hasDeadline := make(chan bool, 1)
		br := &Bridge{
			Dial: func(ctx context.Context, _ uio.Conn, _ DialFunc) (uio.Conn, error) {
				_, ok := ctx.Deadline()
				hasDeadline <- ok
				return nil, errors.New("stop")
			},
		}
		addr := bridgeServe(t, br.Events())
		conn := bridgeDial(t, addr)
		defer conn.Close()
		select {
		case got := <-hasDeadline:
			if got {
				t.Fatal("DialTimeout=0 unexpectedly attached a deadline to ctx")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Dial was never called")
		}
	})

	t.Run("positive-cancels-dial", func(t *testing.T) {
		ctxErr := make(chan error, 1)
		br := &Bridge{
			DialTimeout: 60 * time.Millisecond,
			Dial: func(ctx context.Context, _ uio.Conn, _ DialFunc) (uio.Conn, error) {
				<-ctx.Done()
				ctxErr <- ctx.Err()
				return nil, ctx.Err()
			},
		}
		addr := bridgeServe(t, br.Events())
		conn := bridgeDial(t, addr)
		defer conn.Close()
		select {
		case err := <-ctxErr:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("dial ctx err = %v, want DeadlineExceeded", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Dial did not time out")
		}
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		if _, err := io.ReadFull(conn, make([]byte, 1)); err == nil {
			t.Fatal("client read succeeded after dial timeout")
		}
	})
}

// TestBridgePeerResetDuringSpliceFlood blasts data through a spliced Bridge
// while the upstream abruptly resets its TCP connection (SO_LINGER=0) mid-stream,
// verifying clean pipe drain and pair teardown without leaks.
func TestBridgePeerResetDuringSpliceFlood(t *testing.T) {
	upLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upLn.Close()
	go func() {
		uc, err := upLn.Accept()
		if err != nil {
			return
		}
		// Read a small chunk, pause so the bridge fills pipe/socket, then RST.
		var buf [4096]byte
		_, _ = uc.Read(buf[:])
		time.Sleep(15 * time.Millisecond)
		if tc, ok := uc.(*net.TCPConn); ok {
			_ = tc.SetLinger(0)
		}
		_ = uc.Close()
	}()

	paired := make(chan struct{}, 1)
	br := &Bridge{
		Dial: func(ctx context.Context, _ uio.Conn, dial DialFunc) (uio.Conn, error) {
			return dial(ctx, "tcp://"+upLn.Addr().String())
		},
		OnPair: func(uio.Conn, uio.Conn) {
			select {
			case paired <- struct{}{}:
			default:
			}
		},
	}
	addr := bridgeServe(t, br.Events())
	cli := bridgeDial(t, addr)
	defer cli.Close()
	_ = cli.SetDeadline(time.Now().Add(5 * time.Second))

	chunk := bytes.Repeat([]byte("S"), 64<<10)
	for i := 0; i < 128; i++ {
		if _, err := cli.Write(chunk); err != nil {
			break
		}
	}
	<-paired
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if br.Stats().ActivePairs == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("bridge pair did not close after upstream RST during splice flood")
}
