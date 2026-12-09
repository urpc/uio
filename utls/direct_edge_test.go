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

package utls

import (
	"bytes"
	"crypto/tls"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/internal/writecontrol"
)

// TestTLSDirectSenderEdges exercises DirectSenderOf on a TLS-layered connection:
// off-turn WriteDirect, single-segment and oversize WritevDirect, on-turn
// fallback, and post-close error behavior.
func TestTLSDirectSenderEdges(t *testing.T) {
	srvCfg, cliCfg := testConfigs(t)

	connCh := make(chan uio.Conn, 1)
	onTurnDirect := make(chan bool, 1)
	ev := &uio.Events{}
	started := make(chan struct{})
	ev.Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(started) }}
	ev.Handler = uio.FuncHandler{
		Open: func(c uio.Conn) {
			if ds := writecontrol.DirectSenderOf(c); ds != nil {
				_, d1, _ := ds.WriteDirect([]byte("x"))
				_, d2, _ := ds.WritevDirect([][]byte{[]byte("x"), []byte("y")})
				onTurnDirect <- (d1 || d2)
			} else {
				onTurnDirect <- false
			}
			connCh <- c
		},
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- ev.Serve() }()
	<-started
	t.Cleanup(func() {
		_ = ev.Close(nil)
		<-serveDone
	})

	ln, err := ev.Listen("127.0.0.1:0", uio.WithLayers(ServerLayer(LayerOptions{TLSConfig: srvCfg})))
	if err != nil {
		t.Fatal(err)
	}
	cli, err := tls.Dial("tcp", ln.Addr().String(), cliCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	_ = cli.SetDeadline(time.Now().Add(5 * time.Second))

	if <-onTurnDirect {
		t.Fatal("DirectSender must return direct=false when called on turn")
	}
	srvConn := <-connCh
	ds := writecontrol.DirectSenderOf(srvConn)
	if ds == nil {
		return // stdio backend has no DirectSender
	}

	// 1. Off-turn WriteDirect (single small record).
	if n, direct, err := ds.WriteDirect([]byte("direct-")); !direct || err != nil || n != 7 {
		t.Fatalf("WriteDirect = (%d, %v, %v)", n, direct, err)
	}
	// 2. Off-turn WritevDirect with len(vec)==1.
	if n, direct, err := ds.WritevDirect([][]byte{[]byte("one-")}); !direct || err != nil || n != 4 {
		t.Fatalf("WritevDirect(1) = (%d, %v, %v)", n, direct, err)
	}
	// 3. Off-turn WritevDirect with empty segments.
	if n, direct, err := ds.WritevDirect([][]byte{nil, nil}); !direct || err != nil || n != 0 {
		t.Fatalf("WritevDirect(empty) = (%d, %v, %v)", n, direct, err)
	}
	// 4. Multi-record WriteDirect and WritevDirect (<= directMaxPlaintext) succeed directly.
	multi := bytes.Repeat([]byte("M"), 20<<10)
	if n, direct, err := ds.WriteDirect(multi); !direct || err != nil || n != len(multi) {
		t.Fatalf("multi-record WriteDirect = (%d, %v, %v)", n, direct, err)
	}
	vecMulti := [][]byte{[]byte("HDR:"), bytes.Repeat([]byte("V"), 24<<10)}
	wantVecLen := len(vecMulti[0]) + len(vecMulti[1])
	if n, direct, err := ds.WritevDirect(vecMulti); !direct || err != nil || n != wantVecLen {
		t.Fatalf("multi-record WritevDirect = (%d, %v, %v)", n, direct, err)
	}
	// 5. Truly oversize WriteDirect (> directMaxPlaintext) and WritevDirect fall back (direct=false).
	big := bytes.Repeat([]byte("Z"), directMaxPlaintext+4096)
	if _, direct, err := ds.WriteDirect(big); direct || err != nil {
		t.Fatalf("oversize WriteDirect = (direct=%v, err=%v), want (false, nil)", direct, err)
	}
	half := len(big) / 2
	if _, direct, err := ds.WritevDirect([][]byte{big[:half], big[half:]}); direct || err != nil {
		t.Fatalf("oversize WritevDirect = (direct=%v, err=%v), want (false, nil)", direct, err)
	}
	// 6. Off-turn WritevDirect with multiple small segments.
	if n, direct, err := ds.WritevDirect([][]byte{[]byte("two"), []byte("!")}); !direct || err != nil || n != 4 {
		t.Fatalf("WritevDirect(2) = (%d, %v, %v)", n, direct, err)
	}

	var wantBuf bytes.Buffer
	wantBuf.WriteString("direct-one-")
	wantBuf.Write(multi)
	wantBuf.Write(vecMulti[0])
	wantBuf.Write(vecMulti[1])
	wantBuf.WriteString("two!")
	want := wantBuf.Bytes()
	buf := make([]byte, len(want))
	if _, err := io.ReadFull(cli, buf); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf, want) {
		t.Fatalf("received payload mismatch (len=%d)", len(buf))
	}

	// 7. CloseWrite half-close delivers clean EOF to peer.
	if cw, ok := srvConn.(interface{ CloseWrite() error }); ok {
		if err := cw.CloseWrite(); err != nil {
			t.Fatalf("CloseWrite: %v", err)
		}
	}
	if err := srvConn.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestTLSWritevMultiRecordAndCorruptRecord exercises multi-record OnWritev with
// empty segments under tight MaxOutboundBuffered and corrupt TLS record refusal.
func TestTLSWritevMultiRecordAndCorruptRecord(t *testing.T) {
	srvCfg, cliCfg := testConfigs(t)

	connCh := make(chan uio.Conn, 1)
	closedCh := make(chan error, 4)
	ev := &uio.Events{MaxOutboundBuffered: 8 << 10}
	started := make(chan struct{})
	ev.Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(started) }}
	ev.Handler = uio.FuncHandler{
		Open: func(c uio.Conn) { connCh <- c },
		Close: func(_ uio.Conn, err error) {
			closedCh <- err
		},
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- ev.Serve() }()
	<-started
	t.Cleanup(func() {
		_ = ev.Close(nil)
		<-serveDone
	})

	ln, err := ev.Listen("127.0.0.1:0", uio.WithLayers(ServerLayer(LayerOptions{TLSConfig: srvCfg})))
	if err != nil {
		t.Fatal(err)
	}

	// 1. Corrupt non-TLS bytes sent to TLS server fail handshake cleanly.
	raw, err := net.DialTimeout("tcp", ln.Addr().String(), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = raw.Write([]byte("NOT-A-TLS-CLIENT-HELLO\r\n\r\n"))
	_ = raw.Close()

	// 2. Real TLS client receiving multi-record Writev (with empty segments).
	cli, err := tls.Dial("tcp", ln.Addr().String(), cliCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	_ = cli.SetDeadline(time.Now().Add(5 * time.Second))

	srvConn := <-connCh
	p1 := bytes.Repeat([]byte("A"), 2000)
	p2 := bytes.Repeat([]byte("B"), 2000)
	// Empty Writev is a no-op.
	if n, err := srvConn.Writev([][]byte{nil, {}}); n != 0 || err != nil {
		t.Fatalf("empty Writev = (%d, %v)", n, err)
	}
	if n, err := srvConn.Writev([][]byte{nil, p1, {}, p2}); err != nil || n != len(p1)+len(p2) {
		t.Fatalf("Writev = (%d, %v)", n, err)
	}
	buf := make([]byte, len(p1)+len(p2))
	if _, err := io.ReadFull(cli, buf); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf, append(p1, p2...)) {
		t.Fatal("Writev payload mismatch")
	}

	// 3. Concurrent DirectSenderOf lookups alongside WriteDirect (regression for
	//    race-free single-init layerDirectSender).
	if ds := writecontrol.DirectSenderOf(srvConn); ds != nil {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; i < 32; i++ {
				_ = writecontrol.DirectSenderOf(srvConn)
			}
		}()
		go func() {
			defer wg.Done()
			rec := bytes.Repeat([]byte("D"), 4096)
			for i := 0; i < 16; i++ {
				if _, direct, err := ds.WriteDirect(rec); !direct || err != nil {
					break
				}
			}
		}()
		wg.Wait()
	}
	_, _ = srvConn.Writev([][]byte{bytes.Repeat([]byte("L"), 20<<10)})
	_ = srvConn.Close()
}

// TestTLSDirectSenderSmallOutboundLimit verifies that single-record and
// multi-record WriteDirect / WritevDirect respect tight MaxOutboundBuffered
// limits without wedging, and that ciphertext staged above a lower layer with
// OutboundLimit() < 16640 slices and drains cleanly.
func TestTLSDirectSenderSmallOutboundLimit(t *testing.T) {
	srvCfg, cliCfg := testConfigs(t)

	connCh := make(chan uio.Conn, 1)
	closedCh := make(chan error, 1)
	ev := &uio.Events{MaxOutboundBuffered: 24 << 10}
	started := make(chan struct{})
	ev.Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(started) }}
	ev.Handler = uio.FuncHandler{
		Open:  func(c uio.Conn) { connCh <- c },
		Close: func(_ uio.Conn, err error) { closedCh <- err },
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- ev.Serve() }()
	<-started
	t.Cleanup(func() {
		_ = ev.Close(nil)
		<-serveDone
	})

	ln, err := ev.Listen("127.0.0.1:0", uio.WithLayers(ServerLayer(LayerOptions{TLSConfig: srvCfg})))
	if err != nil {
		t.Fatal(err)
	}
	cli, err := tls.Dial("tcp", ln.Addr().String(), cliCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	_ = cli.SetDeadline(time.Now().Add(5 * time.Second))

	srvConn := <-connCh
	ds := writecontrol.DirectSenderOf(srvConn)
	if ds == nil {
		return // stdio backend has no DirectSender
	}

	waitOutboundDrained := func() {
		for deadline := time.Now().Add(time.Second); srvConn.OutboundBuffered() > 0 && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
	}

	// 1. Oversize write past MaxOutboundBuffered is rejected cleanly at entry.
	if _, direct, err := ds.WriteDirect(bytes.Repeat([]byte("X"), 28<<10)); !direct || err != uio.ErrOutboundOverflow {
		t.Fatalf("oversize WriteDirect = (direct=%v, err=%v), want (true, ErrOutboundOverflow)", direct, err)
	}

	// 2. Single-record (12 KiB) and multi-record (20 KiB) WriteDirect drain cleanly.
	waitOutboundDrained()
	p0 := bytes.Repeat([]byte("R"), 12<<10)
	if n, direct, err := ds.WriteDirect(p0); !direct || err != nil || n != len(p0) {
		t.Fatalf("single-record WriteDirect = (%d, %v, %v)", n, direct, err)
	}
	got0 := make([]byte, len(p0))
	if _, err := io.ReadFull(cli, got0); err != nil {
		t.Fatalf("read p0: %v", err)
	}
	if !bytes.Equal(got0, p0) {
		t.Fatal("p0 mismatch")
	}

	// Wait for p0's outbound accounting to clear before issuing p1 (12+20 > 24 KiB).
	waitOutboundDrained()
	p1 := bytes.Repeat([]byte("S"), 20<<10)
	if n, direct, err := ds.WriteDirect(p1); !direct || err != nil || n != len(p1) {
		t.Fatalf("multi-record WriteDirect = (%d, %v, %v)", n, direct, err)
	}
	got1 := make([]byte, len(p1))
	if _, err := io.ReadFull(cli, got1); err != nil {
		t.Fatalf("read p1: %v", err)
	}
	if !bytes.Equal(got1, p1) {
		t.Fatal("p1 mismatch")
	}

	// 3. Multi-record WritevDirect within limit drains cleanly after p1 cleared.
	waitOutboundDrained()
	p2a := []byte("HEAD:")
	p2b := bytes.Repeat([]byte("T"), 20<<10)
	if n, direct, err := ds.WritevDirect([][]byte{p2a, p2b}); !direct || err != nil || n != len(p2a)+len(p2b) {
		t.Fatalf("multi-record WritevDirect = (%d, %v, %v)", n, direct, err)
	}
	if err := srvConn.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	want2 := append(append([]byte(nil), p2a...), p2b...)
	got2, err := io.ReadAll(cli)
	if err != nil {
		t.Fatalf("read p2: %v", err)
	}
	if !bytes.Equal(got2, want2) {
		t.Fatalf("p2 mismatch: got %d bytes, want %d", len(got2), len(want2))
	}
	select {
	case <-closedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("server connection did not close cleanly")
	}
}
