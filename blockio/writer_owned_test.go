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

package blockio_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/blockio"
	"github.com/urpc/uio/internal/bytebuf"
	"github.com/urpc/uio/umux"
	"github.com/urpc/uio/utls"
)

// makeOwnedFrame builds a length-prefixed frame in a pooled *uio.Buffer:
// [4-byte big-endian payload length][4-byte big-endian frameID][pattern payload].
func makeOwnedFrame(id uint32, payloadLen int) *uio.Buffer {
	total := 8 + payloadLen
	buf := uio.AcquireBuffer(total)
	var hdr [8]byte
	binary.BigEndian.PutUint32(hdr[0:4], uint32(payloadLen))
	binary.BigEndian.PutUint32(hdr[4:8], id)
	_, _ = buf.Write(hdr[:])
	fill := byte(id*31 + 7)
	payload := bytes.Repeat([]byte{fill}, payloadLen)
	_, _ = buf.Write(payload)
	return buf
}

// readFrame reads one length-prefixed frame from r and verifies its payload pattern.
func readFrame(r io.Reader) (uint32, int, error) {
	var hdr [8]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, 0, err
	}
	payloadLen := int(binary.BigEndian.Uint32(hdr[0:4]))
	id := binary.BigEndian.Uint32(hdr[4:8])
	payload := make([]byte, payloadLen)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, 0, err
	}
	want := byte(id*31 + 7)
	for i, b := range payload {
		if b != want {
			return id, payloadLen, fmt.Errorf("corrupt frame %d byte at index %d: got 0x%02x, want 0x%02x", id, i, b, want)
		}
	}
	return id, payloadLen, nil
}

// shrinkPeerRecvBuf lowers the peer's kernel receive buffer so a stalled reader
// reliably saturates TCP backpressure quickly across macOS and Linux loopback.
func shrinkPeerRecvBuf(peer net.Conn) {
	if tc, ok := peer.(*net.TCPConn); ok {
		_ = tc.SetReadBuffer(32 << 10)
	}
}

// stallWriterBackpressure pushes frames into w until outbound backpressure
// deterministically engages (a probe hits DeadlineExceeded AND raw has queued
// bytes awaiting socket writeability).
func stallWriterBackpressure(t *testing.T, w *blockio.Writer, raw uio.Conn, framePayload int) int {
	t.Helper()
	sent := 0
	for i := range 8192 {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		n, err := w.WriteOwnedContext(ctx, makeOwnedFrame(uint32(i+1), framePayload))
		cancel()
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) && raw.OutboundBuffered() > 0 {
				return sent
			}
			if errors.Is(err, context.DeadlineExceeded) {
				// Transient scheduler stall before queue actually filled; retry.
				continue
			}
			t.Fatalf("unexpected error while saturating backpressure: %v", err)
		}
		if n != 8+framePayload {
			t.Fatalf("WriteOwnedContext wrote %d, want %d", n, 8+framePayload)
		}
		sent++
	}
	t.Fatalf("failed to engage outbound backpressure after %d frames (buffered=%d)", sent, raw.OutboundBuffered())
	return sent
}

func TestWriterWriteOwnedContextBackpressureAndIntegrity(t *testing.T) {
	const (
		maxOut       = 64 << 10
		framePayload = 16 << 10
		totalFrames  = 160
	)
	type pair struct {
		w   *blockio.Writer
		raw uio.Conn
	}
	ready := make(chan pair, 1)

	ev := &uio.Events{
		MaxOutboundBuffered: maxOut,
		Handler: uio.FuncHandler{
			Open: func(c uio.Conn) {
				w, err := blockio.NewWriter(c)
				if err != nil {
					t.Errorf("NewWriter: %v", err)
					_ = c.Close()
					return
				}
				c.SetUserdata(w)
				ready <- pair{w: w, raw: c}
			},
			Close: func(c uio.Conn, err error) {
				if w, ok := c.Userdata().(*blockio.Writer); ok && w != nil {
					w.Release(err)
				}
			},
		},
	}
	stopEv, err := startEvents(ev)
	if err != nil {
		t.Fatalf("startEvents: %v", err)
	}
	defer stopEv()

	ln, err := ev.Listen("tcp://127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	peer, err := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer peer.Close()
	shrinkPeerRecvBuf(peer)

	var p pair
	select {
	case p = <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server conn")
	}

	// Keep the peer paused until the sender actually queues outbound bytes
	// (deterministic backpressure engagement), then drain and verify every frame.
	startRead := make(chan struct{})
	readerDone := make(chan error, 1)
	go func() {
		<-startRead
		for i := range totalFrames {
			id, plen, rerr := readFrame(peer)
			if rerr != nil {
				readerDone <- rerr
				return
			}
			if id != uint32(i+1) || plen != framePayload {
				readerDone <- fmt.Errorf("frame %d mismatch: got id=%d plen=%d", i+1, id, plen)
				return
			}
		}
		readerDone <- nil
	}()

	go func() {
		deadline := time.Now().Add(2 * time.Second)
		for p.raw.OutboundBuffered() == 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		close(startRead)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for i := range totalFrames {
		n, werr := p.w.WriteOwnedContext(ctx, makeOwnedFrame(uint32(i+1), framePayload))
		if werr != nil {
			t.Fatalf("frame %d WriteOwnedContext failed: %v", i+1, werr)
		}
		if n != 8+framePayload {
			t.Fatalf("frame %d wrote %d, want %d", i+1, n, 8+framePayload)
		}
	}

	select {
	case rerr := <-readerDone:
		if rerr != nil {
			t.Fatalf("peer read failed: %v", rerr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for peer to verify all frames")
	}
}

func TestWriterWriteOwnedContextConcurrentIndependentCtx(t *testing.T) {
	const (
		maxOut       = 64 << 10
		framePayload = 16 << 10
	)
	type pair struct {
		w   *blockio.Writer
		raw uio.Conn
	}
	ready := make(chan pair, 1)

	ev := &uio.Events{
		MaxOutboundBuffered: maxOut,
		Handler: uio.FuncHandler{
			Open: func(c uio.Conn) {
				w, err := blockio.NewWriter(c)
				if err != nil {
					t.Errorf("NewWriter: %v", err)
					_ = c.Close()
					return
				}
				c.SetUserdata(w)
				ready <- pair{w: w, raw: c}
			},
			Close: func(c uio.Conn, err error) {
				if w, ok := c.Userdata().(*blockio.Writer); ok && w != nil {
					w.Release(err)
				}
			},
		},
	}
	stopEv, err := startEvents(ev)
	if err != nil {
		t.Fatalf("startEvents: %v", err)
	}
	defer stopEv()

	ln, err := ev.Listen("tcp://127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	peer, err := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer peer.Close()
	shrinkPeerRecvBuf(peer)

	var p pair
	select {
	case p = <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server conn")
	}

	// Fill outbound buffers while peer is completely stalled.
	initialSent := stallWriterBackpressure(t, p.w, p.raw, framePayload)

	// Launch a long-lived caller first; then launch a short-timeout caller and
	// a manually canceled caller concurrently. Neither canceled caller may be
	// blocked behind the long-lived caller, nor corrupt the framing stream.
	longCtx, longCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer longCancel()
	longErr := make(chan error, 1)
	const longID uint32 = 90001
	go func() {
		_, err := p.w.WriteOwnedContext(longCtx, makeOwnedFrame(longID, framePayload))
		longErr <- err
	}()

	time.Sleep(25 * time.Millisecond)

	shortStart := time.Now()
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer shortCancel()
	if _, err := p.w.WriteOwnedContext(shortCtx, makeOwnedFrame(90002, framePayload)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("short ctx err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(shortStart); elapsed > time.Second {
		t.Fatalf("short ctx took %v, expected prompt cancellation independent of long writer", elapsed)
	}

	manualCtx, manualCancel := context.WithCancel(context.Background())
	manualErr := make(chan error, 1)
	go func() {
		_, err := p.w.WriteOwnedContext(manualCtx, makeOwnedFrame(90003, framePayload))
		manualErr <- err
	}()
	time.Sleep(20 * time.Millisecond)
	manualCancel()
	select {
	case err := <-manualErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("manual cancel err = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("manually canceled WriteOwnedContext did not return promptly")
	}

	// Now let the peer drain all frames: initialSent + longID + postID.
	const postID uint32 = 90004
	wantTotal := initialSent + 2
	seen := make(map[uint32]int, wantTotal)
	readErr := make(chan error, 1)
	go func() {
		for range wantTotal {
			id, plen, rerr := readFrame(peer)
			if rerr != nil {
				readErr <- rerr
				return
			}
			if plen != framePayload {
				readErr <- fmt.Errorf("unexpected frame payload size %d", plen)
				return
			}
			seen[id]++
		}
		readErr <- nil
	}()

	select {
	case err := <-longErr:
		if err != nil {
			t.Fatalf("long writer failed after peer resumed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("long writer did not unblock after peer resumed")
	}

	postCtx, postCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer postCancel()
	if _, err := p.w.WriteOwnedContext(postCtx, makeOwnedFrame(postID, framePayload)); err != nil {
		t.Fatalf("post-recovery WriteOwnedContext failed: %v", err)
	}

	select {
	case rerr := <-readErr:
		if rerr != nil {
			t.Fatalf("peer verification failed (possible torn frame): %v", rerr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for peer drain")
	}
	if seen[longID] != 1 || seen[postID] != 1 {
		t.Fatalf("expected longID and postID once each, got long=%d post=%d", seen[longID], seen[postID])
	}
	if seen[90002] != 0 || seen[90003] != 0 {
		t.Fatalf("canceled frames leaked onto wire: 90002=%d 90003=%d", seen[90002], seen[90003])
	}
}

func TestWriterWriteOwnedContextLargeFrameAboveSoftWindow(t *testing.T) {
	// Frames larger than writeWindow (512 KiB) must still succeed atomically
	// when MaxOutboundBuffered is 0, negative (unlimited), or large enough.
	for _, tc := range []struct {
		name   string
		maxOut int
	}{
		{name: "unlimited_zero", maxOut: 0},
		{name: "unlimited_negative", maxOut: -1},
		{name: "bounded_2MiB", maxOut: 2 << 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const payloadLen = 1 << 20 // 1 MiB > 512 KiB soft writeWindow
			ready := make(chan *blockio.Writer, 1)
			ev := &uio.Events{
				MaxOutboundBuffered: tc.maxOut,
				Handler: uio.FuncHandler{
					Open: func(c uio.Conn) {
						w, err := blockio.NewWriter(c)
						if err != nil {
							t.Errorf("NewWriter: %v", err)
							_ = c.Close()
							return
						}
						c.SetUserdata(w)
						ready <- w
					},
					Close: func(c uio.Conn, err error) {
						if w, ok := c.Userdata().(*blockio.Writer); ok && w != nil {
							w.Release(err)
						}
					},
				},
			}
			stopEv, err := startEvents(ev)
			if err != nil {
				t.Fatalf("startEvents: %v", err)
			}
			defer stopEv()

			ln, err := ev.Listen("tcp://127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			defer ln.Close()

			peer, err := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer peer.Close()

			var w *blockio.Writer
			select {
			case w = <-ready:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for writer")
			}

			done := make(chan error, 1)
			go func() {
				for i := range 3 {
					id, plen, rerr := readFrame(peer)
					if rerr != nil {
						done <- rerr
						return
					}
					if id != uint32(i+1) || plen != payloadLen {
						done <- fmt.Errorf("large frame mismatch: id=%d plen=%d", id, plen)
						return
					}
				}
				done <- nil
			}()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			for i := range 3 {
				n, werr := w.WriteOwnedContext(ctx, makeOwnedFrame(uint32(i+1), payloadLen))
				if werr != nil {
					t.Fatalf("large frame %d failed: %v", i+1, werr)
				}
				if n != 8+payloadLen {
					t.Fatalf("large frame %d wrote %d, want %d", i+1, n, 8+payloadLen)
				}
			}

			select {
			case rerr := <-done:
				if rerr != nil {
					t.Fatalf("peer read failed: %v", rerr)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("timed out waiting for peer read")
			}
		})
	}
}

func TestWriterWriteOwnedContextExactAndOversizeLimit(t *testing.T) {
	const maxOut = 32 << 10
	for _, useTLS := range []bool{false, true} {
		name := "plain"
		if useTLS {
			name = "tls"
		}
		t.Run(name, func(t *testing.T) {
			ready := make(chan *blockio.Writer, 1)
			ev := &uio.Events{
				MaxOutboundBuffered: maxOut,
				Handler: uio.FuncHandler{
					Open: func(c uio.Conn) {
						w, err := blockio.NewWriter(c)
						if err != nil {
							t.Errorf("NewWriter: %v", err)
							_ = c.Close()
							return
						}
						c.SetUserdata(w)
						ready <- w
					},
					Close: func(c uio.Conn, err error) {
						if w, ok := c.Userdata().(*blockio.Writer); ok && w != nil {
							w.Release(err)
						}
					},
				},
			}
			stopEv, err := startEvents(ev)
			if err != nil {
				t.Fatalf("startEvents: %v", err)
			}
			defer stopEv()

			var (
				ln   uio.Listener
				peer io.ReadCloser
			)
			if useTLS {
				srvCfg, cliCfg := makeTestTLSConfigs(t)
				ln, err = ev.Listen("tcp://127.0.0.1:0",
					uio.WithLayers(utls.ServerLayer(utls.LayerOptions{TLSConfig: srvCfg})))
				if err != nil {
					t.Fatalf("listen TLS: %v", err)
				}
				defer ln.Close()
				cliEv := &uio.Events{Handler: &blockio.Handler{}}
				stopCli, err := startEvents(cliEv)
				if err != nil {
					t.Fatalf("start cliEv: %v", err)
				}
				defer stopCli()
				dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer dcancel()
				cliConn, err := blockio.Dial(dctx, cliEv, "tcp://"+ln.Addr().String(),
					uio.WithLayers(utls.ClientLayer(utls.LayerOptions{TLSConfig: cliCfg})))
				if err != nil {
					t.Fatalf("dial TLS: %v", err)
				}
				defer cliConn.Close()
				peer = cliConn
			} else {
				ln, err = ev.Listen("tcp://127.0.0.1:0")
				if err != nil {
					t.Fatalf("listen: %v", err)
				}
				defer ln.Close()
				rawPeer, err := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
				if err != nil {
					t.Fatalf("dial: %v", err)
				}
				defer rawPeer.Close()
				peer = rawPeer
			}

			var w *blockio.Writer
			select {
			case w = <-ready:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for writer")
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			// Oversize frame (maxOut + 8) fails fast immediately.
			start := time.Now()
			if n, err := w.WriteOwnedContext(ctx, makeOwnedFrame(1, maxOut)); !errors.Is(err, uio.ErrOutboundOverflow) || n != 0 {
				t.Fatalf("oversize WriteOwnedContext = (%d, %v), want (0, ErrOutboundOverflow)", n, err)
			}
			if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
				t.Fatalf("oversize WriteOwnedContext took %v, expected immediate fail-fast", elapsed)
			}

			// Exact-limit frame (buf.Len() == maxOut) succeeds even over TLS
			// where encrypted ciphertext exceeds maxOut.
			exactPayload := maxOut - 8
			if n, err := w.WriteOwnedContext(ctx, makeOwnedFrame(77, exactPayload)); err != nil || n != maxOut {
				t.Fatalf("exact-limit WriteOwnedContext = (%d, %v), want (%d, nil)", n, err, maxOut)
			}
			id, plen, err := readFrame(peer)
			if err != nil || id != 77 || plen != exactPayload {
				t.Fatalf("exact-limit frame read = (%d, %d, %v), want (77, %d, nil)", id, plen, err, exactPayload)
			}
		})
	}
}

func TestWriterWriteOwnedContextLayeredTLSConcurrent(t *testing.T) {
	// Exercise both small frames (8 KiB) and > limit/2 frames (40 KiB under
	// 64 KiB MaxOutboundBuffered) so concurrent writers heavily contend on
	// layerStack.reserve/release Dekker wakeups without deadlocking.
	for _, tc := range []struct {
		name         string
		maxOut       int
		workers      int
		perWorker    int
		framePayload int
	}{
		{name: "many_small", maxOut: 64 << 10, workers: 8, perWorker: 20, framePayload: 8 << 10},
		{name: "half_limit_reserve_contention", maxOut: 64 << 10, workers: 6, perWorker: 15, framePayload: 40 << 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srvCfg, cliCfg := makeTestTLSConfigs(t)
			ready := make(chan *blockio.Writer, 1)

			ev := &uio.Events{
				MaxOutboundBuffered: tc.maxOut,
				Handler: uio.FuncHandler{
					Open: func(c uio.Conn) {
						w, err := blockio.NewWriter(c)
						if err != nil {
							t.Errorf("NewWriter: %v", err)
							_ = c.Close()
							return
						}
						c.SetUserdata(w)
						ready <- w
					},
					Close: func(c uio.Conn, err error) {
						if w, ok := c.Userdata().(*blockio.Writer); ok && w != nil {
							w.Release(err)
						}
					},
				},
			}
			stopEv, err := startEvents(ev)
			if err != nil {
				t.Fatalf("startEvents: %v", err)
			}
			defer stopEv()

			ln, err := ev.Listen("tcp://127.0.0.1:0",
				uio.WithLayers(utls.ServerLayer(utls.LayerOptions{TLSConfig: srvCfg})))
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			defer ln.Close()

			cliEv := &uio.Events{Handler: &blockio.Handler{}}
			stopCli, err := startEvents(cliEv)
			if err != nil {
				t.Fatalf("start cliEv: %v", err)
			}
			defer stopCli()

			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			cliConn, err := blockio.Dial(ctx, cliEv, "tcp://"+ln.Addr().String(),
				uio.WithLayers(utls.ClientLayer(utls.LayerOptions{TLSConfig: cliCfg})))
			if err != nil {
				t.Fatalf("dial TLS: %v", err)
			}
			defer cliConn.Close()

			var w *blockio.Writer
			select {
			case w = <-ready:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for server TLS writer")
			}

			total := tc.workers * tc.perWorker
			received := make(map[uint32]int, total)
			readDone := make(chan error, 1)
			go func() {
				for range total {
					id, plen, rerr := readFrame(cliConn)
					if rerr != nil {
						readDone <- rerr
						return
					}
					if plen != tc.framePayload {
						readDone <- fmt.Errorf("unexpected TLS frame size %d, want %d", plen, tc.framePayload)
						return
					}
					received[id]++
				}
				readDone <- nil
			}()

			var wg sync.WaitGroup
			errCh := make(chan error, tc.workers)
			for g := range tc.workers {
				wg.Add(1)
				go func(workerID int) {
					defer wg.Done()
					for i := range tc.perWorker {
						id := uint32(workerID*1000 + i + 1)
						n, werr := w.WriteOwnedContext(ctx, makeOwnedFrame(id, tc.framePayload))
						if werr != nil {
							errCh <- werr
							return
						}
						if n != 8+tc.framePayload {
							errCh <- fmt.Errorf("short TLS WriteOwnedContext: %d", n)
							return
						}
					}
				}(g)
			}
			wg.Wait()
			close(errCh)
			for werr := range errCh {
				t.Fatalf("concurrent TLS WriteOwnedContext error: %v", werr)
			}

			select {
			case rerr := <-readDone:
				if rerr != nil {
					t.Fatalf("TLS client read failed: %v", rerr)
				}
			case <-time.After(15 * time.Second):
				t.Fatal("timed out waiting for TLS frames")
			}
			if len(received) != total {
				t.Fatalf("received %d distinct TLS frames, want %d", len(received), total)
			}
		})
	}
}

func TestWriterWriteOwnedContextUmuxStreamBackpressure(t *testing.T) {
	const (
		winSize      = 256 << 10
		framePayload = 16 << 10
		totalFrames  = 48 // 768 KiB > 256 KiB umux stream window
	)

	srvStreamCh := make(chan *blockio.Conn, 1)
	srvHandler := &blockio.Handler{
		Accept: func(c *blockio.Conn) {
			srvStreamCh <- c
		},
	}

	srv := umux.NewServer(umux.Config{
		WindowSize: winSize,
		Handler:    srvHandler,
	})
	defer func() {
		_ = srv.Close(nil)
		_ = srv.Wait()
	}()

	ln, err := srv.Listen("tcp://127.0.0.1:0")
	if err != nil {
		t.Fatalf("umux listen: %v", err)
	}
	defer ln.Close()

	cli := umux.NewClient(umux.Config{WindowSize: winSize})
	defer func() {
		_ = cli.Close(nil)
		_ = cli.Wait()
	}()

	dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer dialCancel()
	sess, err := cli.Dial(dialCtx, "tcp://"+ln.Addr().String())
	if err != nil {
		t.Fatalf("umux dial: %v", err)
	}
	defer sess.Close(nil)

	st, err := sess.Open(dialCtx)
	if err != nil {
		t.Fatalf("umux Open: %v", err)
	}
	w, err := blockio.NewWriter(st)
	if err != nil {
		t.Fatalf("NewWriter(umux.Stream): %v", err)
	}
	defer w.Release(nil)

	// A single frame larger than umux WindowSize fails fast with ErrOutboundOverflow.
	if n, err := w.WriteOwnedContext(dialCtx, makeOwnedFrame(0, winSize)); !errors.Is(err, uio.ErrOutboundOverflow) || n != 0 {
		t.Fatalf("oversize umux WriteOwnedContext = (%d, %v), want (0, ErrOutboundOverflow)", n, err)
	}

	// Send frames exceeding the 256 KiB peer stream window while the server
	// stream is NOT reading yet.
	var sentCount atomic.Int32
	sendDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for i := range totalFrames {
			if _, werr := w.WriteOwnedContext(ctx, makeOwnedFrame(uint32(i+1), framePayload)); werr != nil {
				sendDone <- werr
				return
			}
			sentCount.Add(1)
		}
		sendDone <- nil
	}()

	var srvStream *blockio.Conn
	select {
	case srvStream = <-srvStreamCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server umux stream")
	}
	defer srvStream.Close()

	// Wait deterministically until both the server blockio inbound window
	// (256 KiB) and the umux stream receive window (256 KiB) are full and the
	// sender has stalled (sentCount stops advancing).
	waitUntil := time.Now().Add(5 * time.Second)
	stable := 0
	last := int32(-1)
	for time.Now().Before(waitUntil) {
		cur := sentCount.Load()
		if cur >= 16 && cur == last {
			stable++
			if stable >= 6 { // ~30ms with zero progress
				break
			}
		} else {
			stable = 0
			last = cur
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := sentCount.Load(); got < 16 || got >= totalFrames || stable < 6 {
		t.Fatalf("unexpected sentCount while umux peer stalled: got=%d stable=%d (want 16..%d stalled)", got, stable, totalFrames-1)
	}

	// Verify an independent short-timeout caller fails promptly while parked.
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer shortCancel()
	if _, err := w.WriteOwnedContext(shortCtx, makeOwnedFrame(9999, framePayload)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("short ctx on stalled umux stream = %v, want context.DeadlineExceeded", err)
	}

	// Drain all frames on the server stream; WINDOW_UPDATE wakes the parked sender.
	for i := range totalFrames {
		id, plen, rerr := readFrame(srvStream)
		if rerr != nil {
			t.Fatalf("server umux read frame %d: %v", i+1, rerr)
		}
		if id != uint32(i+1) || plen != framePayload {
			t.Fatalf("server umux frame %d = (%d, %d), want (%d, %d)", i+1, id, plen, i+1, framePayload)
		}
	}

	select {
	case err := <-sendDone:
		if err != nil {
			t.Fatalf("umux sender failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("umux sender did not finish after peer drained")
	}
}

func TestWriterWriteOwnedContextCloseWriteUnblocksParked(t *testing.T) {
	const (
		maxOut       = 64 << 10
		framePayload = 16 << 10
	)
	type pair struct {
		w   *blockio.Writer
		raw uio.Conn
	}
	ready := make(chan pair, 1)

	ev := &uio.Events{
		MaxOutboundBuffered: maxOut,
		AllowHalfOpen:       true,
		Handler: uio.FuncHandler{
			Open: func(c uio.Conn) {
				w, err := blockio.NewWriter(c)
				if err != nil {
					t.Errorf("NewWriter: %v", err)
					_ = c.Close()
					return
				}
				c.SetUserdata(w)
				ready <- pair{w: w, raw: c}
			},
			Close: func(c uio.Conn, err error) {
				if w, ok := c.Userdata().(*blockio.Writer); ok && w != nil {
					w.Release(err)
				}
			},
		},
	}
	stopEv, err := startEvents(ev)
	if err != nil {
		t.Fatalf("startEvents: %v", err)
	}
	defer stopEv()

	ln, err := ev.Listen("tcp://127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	peer, err := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer peer.Close()
	shrinkPeerRecvBuf(peer)

	var p pair
	select {
	case p = <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server conn")
	}
	stallWriterBackpressure(t, p.w, p.raw, framePayload)

	parkedErr := make(chan error, 1)
	go func() {
		_, werr := p.w.WriteOwnedContext(context.Background(), makeOwnedFrame(7001, framePayload))
		parkedErr <- werr
	}()
	time.Sleep(30 * time.Millisecond)

	// Half-closing the write side while bytes remain queued (connection still
	// open, OnClose/Release NOT called) must immediately wake the parked writer.
	if err := p.raw.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}

	select {
	case err := <-parkedErr:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("parked writer after CloseWrite = %v, want net.ErrClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("parked WriteOwnedContext hung after CloseWrite on half-open conn")
	}
}

func TestWriterDynamicSetWriteDeadlineDuringBackpressure(t *testing.T) {
	const (
		maxOut       = 32 << 10
		framePayload = 8 << 10
	)
	type pair struct {
		w   *blockio.Writer
		raw uio.Conn
	}
	ready := make(chan pair, 1)

	ev := &uio.Events{
		MaxOutboundBuffered: maxOut,
		Handler: uio.FuncHandler{
			Open: func(c uio.Conn) {
				w, err := blockio.NewWriter(c)
				if err != nil {
					t.Errorf("NewWriter: %v", err)
					_ = c.Close()
					return
				}
				c.SetUserdata(w)
				ready <- pair{w: w, raw: c}
			},
			Close: func(c uio.Conn, err error) {
				if w, ok := c.Userdata().(*blockio.Writer); ok && w != nil {
					w.Release(err)
				}
			},
		},
	}
	stopEv, err := startEvents(ev)
	if err != nil {
		t.Fatalf("startEvents: %v", err)
	}
	defer stopEv()

	ln, err := ev.Listen("tcp://127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	peer, err := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer peer.Close()
	shrinkPeerRecvBuf(peer)

	var p pair
	select {
	case p = <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server conn")
	}
	stallWriterBackpressure(t, p.w, p.raw, framePayload)

	// Start both a Write (mustWait path under small MaxOutboundBuffered) and a
	// WriteOwnedContext while stalled. Extending and clearing the deadline must
	// keep them parked cleanly; pulling the deadline into the past must wake
	// both promptly with os.ErrDeadlineExceeded.
	writeErr := make(chan error, 1)
	ownedErr := make(chan error, 1)
	go func() {
		_, werr := p.w.Write(bytes.Repeat([]byte{'w'}, 16<<10))
		writeErr <- werr
	}()
	go func() {
		_, werr := p.w.WriteOwnedContext(context.Background(), makeOwnedFrame(8001, framePayload))
		ownedErr <- werr
	}()
	time.Sleep(30 * time.Millisecond)

	// Set a future deadline, then clear it (exercises timer.Stop on clear).
	if err := p.w.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("SetWriteDeadline future: %v", err)
	}
	time.Sleep(15 * time.Millisecond)
	if err := p.w.SetWriteDeadline(time.Time{}); err != nil {
		t.Fatalf("SetWriteDeadline clear: %v", err)
	}
	time.Sleep(15 * time.Millisecond)

	select {
	case err := <-writeErr:
		t.Fatalf("Write returned prematurely after deadline extend/clear: %v", err)
	case err := <-ownedErr:
		t.Fatalf("WriteOwnedContext returned prematurely after deadline extend/clear: %v", err)
	default:
	}

	// Now expire the deadline to unblock both immediately.
	if err := p.w.SetWriteDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatalf("SetWriteDeadline past: %v", err)
	}
	for name, ch := range map[string]chan error{"Write": writeErr, "WriteOwnedContext": ownedErr} {
		select {
		case err := <-ch:
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("%s after expired deadline = %v, want os.ErrDeadlineExceeded", name, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s did not wake on expired SetWriteDeadline", name)
		}
	}
}

func TestWriterWriteOwnedContextEdgeContracts(t *testing.T) {
	onTurnErr := make(chan error, 2)
	type pair struct {
		w   *blockio.Writer
		raw uio.Conn
	}
	ready := make(chan pair, 1)

	ev := &uio.Events{
		MaxOutboundBuffered: 32 << 10,
		Handler: uio.FuncHandler{
			Open: func(c uio.Conn) {
				w, err := blockio.NewWriter(c)
				if err != nil {
					t.Errorf("NewWriter: %v", err)
					_ = c.Close()
					return
				}
				c.SetUserdata(w)
				// Both non-nil and nil buffer calls inside OnOpen must return ErrOnTurn.
				_, terr1 := w.WriteOwnedContext(context.Background(), makeOwnedFrame(1, 16))
				_, terr2 := w.WriteOwnedContext(context.Background(), nil)
				onTurnErr <- terr1
				onTurnErr <- terr2
				ready <- pair{w: w, raw: c}
			},
			Close: func(c uio.Conn, err error) {
				if w, ok := c.Userdata().(*blockio.Writer); ok && w != nil {
					w.Release(err)
				}
			},
		},
	}
	stopEv, err := startEvents(ev)
	if err != nil {
		t.Fatalf("startEvents: %v", err)
	}
	defer stopEv()

	ln, err := ev.Listen("tcp://127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	peer, err := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer peer.Close()
	shrinkPeerRecvBuf(peer)

	for range 2 {
		if err := <-onTurnErr; !errors.Is(err, blockio.ErrOnTurn) {
			t.Fatalf("WriteOwnedContext on own turn = %v, want ErrOnTurn", err)
		}
	}
	p := <-ready

	// 1. nil ctx, nil buffer, and empty buffer succeed cleanly on an open writer.
	if n, err := p.w.WriteOwnedContext(nil, nil); err != nil || n != 0 {
		t.Fatalf("nil ctx + nil buffer = (%d, %v), want (0, nil)", n, err)
	}
	if n, err := p.w.WriteOwnedContext(nil, uio.AcquireBuffer(16)); err != nil || n != 0 {
		t.Fatalf("nil ctx + empty buffer = (%d, %v), want (0, nil)", n, err)
	}
	if n, err := p.w.WriteOwnedContext(nil, makeOwnedFrame(11, 32)); err != nil || n != 40 {
		t.Fatalf("nil ctx + frame = (%d, %v), want (40, nil)", n, err)
	}
	if id, plen, err := readFrame(peer); err != nil || id != 11 || plen != 32 {
		t.Fatalf("nil ctx frame read = (%d, %d, %v), want (11, 32, nil)", id, plen, err)
	}

	// 2. Expired SetWriteDeadline fails nil, empty, and non-empty buffers with os.ErrDeadlineExceeded.
	if err := p.w.SetWriteDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatalf("SetWriteDeadline: %v", err)
	}
	if _, err := p.w.WriteOwnedContext(context.Background(), nil); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("nil buffer with expired deadline = %v, want os.ErrDeadlineExceeded", err)
	}
	if _, err := p.w.WriteOwnedContext(context.Background(), uio.AcquireBuffer(16)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("empty buffer with expired deadline = %v, want os.ErrDeadlineExceeded", err)
	}
	if _, err := p.w.WriteOwnedContext(context.Background(), makeOwnedFrame(2, 64)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("non-empty buffer with expired deadline = %v, want os.ErrDeadlineExceeded", err)
	}
	if err := p.w.SetWriteDeadline(time.Time{}); err != nil {
		t.Fatalf("clear SetWriteDeadline: %v", err)
	}

	// 3. Already-canceled ctx returns ctx.Err() for both nil and non-nil buffers.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.w.WriteOwnedContext(canceledCtx, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx + nil buffer = %v, want context.Canceled", err)
	}
	if _, err := p.w.WriteOwnedContext(canceledCtx, makeOwnedFrame(3, 64)); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx = %v, want context.Canceled", err)
	}

	// 4. Writer.Release(customErr) unblocks a parked WriteOwnedContext immediately.
	stallWriterBackpressure(t, p.w, p.raw, 8<<10)
	parkedErr := make(chan error, 1)
	go func() {
		_, werr := p.w.WriteOwnedContext(context.Background(), makeOwnedFrame(4, 8<<10))
		parkedErr <- werr
	}()
	time.Sleep(30 * time.Millisecond)

	customCause := errors.New("connection shut down by peer")
	p.w.Release(customCause)

	select {
	case err := <-parkedErr:
		if !errors.Is(err, customCause) {
			t.Fatalf("parked writer after Release = %v, want %v", err, customCause)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("parked writer did not wake on Release")
	}

	// Subsequent writes (nil, empty, normal, and oversize) all report customCause.
	if _, err := p.w.WriteOwnedContext(context.Background(), nil); !errors.Is(err, customCause) {
		t.Fatalf("post-Release nil buffer = %v, want %v", err, customCause)
	}
	if _, err := p.w.WriteOwnedContext(context.Background(), uio.AcquireBuffer(16)); !errors.Is(err, customCause) {
		t.Fatalf("post-Release empty buffer = %v, want %v", err, customCause)
	}
	if _, err := p.w.WriteOwnedContext(context.Background(), makeOwnedFrame(5, 64)); !errors.Is(err, customCause) {
		t.Fatalf("post-Release non-empty buffer = %v, want %v", err, customCause)
	}
	if _, err := p.w.WriteOwnedContext(context.Background(), makeOwnedFrame(6, 64<<10)); !errors.Is(err, customCause) {
		t.Fatalf("post-Release oversize buffer = %v, want %v", err, customCause)
	}

	// 5. NewWriter on an already-closed connection fails writes with net.ErrClosed.
	_ = p.raw.Abort(net.ErrClosed)
	deadline := time.Now().Add(2 * time.Second)
	for p.raw.State()&uio.StateClosed == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if p.raw.State()&uio.StateClosed == 0 {
		t.Fatal("connection did not reach StateClosed after Abort")
	}
	closedWriter, err := blockio.NewWriter(p.raw)
	if err != nil {
		t.Fatalf("NewWriter on closed conn: %v", err)
	}
	if _, err := closedWriter.WriteOwnedContext(context.Background(), makeOwnedFrame(7, 32)); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("WriteOwnedContext on closed conn writer = %v, want net.ErrClosed", err)
	}
}

func TestConnWriteOwnedContextBackpressureTimeoutAndClose(t *testing.T) {
	const (
		maxOut       = 32 << 10
		framePayload = 8 << 10
	)
	accepted := make(chan *blockio.Conn, 1)
	ev := &uio.Events{
		MaxOutboundBuffered: maxOut,
		Handler: &blockio.Handler{
			Accept: func(c *blockio.Conn) {
				accepted <- c
			},
		},
	}
	stopEv, err := startEvents(ev)
	if err != nil {
		t.Fatalf("startEvents: %v", err)
	}
	defer stopEv()

	ln, err := ev.Listen("tcp://127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	peer, err := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer peer.Close()
	shrinkPeerRecvBuf(peer)

	var srv *blockio.Conn
	select {
	case srv = <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for accepted blockio.Conn")
	}
	defer srv.Close()

	// Fast path: write one frame into open outbound window and verify arrival.
	n, err := srv.WriteOwnedContext(context.Background(), makeOwnedFrame(100, 128))
	if err != nil || n != 128+8 {
		t.Fatalf("fast-path Conn.WriteOwnedContext = (%d, %v), want (%d, nil)", n, err, 128+8)
	}
	id, payloadLen, err := readFrame(peer)
	if err != nil || id != 100 || payloadLen != 128 {
		t.Fatalf("readFrame = (id=%d len=%d err=%v)", id, payloadLen, err)
	}

	// Fill outbound window until Conn.WriteOwnedContext hits backpressure timeout.
	stalled := false
	for seq := uint32(1); seq <= 8192; seq++ {
		wctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		_, werr := srv.WriteOwnedContext(wctx, makeOwnedFrame(seq, framePayload))
		cancel()
		if errors.Is(werr, context.DeadlineExceeded) && srv.Unwrap().OutboundBuffered()+8+framePayload > maxOut {
			stalled = true
			break
		}
		if werr != nil && !errors.Is(werr, context.DeadlineExceeded) {
			t.Fatalf("unexpected error while filling outbound: %v", werr)
		}
	}
	if !stalled {
		t.Fatal("Conn.WriteOwnedContext never hit backpressure timeout on stalled peer")
	}

	// Parked Conn.WriteOwnedContext wakes immediately with net.ErrClosed on Close.
	parked := make(chan error, 1)
	go func() {
		_, werr := srv.WriteOwnedContext(context.Background(), makeOwnedFrame(999, framePayload))
		parked <- werr
	}()
	time.Sleep(30 * time.Millisecond)
	_ = srv.Close()

	select {
	case werr := <-parked:
		if !errors.Is(werr, net.ErrClosed) {
			t.Fatalf("parked Conn.WriteOwnedContext after Close = %v, want net.ErrClosed", werr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("parked Conn.WriteOwnedContext did not wake on Close")
	}
}

// TestConnWriteOwnedContextLargeFrameNotStarvedBySmallFrames reproduces
// large-frame starvation under sustained mixed traffic: with a 2 MiB outbound
// ceiling (larger than the OS socket buffer so each kernel drain frees only a
// small fraction of the window) and continuous 8 KiB writers keeping the queue
// hovered above 1 MiB, a 1 MiB large frame must be admitted in FIFO order
// rather than starving behind smaller frames that still fit in the headroom.
func TestConnWriteOwnedContextLargeFrameNotStarvedBySmallFrames(t *testing.T) {
	const (
		maxOut       = 2 << 20
		smallPayload = (8 << 10) - 8
		largePayload = (1 << 20) - 8
	)
	accepted := make(chan *blockio.Conn, 1)
	ev := &uio.Events{
		MaxOutboundBuffered: maxOut,
		Handler: &blockio.Handler{
			Accept: func(c *blockio.Conn) {
				accepted <- c
			},
		},
	}
	stopEv, err := startEvents(ev)
	if err != nil {
		t.Fatalf("startEvents: %v", err)
	}
	defer stopEv()

	ln, err := ev.Listen("tcp://127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	peer, err := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer peer.Close()
	if tc, ok := peer.(*net.TCPConn); ok {
		// Keep peer SO_RCVBUF above Linux's 64 KiB loopback MSS so TCP SWS
		// does not throttle loopback drain to ~150 KB/s.
		_ = tc.SetReadBuffer(128 << 10)
	}

	var srv *blockio.Conn
	select {
	case srv = <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for accepted blockio.Conn")
	}
	defer srv.Close()
	if sc, ok := uio.SocketOf(srv.Unwrap()); ok {
		// Bound server SO_SNDBUF below the 2 MiB MaxOutboundBuffered ceiling
		// (Linux loopback defaults to 4 MiB) so each kernel drain frees a
		// small fraction of the window as this test intends.
		_ = sc.SetWriteBuffer(64 << 10)
	}

	// Paced peer reader (~16 MB/s): fast enough to drain a 1 MiB frame in ~64ms,
	// yet slow enough that 8 small-frame writers easily keep the 2 MiB outbound
	// buffer hovered in the 1-2 MiB band while each kernel flush only frees a
	// socket-buffer-sized slice (~64-128 KiB).
	stopTest, cancelTest := context.WithCancel(context.Background())
	defer cancelTest()

	var largeReceived atomic.Int32
	readerErr := make(chan error, 1)
	go func() {
		var drained int
		for {
			id, payloadLen, rerr := readFrame(peer)
			if rerr != nil {
				if stopTest.Err() != nil {
					readerErr <- nil
					return
				}
				readerErr <- rerr
				return
			}
			if id >= 1000000 {
				if payloadLen != largePayload {
					readerErr <- fmt.Errorf("corrupted large frame len=%d want=%d", payloadLen, largePayload)
					return
				}
				largeReceived.Add(1)
			}
			drained += payloadLen + 8
			if drained >= 64<<10 {
				time.Sleep(time.Duration(drained/(16<<10)) * time.Millisecond)
				drained = 0
			}
		}
	}()

	var smallWG sync.WaitGroup
	for g := 0; g < 8; g++ {
		smallWG.Add(1)
		go func(worker int) {
			defer smallWG.Done()
			var seq uint32
			for stopTest.Err() == nil {
				seq++
				_, werr := srv.WriteOwnedContext(stopTest, makeOwnedFrame(uint32(worker*100000)+seq, smallPayload))
				if werr != nil {
					return
				}
			}
		}(g)
	}

	// Wait until small writers saturate the outbound buffer past the 1 MiB mark.
	satDeadline := time.Now().Add(5 * time.Second)
	for srv.Unwrap().OutboundBuffered()+largePayload+8 <= maxOut {
		if time.Now().After(satDeadline) {
			t.Fatal("small writers did not saturate outbound buffer past large-frame threshold")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Submit 3 large frames while small writers keep hammering the connection.
	// At ~16 MB/s drain with bounded SO_SNDBUF, draining 1 MiB takes ~64ms;
	// without FIFO fairness, small frames repeatedly refill the 1-2 MiB band
	// and starve the 1 MiB frames past this budget.
	for i := 0; i < 3; i++ {
		wctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		n, werr := srv.WriteOwnedContext(wctx, makeOwnedFrame(uint32(1000000+i), largePayload))
		cancel()
		if werr != nil {
			t.Fatalf("large frame %d starved/failed: %v (outboundBuffered=%d)", i, werr, srv.Unwrap().OutboundBuffered())
		}
		if n != largePayload+8 {
			t.Fatalf("large frame %d wrote %d bytes, want %d", i, n, largePayload+8)
		}
	}

	cancelTest()
	smallWG.Wait()
	drainDeadline := time.Now().Add(3 * time.Second)
	for largeReceived.Load() < 3 {
		if time.Now().After(drainDeadline) {
			t.Fatalf("peer received only %d/3 large frames before close", largeReceived.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	_ = srv.Close()
	_ = peer.Close()
	if rerr := <-readerErr; rerr != nil {
		t.Fatalf("peer reader error: %v", rerr)
	}
}

// TestConnWriteOwnedContextFIFOCancelAndDeadlinePromotion verifies that when
// multiple WriteOwnedContext callers are queued in FIFO order:
//   - a middle waiter's ctx cancellation wakes it immediately without disturbing the head;
//   - SetWriteDeadline wakes non-head waiters immediately via dlNotify;
//   - canceling the head promotes the next waiter immediately.
func TestConnWriteOwnedContextFIFOCancelAndDeadlinePromotion(t *testing.T) {
	const (
		maxOut       = 64 << 10
		fillPayload  = (8 << 10) - 8
		largePayload = (32 << 10) - 8
	)
	accepted := make(chan *blockio.Conn, 1)
	ev := &uio.Events{
		MaxOutboundBuffered: maxOut,
		Handler: &blockio.Handler{
			Accept: func(c *blockio.Conn) {
				accepted <- c
			},
		},
	}
	stopEv, err := startEvents(ev)
	if err != nil {
		t.Fatalf("startEvents: %v", err)
	}
	defer stopEv()

	ln, err := ev.Listen("tcp://127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	peer, err := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer peer.Close()
	shrinkPeerRecvBuf(peer)

	var srv *blockio.Conn
	select {
	case srv = <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for accepted blockio.Conn")
	}
	defer srv.Close()

	// Fill outbound until saturated (> 32 KiB buffered so a 32 KiB frame must park).
	for seq := uint32(1); seq <= 8192; seq++ {
		wctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		_, werr := srv.WriteOwnedContext(wctx, makeOwnedFrame(seq, fillPayload))
		cancel()
		if errors.Is(werr, context.DeadlineExceeded) && srv.Unwrap().OutboundBuffered()+largePayload+8 > maxOut {
			break
		}
		if werr != nil && !errors.Is(werr, context.DeadlineExceeded) {
			t.Fatalf("unexpected fill error: %v", werr)
		}
	}
	if srv.Unwrap().OutboundBuffered()+largePayload+8 <= maxOut {
		t.Fatal("failed to saturate outbound buffer")
	}

	// Park w1 (head), then w2 (middle), then w3 (tail).
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	err1 := make(chan error, 1)
	go func() {
		_, werr := srv.WriteOwnedContext(ctx1, makeOwnedFrame(1001, largePayload))
		err1 <- werr
	}()
	time.Sleep(25 * time.Millisecond)

	ctx2, cancel2 := context.WithCancel(context.Background())
	err2 := make(chan error, 1)
	go func() {
		_, werr := srv.WriteOwnedContext(ctx2, makeOwnedFrame(1002, fillPayload))
		err2 <- werr
	}()
	time.Sleep(15 * time.Millisecond)

	err3 := make(chan error, 1)
	go func() {
		_, werr := srv.WriteOwnedContext(context.Background(), makeOwnedFrame(1003, fillPayload))
		err3 <- werr
	}()
	time.Sleep(15 * time.Millisecond)

	// 1. Canceling middle waiter w2 wakes w2 promptly with context.Canceled.
	cancel2()
	select {
	case werr := <-err2:
		if !errors.Is(werr, context.Canceled) {
			t.Fatalf("w2 err = %v, want context.Canceled", werr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("middle waiter w2 did not wake on cancel")
	}

	// 2. Setting an already-expired write deadline wakes non-head waiter w3 (and w1) immediately.
	if err := srv.SetWriteDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatalf("SetWriteDeadline: %v", err)
	}
	select {
	case werr := <-err3:
		if !errors.Is(werr, os.ErrDeadlineExceeded) {
			t.Fatalf("non-head waiter w3 err = %v, want os.ErrDeadlineExceeded", werr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("non-head waiter w3 did not wake on SetWriteDeadline")
	}
	select {
	case werr := <-err1:
		if !errors.Is(werr, os.ErrDeadlineExceeded) {
			t.Fatalf("head waiter w1 err = %v, want os.ErrDeadlineExceeded", werr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("head waiter w1 did not wake on SetWriteDeadline")
	}

	// 3. Clear deadline, park a new head w4 (large) + follower w5 (small), drain peer,
	//    cancel head w4 -> w5 must be promoted and succeed immediately.
	if err := srv.SetWriteDeadline(time.Time{}); err != nil {
		t.Fatalf("clear SetWriteDeadline: %v", err)
	}
	ctx4, cancel4 := context.WithCancel(context.Background())
	err4 := make(chan error, 1)
	go func() {
		_, werr := srv.WriteOwnedContext(ctx4, makeOwnedFrame(1004, largePayload))
		err4 <- werr
	}()
	time.Sleep(25 * time.Millisecond)

	err5 := make(chan error, 1)
	go func() {
		wctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, werr := srv.WriteOwnedContext(wctx, makeOwnedFrame(1005, fillPayload))
		err5 <- werr
	}()
	time.Sleep(20 * time.Millisecond)

	// Start draining peer and cancel head w4 so w5 is promoted and completes.
	go func() {
		for {
			if _, _, rerr := readFrame(peer); rerr != nil {
				return
			}
		}
	}()
	cancel4()
	select {
	case <-err4:
	case <-time.After(2 * time.Second):
		t.Fatal("head waiter w4 did not exit after cancel")
	}
	select {
	case werr := <-err5:
		if werr != nil {
			t.Fatalf("promoted waiter w5 err = %v, want nil", werr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("promoted waiter w5 did not complete")
	}
}

// TestWriterWriteOwnedContextNotLostOnCommitTurnWriteZero reproduces the narrow
// lost-wakeup race where an off-turn Writer.WriteOwnedContext hits
// ErrOutboundOverflow solely because a turn holds writeBorrowFlag
// (borrowHeadroom) and then releases it via CommitTurnWrite(0) without writing
// any bytes.
func TestWriterWriteOwnedContextNotLostOnCommitTurnWriteZero(t *testing.T) {
	const (
		maxOut    = 128 << 10
		frameSize = maxOut - 1024 // <= maxOut, but frameSize + borrowHeadroom > maxOut
	)
	type turnBorrower interface {
		BorrowTurnWrite(minCap int) (*bytebuf.Buffer, bool)
		CommitTurnWrite(n int)
	}
	borrowed := make(chan struct{})
	releaseBorrow := make(chan struct{})
	borrowUnsupported := make(chan struct{})
	writerCh := make(chan *blockio.Writer, 1)

	ev := &uio.Events{
		MaxOutboundBuffered: maxOut,
		Handler: uio.FuncHandler{
			Open: func(c uio.Conn) {
				w, err := blockio.NewWriter(c)
				if err != nil {
					t.Errorf("NewWriter failed: %v", err)
					return
				}
				c.SetUserdata(w)
				writerCh <- w
			},
			Read: func(c uio.Conn) error {
				var b [1]byte
				_, _ = c.Read(b[:])
				tb, ok := c.(turnBorrower)
				if !ok {
					close(borrowUnsupported)
					return nil
				}
				if _, ok := tb.BorrowTurnWrite(16); !ok {
					close(borrowUnsupported)
					return nil
				}
				close(borrowed)
				<-releaseBorrow
				tb.CommitTurnWrite(0)
				return nil
			},
			Close: func(c uio.Conn, err error) {
				if w, ok := c.Userdata().(*blockio.Writer); ok && w != nil {
					w.Release(err)
				}
			},
		},
	}
	stopEv, err := startEvents(ev)
	if err != nil {
		t.Fatal(err)
	}
	defer stopEv()

	ln, err := ev.Listen("tcp://127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	peer, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()

	go func() { _, _ = io.Copy(io.Discard, peer) }()

	var w *blockio.Writer
	select {
	case w = <-writerCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for server Writer")
	}

	if _, err := peer.Write([]byte{'x'}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-borrowUnsupported:
		t.Skip("BorrowTurnWrite unsupported on this backend (e.g. stdio)")
	case <-borrowed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for BorrowTurnWrite")
	}

	writeDone := make(chan error, 1)
	go func() {
		wctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
		defer cancel()
		buf := uio.AcquireBuffer(frameSize)
		_, _ = buf.Write(make([]byte, frameSize))
		_, werr := w.WriteOwnedContext(wctx, buf)
		writeDone <- werr
	}()

	time.Sleep(40 * time.Millisecond)
	close(releaseBorrow)

	select {
	case werr := <-writeDone:
		if werr != nil {
			t.Fatalf("WriteOwnedContext lost wakeup after CommitTurnWrite(0): %v", werr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WriteOwnedContext hung after CommitTurnWrite(0)")
	}
}
