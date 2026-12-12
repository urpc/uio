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

package usocks

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

// TestUDPRelayClosesRejectedForeignPeersAndFailsListenFast reproduces H16 and M12:
//  1. H16: packets sent from unwhitelisted/foreign UDP peers to an active
//     association's relay port must close their transient uio child peer Conn
//     instead of leaking *fdConn entries unboundedly in r.ev.
//  2. M12: a permanent r.ev.Listen failure must fail promptly rather than
//     busy-sleeping for 5 seconds on the caller's turn.
func TestUDPRelayClosesRejectedForeignPeersAndFailsListenFast(t *testing.T) {
	target := udpEchoTarget(t)
	srv := NewServer(Options{})
	started := make(chan struct{})
	srv.Events().Hooks = nil
	lnDone := make(chan error, 1)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	socksAddr := ln.Addr().String()
	_ = ln.Close()

	go func() {
		lnDone <- srv.Serve("tcp://" + socksAddr)
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		<-lnDone
	})
	// Wait until TCP port accepts.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if c, derr := net.Dial("tcp", socksAddr); derr == nil {
			_ = c.Close()
			close(started)
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	<-started

	ctrl, bnd := socksUDPAssociate(t, socksAddr)
	defer ctrl.Close()

	// Pin the association to cli first so subsequent random ports on 127.0.0.1
	// hit the foreign/unwhitelisted reply rejection branch.
	cli, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	framed := appendUDPHeader(nil, target.Addr().String(), target.Port(), []byte("pin"))
	if _, err := cli.WriteToUDP(framed, net.UDPAddrFromAddrPort(bnd)); err != nil {
		t.Fatal(err)
	}
	_ = cli.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 1024)
	if _, _, err := cli.ReadFromUDP(buf); err != nil {
		t.Fatalf("initial UDP echo failed: %v", err)
	}

	// Send unsolicited packets from 40 distinct foreign UDP ports.
	const attackers = 40
	for range attackers {
		spoofer, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = spoofer.WriteToUDP([]byte("forged-reply-payload"), net.UDPAddrFromAddrPort(bnd))
		_ = spoofer.Close()
	}

	// Send one legitimate round-trip on cli after the 40 spoofer writes return:
	// because all datagrams share the single relay socket receive FIFO, receiving
	// this echo guarantees all 40 preceding spoofer packets have already been
	// dequeued and rejected by OnRead before we check settled connection stats.
	postFramed := appendUDPHeader(nil, target.Addr().String(), target.Port(), []byte("after-spoof"))
	if _, err := cli.WriteToUDP(postFramed, net.UDPAddrFromAddrPort(bnd)); err != nil {
		t.Fatal(err)
	}
	_ = cli.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := cli.ReadFromUDP(buf); err != nil {
		t.Fatalf("post-spoof UDP echo failed: %v", err)
	}

	// Wait for settlePeers() to finish closing all rejected transient peers.
	settleDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(settleDeadline) {
		if srv.relay.ev.Stats().ActiveConnections <= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	st := srv.relay.ev.Stats()
	if st.TotalConnections <= 2 {
		t.Fatalf("expected rejected foreign packets to open transient peers, got TotalConnections=%d", st.TotalConnections)
	}
	if st.ActiveConnections > 2 {
		t.Fatalf("leaked %d active UDP child connections after %d rejected foreign packets (want <= 2)", st.ActiveConnections, attackers)
	}

	// M12: when r.ev is already closed (while r.closed is still false), r.listen()
	// must fail immediately rather than sleeping 5 seconds in a retry loop.
	relay := newUDPRelay(Options{})
	relay.mu.Lock()
	relay.startLocked()
	relay.mu.Unlock()
	// Give r.ev a moment to start, then close r.ev directly to force Listen error.
	time.Sleep(10 * time.Millisecond)
	_ = relay.ev.Close(nil)
	_ = relay.ev.Wait()

	t0 := time.Now()
	_, lerr := relay.listen()
	elapsed := time.Since(t0)
	relay.close()
	if lerr == nil {
		t.Fatal("expected listen on closed relay Events to fail")
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("udpRelay.listen() busy-slept for %v on permanent Listen error, want < 500ms", elapsed)
	}
}

// TestUDPRelayMalformedPacketBeforeFirstClientDatagramDoesNotHijackPort verifies
// that stray or spoofed non-SOCKS5 UDP datagrams arriving from the client's IP
// before the legitimate client sends its first SOCKS5 UDP packet neither hijack
// a.clientAddr nor leak transient UDP peer connections.
func TestUDPRelayMalformedPacketBeforeFirstClientDatagramDoesNotHijackPort(t *testing.T) {
	target := udpEchoTarget(t)
	srv := NewServer(Options{})
	lnDone := make(chan error, 1)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	socksAddr := ln.Addr().String()
	_ = ln.Close()

	go func() {
		lnDone <- srv.Serve("tcp://" + socksAddr)
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		<-lnDone
	})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if c, derr := net.Dial("tcp", socksAddr); derr == nil {
			_ = c.Close()
			break
		}
		time.Sleep(2 * time.Millisecond)
	}

	ctrl, bnd := socksUDPAssociate(t, socksAddr)
	defer ctrl.Close()

	// Fire 20 non-SOCKS5 datagrams from random ports on 127.0.0.1 BEFORE the
	// legitimate client transmits anything.
	for range 20 {
		stray, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = stray.WriteToUDP([]byte("stray-kcp-or-chaos-packet"), net.UDPAddrFromAddrPort(bnd))
		_ = stray.Close()
	}

	// Now the legitimate client sends its first valid SOCKS5 UDP datagram.
	cli, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	framed := appendUDPHeader(nil, target.Addr().String(), target.Port(), []byte("legitimate-echo"))
	if _, err := cli.WriteToUDP(framed, net.UDPAddrFromAddrPort(bnd)); err != nil {
		t.Fatal(err)
	}
	_ = cli.SetReadDeadline(time.Now().Add(1 * time.Second))
	buf := make([]byte, 256)
	n, _, err := cli.ReadFromUDP(buf)
	if err != nil {
		t.Fatalf("legitimate client blocked by pre-pin stray packet: %v", err)
	}
	_, _, _, got, ok, perr := parseUDPHeader(buf[:n])
	if perr != nil || !ok || string(got) != "legitimate-echo" {
		t.Fatalf("got=%q ok=%v err=%v, want legitimate-echo", got, ok, perr)
	}

	settleDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(settleDeadline) {
		if srv.relay.ev.Stats().ActiveConnections <= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	st := srv.relay.ev.Stats()
	if st.TotalConnections <= 2 {
		t.Fatalf("expected pre-pin stray packets to reach relay, got TotalConnections=%d", st.TotalConnections)
	}
	if st.ActiveConnections > 2 {
		t.Fatalf("leaked %d active UDP child connections after pre-pin stray packets (want <= 2)", st.ActiveConnections)
	}
}

// TestUDPAssociateDoesNotCollideWithBoundIPv4Sockets verifies that concurrent
// UDP ASSOCIATE relay allocations never select an ephemeral port already bound
// by a specific IPv4 UDP socket (127.0.0.1:P), which on BSD/Darwin would shadow
// a dual-stack [::]:P relay socket and silently swallow IPv4 client datagrams.
func TestUDPAssociateDoesNotCollideWithBoundIPv4Sockets(t *testing.T) {
	target := udpEchoTarget(t)
	var held []*net.UDPConn
	occupied := make(map[int]bool, 128)
	for range 128 {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
		occupied[c.LocalAddr().(*net.UDPAddr).Port] = true
	}
	t.Cleanup(func() {
		for _, c := range held {
			_ = c.Close()
		}
	})

	socks := startSocksOpts(t, Options{
		HandshakeTimeout: 5 * time.Second,
		UDPIdleTimeout:   5 * time.Second,
	})

	const workers = 4
	const iters = 60
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, 512)
			for range iters {
				ctrl, err := net.Dial("tcp", socks)
				if err != nil {
					errCh <- err
					return
				}
				_ = ctrl.SetDeadline(time.Now().Add(5 * time.Second))
				if _, err := ctrl.Write([]byte{Version5, 1, MethodNoAuth}); err != nil {
					_ = ctrl.Close()
					errCh <- err
					return
				}
				var m [2]byte
				if _, err := io.ReadFull(ctrl, m[:]); err != nil {
					_ = ctrl.Close()
					errCh <- err
					return
				}
				if _, err := ctrl.Write([]byte{Version5, CmdUDPAssociate, 0, AtypIPv4, 0, 0, 0, 0, 0, 0}); err != nil {
					_ = ctrl.Close()
					errCh <- err
					return
				}
				var rep [10]byte
				if _, err := io.ReadFull(ctrl, rep[:]); err != nil {
					_ = ctrl.Close()
					errCh <- err
					return
				}
				bndPort := int(binary.BigEndian.Uint16(rep[8:10]))
				if occupied[bndPort] {
					_ = ctrl.Close()
					errCh <- fmt.Errorf("relay bound port %d collided with existing udp4 127.0.0.1:%d socket", bndPort, bndPort)
					return
				}
				bnd := &net.UDPAddr{
					IP:   net.IPv4(rep[4], rep[5], rep[6], rep[7]),
					Port: bndPort,
				}
				cli, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
				if err != nil {
					_ = ctrl.Close()
					errCh <- err
					return
				}
				payload := []byte("dual-stack-no-shadow")
				framed := appendUDPHeader(nil, target.Addr().String(), target.Port(), payload)
				if _, err := cli.WriteToUDP(framed, bnd); err != nil {
					_ = cli.Close()
					_ = ctrl.Close()
					errCh <- err
					return
				}
				_ = cli.SetReadDeadline(time.Now().Add(1 * time.Second))
				n, _, rerr := cli.ReadFromUDP(buf)
				_ = cli.Close()
				_ = ctrl.Close()
				if rerr != nil {
					errCh <- fmt.Errorf("bnd=%v target=%v: %w", bnd, target, rerr)
					return
				}
				_, _, _, got, ok, perr := parseUDPHeader(buf[:n])
				if perr != nil || !ok || !bytes.Equal(got, payload) {
					errCh <- errors.New("corrupt udp echo")
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("UDP ASSOCIATE port collision check failed: %v", err)
	}
}
