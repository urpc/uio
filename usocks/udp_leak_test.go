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
	"net"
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

	// Wait briefly for UDP turns to process and settle peer closes.
	settleDeadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(settleDeadline) {
		if srv.relay.ev.Stats().ActiveConnections <= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if active := srv.relay.ev.Stats().ActiveConnections; active > 2 {
		t.Fatalf("leaked %d active UDP child connections after %d rejected foreign packets (want <= 2)", active, attackers)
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
