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

package utls_test

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/utls"
)

func testTLSConfigs(t *testing.T) (*tls.Config, *tls.Config) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	srv := &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}}}
	cli := &tls.Config{InsecureSkipVerify: true}
	return srv, cli
}

// flowControlledLower models a bounded lower layer (like ukcp) that:
//   - holds in-flight bytes when its window is closed and returns ErrOutboundOverflow,
//   - drains held bytes in OnTurnEnd once its window reopens (stack.runTurnEnds
//     runs top-down, so upper utls.OnTurnEnd has already run before lower drains
//     and shrinks OutboundHeld, leaving writecontrol.Watch(Lower) as the only
//     wakeup for utls),
//   - implements CloseWrite (like ukcp) rejecting subsequent OnWrite with net.ErrClosed.
type flowControlledLower struct {
	mu          sync.Mutex
	blocked     bool
	drainOnEnd  bool
	writeClosed bool
	held        []byte
	ctx         uio.LayerContext
}

func (l *flowControlledLower) Attach(ctx uio.LayerContext) uio.LayerHandler {
	l.mu.Lock()
	l.ctx = ctx
	l.mu.Unlock()
	return &flowControlledLowerHandler{parent: l}
}

func (l *flowControlledLower) block() {
	l.mu.Lock()
	l.blocked = true
	l.drainOnEnd = false
	l.mu.Unlock()
}

// unblock schedules a lower timer turn where lower drains its held bytes during
// OnTurnEnd (after upper layers' OnTurnEnd have already run), matching ukcp's
// flush/ACK drain lifecycle.
func (l *flowControlledLower) unblock() {
	l.mu.Lock()
	l.drainOnEnd = true
	ctx := l.ctx
	l.mu.Unlock()
	if ctx != nil {
		_ = ctx.Lower().SetWakeDeadline(time.Now().Add(time.Millisecond))
	}
}

func (l *flowControlledLower) heldLen() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.held)
}

type flowControlledLowerHandler struct {
	uio.PassThrough
	parent *flowControlledLower
}

func (h *flowControlledLowerHandler) OutboundHeld(uio.LayerContext) int {
	return h.parent.heldLen()
}

func (h *flowControlledLowerHandler) OnWrite(ctx uio.LayerContext, p []byte) (int, error) {
	h.parent.mu.Lock()
	if h.parent.writeClosed {
		h.parent.mu.Unlock()
		return 0, net.ErrClosed
	}
	if !h.parent.blocked {
		held := h.parent.held
		h.parent.held = nil
		h.parent.mu.Unlock()
		if len(held) > 0 {
			if _, err := ctx.Lower().Write(held); err != nil {
				return 0, err
			}
		}
		return ctx.Lower().Write(p)
	}
	// When blocked, accept the first small prefix into held so OutboundHeld > 0,
	// and refuse the remainder with ErrOutboundOverflow so utls stages into outPending.
	if len(h.parent.held) == 0 && len(p) > 0 {
		take := min(16, len(p))
		h.parent.held = append(h.parent.held, p[:take]...)
		h.parent.mu.Unlock()
		if take < len(p) {
			return take, uio.ErrOutboundOverflow
		}
		return take, nil
	}
	h.parent.mu.Unlock()
	return 0, uio.ErrOutboundOverflow
}

func (h *flowControlledLowerHandler) OnTurnEnd(ctx uio.LayerContext) {
	h.parent.mu.Lock()
	if !h.parent.drainOnEnd {
		h.parent.mu.Unlock()
		return
	}
	h.parent.blocked = false
	h.parent.drainOnEnd = false
	held := h.parent.held
	h.parent.held = nil
	h.parent.mu.Unlock()
	if len(held) > 0 {
		_, _ = ctx.Lower().Write(held)
	}
}

func (h *flowControlledLowerHandler) CloseWrite(ctx uio.LayerContext) error {
	h.parent.mu.Lock()
	h.parent.writeClosed = true
	held := h.parent.held
	h.parent.held = nil
	h.parent.mu.Unlock()
	if len(held) > 0 {
		_, _ = ctx.Lower().Write(held)
	}
	return ctx.Lower().CloseWrite()
}

func startEvents(t *testing.T, ev *uio.Events) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- ev.Serve() }()
	t.Cleanup(func() {
		_ = ev.Close(nil)
		<-done
	})
}

func listenRetry(t *testing.T, ev *uio.Events, addr string, opts ...uio.ListenOption) uio.Listener {
	t.Helper()
	dl := time.Now().Add(3 * time.Second)
	for {
		ln, err := ev.Listen(addr, opts...)
		if err == nil {
			t.Cleanup(func() { _ = ln.Close() })
			return ln
		}
		if time.Now().After(dl) {
			t.Fatalf("Listen: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
}

func dialRetry(t *testing.T, ev *uio.Events, addr string, opts ...uio.DialOption) uio.Conn {
	t.Helper()
	dl := time.Now().Add(3 * time.Second)
	for {
		c, err := ev.Dial(addr, opts...)
		if err == nil {
			return c
		}
		if time.Now().After(dl) {
			t.Fatalf("Dial: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestUTLSOutPendingDrainsWhenLowerClears reproduces C1:
// When a bounded lower layer (like ukcp) returns ErrOutboundOverflow so utls
// stages ciphertext into outPending, later draining the lower layer (shrinking
// OutboundHeld in OnTurnEnd / retiring lower bytes) must wake utls via
// writecontrol.Watch(Lower) so outPending drains WITHOUT any manual upper Wake.
func TestUTLSOutPendingDrainsWhenLowerClears(t *testing.T) {
	srvTLS, cliTLS := testTLSConfigs(t)

	const msgSize = 1024
	want := bytes.Repeat([]byte("A"), msgSize)
	gotCh := make(chan []byte, 1)
	var srvMu sync.Mutex
	var srvBuf bytes.Buffer

	srvEv := &uio.Events{
		Pollers: 1,
		Handler: uio.FuncHandler{
			Read: func(c uio.Conn) error {
				srvMu.Lock()
				defer srvMu.Unlock()
				for {
					chunk := c.PeekChunk()
					if len(chunk) == 0 {
						break
					}
					srvBuf.Write(chunk)
					_, _ = c.Discard(len(chunk))
				}
				if srvBuf.Len() >= msgSize {
					select {
					case gotCh <- append([]byte(nil), srvBuf.Bytes()...):
					default:
					}
				}
				return nil
			},
		},
	}
	startEvents(t, srvEv)
	ln := listenRetry(t, srvEv, "tcp://127.0.0.1:0", uio.WithLayers(
		utls.ServerLayer(utls.LayerOptions{TLSConfig: srvTLS}),
	))

	cliOpenCh := make(chan uio.Conn, 1)
	cliEv := &uio.Events{
		Pollers: 1,
		Handler: uio.FuncHandler{
			Open: func(c uio.Conn) { cliOpenCh <- c },
		},
	}
	startEvents(t, cliEv)

	lower := &flowControlledLower{}
	_ = dialRetry(t, cliEv, "tcp://"+ln.Addr().String(), uio.WithLayers(
		lower,
		utls.ClientLayer(utls.LayerOptions{TLSConfig: cliTLS}),
	))
	cliConn := <-cliOpenCh

	// Block lower and write plaintext: lower accepts 16 bytes into held and
	// returns ErrOutboundOverflow, so utls stages the ciphertext tail into outPending.
	lower.block()
	if n, err := cliConn.Write(want); err != nil || n != len(want) {
		t.Fatalf("Write: n=%d err=%v", n, err)
	}
	if cliConn.OutboundBuffered() <= lower.heldLen() {
		t.Fatalf("expected utls outPending > 0 (OutboundBuffered=%d, lowerHeld=%d)", cliConn.OutboundBuffered(), lower.heldLen())
	}

	// Lower reopens and drains in OnTurnEnd (after utls.OnTurnEnd ran for that turn).
	// stack.noteQueueRoom notifies lower's writecontrol; utls MUST wake and flush outPending.
	lower.unblock()

	select {
	case got := <-gotCh:
		if !bytes.Equal(got, want) {
			t.Fatalf("server got %d bytes mismatch", len(got))
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("server never received staged outPending bytes after lower drained (C1 deadlock; OutboundBuffered=%d, lowerHeld=%d)",
			cliConn.OutboundBuffered(), lower.heldLen())
	}
}

// TestUTLSOutHeldBackpressureDoesNotStallRead reproduces C2:
// When utls has outHeld >= StagingBound while Upper().Buffered() == 0 and the
// peer sends application data, OnRead must NOT call Upper().Yield() (which sets
// layer.stalled that only an upper Read/Discard can clear) and flushOutPending
// must wake a follow-up turn once outHeld drops below StagingBound. Otherwise,
// on the turn that drains outPending, stack.run() invokes OnRead BEFORE
// OnTurnEnd drains outPending, leaving the peer's message stuck unread forever
// even after outPending reaches 0.
func TestUTLSOutHeldBackpressureDoesNotStallRead(t *testing.T) {
	srvTLS, cliTLS := testTLSConfigs(t)
	const stagingBound = 4 << 10
	const wantMsg = "ping-after-outheld-pressure"

	srvConnCh := make(chan uio.Conn, 1)
	srvEv := &uio.Events{
		Pollers: 1,
		Handler: uio.FuncHandler{
			Open: func(c uio.Conn) { srvConnCh <- c },
			Read: func(c uio.Conn) error {
				_, _ = c.Discard(-1)
				return nil
			},
		},
	}
	startEvents(t, srvEv)
	ln := listenRetry(t, srvEv, "tcp://127.0.0.1:0", uio.WithLayers(
		utls.ServerLayer(utls.LayerOptions{TLSConfig: srvTLS}),
	))

	cliOpenCh := make(chan uio.Conn, 1)
	cliRecvCh := make(chan string, 1)
	cliEv := &uio.Events{
		Pollers: 1,
		Handler: uio.FuncHandler{
			Open: func(c uio.Conn) { cliOpenCh <- c },
			Read: func(c uio.Conn) error {
				var out []byte
				for {
					chunk := c.PeekChunk()
					if len(chunk) == 0 {
						break
					}
					out = append(out, chunk...)
					_, _ = c.Discard(len(chunk))
				}
				if len(out) > 0 {
					select {
					case cliRecvCh <- string(out):
					default:
					}
				}
				return nil
			},
		},
	}
	startEvents(t, cliEv)

	lower := &flowControlledLower{}
	_ = dialRetry(t, cliEv, "tcp://"+ln.Addr().String(), uio.WithLayers(
		lower,
		utls.ClientLayer(utls.LayerOptions{
			TLSConfig:    cliTLS,
			StagingBound: stagingBound,
		}),
	))
	cliConn := <-cliOpenCh
	srvConn := <-srvConnCh

	// Block lower and stage > stagingBound (8 KiB > 4 KiB) into utls.outPending
	// while Upper().Buffered() == 0.
	lower.block()
	big := bytes.Repeat([]byte("X"), 8<<10)
	if n, err := cliConn.Write(big); err != nil || n != len(big) {
		t.Fatalf("Write: n=%d err=%v", n, err)
	}
	if cliConn.OutboundBuffered()-lower.heldLen() < stagingBound {
		t.Fatalf("expected outHeld >= %d, got %d", stagingBound, cliConn.OutboundBuffered()-lower.heldLen())
	}

	// Server sends wantMsg while client has outHeld >= stagingBound and
	// Upper().Buffered() == 0. Client utls.OnRead runs and skips reading it.
	if _, err := srvConn.Write([]byte(wantMsg)); err != nil {
		t.Fatalf("srvConn.Write: %v", err)
	}
	time.Sleep(40 * time.Millisecond)

	// Reopen lower and run ONE wake turn (isolating C2 from C1):
	// On that turn, stack.run() calls utls.OnRead BEFORE OnTurnEnd drains
	// outPending, so outPending drains to 0 at turn end while wantMsg stays
	// unread below. Without C2 fixed, nothing wakes a follow-up read turn.
	lower.unblock()
	time.Sleep(20 * time.Millisecond)
	_ = cliConn.Wake()

	dl := time.Now().Add(2 * time.Second)
	for cliConn.OutboundBuffered() > 0 && time.Now().Before(dl) {
		time.Sleep(2 * time.Millisecond)
	}
	if cliConn.OutboundBuffered() != 0 {
		t.Fatalf("outPending did not drain: OutboundBuffered=%d", cliConn.OutboundBuffered())
	}

	select {
	case got := <-cliRecvCh:
		if got != wantMsg {
			t.Fatalf("client got %q, want %q", got, wantMsg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("client never received peer message after outHeld drained to 0 (C2 read stall deadlock)")
	}
}

// TestUTLSCloseWriteWithOutPendingDoesNotDropTail reproduces H7:
// Calling CloseWrite when lower is full (so close_notify overflows into
// utls.outPending) must NOT call ctx.Lower().CloseWrite() until outPending
// drains; otherwise lower shuts its write half first and close_notify is lost,
// causing the server to observe io.ErrUnexpectedEOF instead of clean io.EOF.
func TestUTLSCloseWriteWithOutPendingDoesNotDropTail(t *testing.T) {
	srvTLS, cliTLS := testTLSConfigs(t)

	resCh := make(chan error, 1)
	srvEv := &uio.Events{
		Pollers:       1,
		AllowHalfOpen: true,
		Handler: uio.FuncHandler{
			Read: func(c uio.Conn) error {
				buf := make([]byte, 256)
				for {
					n, err := c.Read(buf)
					if err != nil {
						select {
						case resCh <- err:
						default:
						}
						return nil
					}
					if n == 0 {
						return nil
					}
				}
			},
			Close: func(_ uio.Conn, err error) {
				select {
				case resCh <- err:
				default:
				}
			},
		},
	}
	startEvents(t, srvEv)
	ln := listenRetry(t, srvEv, "tcp://127.0.0.1:0", uio.WithLayers(
		utls.ServerLayer(utls.LayerOptions{TLSConfig: srvTLS}),
	))

	cliOpenCh := make(chan uio.Conn, 1)
	cliEv := &uio.Events{
		Pollers:       1,
		AllowHalfOpen: true,
		Handler: uio.FuncHandler{
			Open: func(c uio.Conn) { cliOpenCh <- c },
		},
	}
	startEvents(t, cliEv)

	lower := &flowControlledLower{}
	_ = dialRetry(t, cliEv, "tcp://"+ln.Addr().String(), uio.WithLayers(
		lower,
		utls.ClientLayer(utls.LayerOptions{TLSConfig: cliTLS}),
	))
	cliConn := <-cliOpenCh

	// Block lower while utls.outHeld == 0, then call CloseWrite:
	// layerNode.shutDown() invokes utls.CloseWrite() immediately; close_notify
	// (~24 bytes) partially overflows into outPending (lower takes 16B and
	// returns ErrOutboundOverflow for the tail). With H7, utls.CloseWrite()
	// immediately calls lower.CloseWrite(), shutting lower before the tail of
	// close_notify is written!
	lower.block()
	if err := cliConn.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}

	// Reopen lower; utls must flush the remaining close_notify bytes BEFORE
	// calling lower.CloseWrite(), so server sees clean io.EOF (not unexpected EOF).
	lower.unblock()

	select {
	case err := <-resCh:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("server got err=%v, want clean io.EOF (H7 closed lower before flushing close_notify)", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("server timed out waiting for close_notify (OutboundBuffered=%d, lowerHeld=%d)",
			cliConn.OutboundBuffered(), lower.heldLen())
	}
}
