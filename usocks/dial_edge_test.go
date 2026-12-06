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

package usocks_test

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/urpc/uio/usocks"
)

func serveOneSOCKSUpstream(t *testing.T, fn func(net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		fn(c)
	}()
	return ln.Addr().String()
}

// TestDialSOCKS5ProtocolAndValidationEdges exercises DialSOCKS5 client
// handshake branches: IPv6 and domain targets/bound replies, method mismatches,
// credential/target validation, and malformed upstream replies.
func TestDialSOCKS5ProtocolAndValidationEdges(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Dial error (unreachable port).
	lnClosed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadAddr := lnClosed.Addr().String()
	_ = lnClosed.Close()
	if _, err := usocks.DialSOCKS5(ctx, deadAddr, "127.0.0.1:80", nil); err == nil {
		t.Fatal("expected dial error on closed listener")
	}

	// 2. IPv6 target + IPv6 bound address reply.
	addrIPv6 := serveOneSOCKSUpstream(t, func(c net.Conn) {
		var buf [64]byte
		_, _ = io.ReadFull(c, buf[:3])
		_, _ = c.Write([]byte{usocks.Version5, usocks.MethodNoAuth})
		_, _ = io.ReadFull(c, buf[:4+16+2]) // VER CMD RSV ATYP(IPv6) IP(16) PORT(2)
		reply := append([]byte{usocks.Version5, usocks.RepSuccess, 0, usocks.AtypIPv6}, make([]byte, 18)...)
		_, _ = c.Write(reply)
		_, _ = c.Write([]byte("ok6"))
	})
	c6, err := usocks.DialSOCKS5(ctx, addrIPv6, "[::1]:8080", nil)
	if err != nil {
		t.Fatalf("IPv6 DialSOCKS5: %v", err)
	}
	got, _ := io.ReadAll(c6)
	_ = c6.Close()
	if string(got) != "ok6" {
		t.Fatalf("IPv6 tunnel = %q, want ok6", got)
	}

	// 3. Domain target + domain bound address reply.
	addrDomain := serveOneSOCKSUpstream(t, func(c net.Conn) {
		var buf [64]byte
		_, _ = io.ReadFull(c, buf[:3])
		_, _ = c.Write([]byte{usocks.Version5, usocks.MethodNoAuth})
		_, _ = io.ReadFull(c, buf[:4+1+len("example.com")+2])
		reply := append([]byte{usocks.Version5, usocks.RepSuccess, 0, usocks.AtypDomain, 4}, []byte("host\x00\x50")...)
		_, _ = c.Write(reply)
		_, _ = c.Write([]byte("okd"))
	})
	cd, err := usocks.DialSOCKS5(ctx, addrDomain, "example.com:443", nil)
	if err != nil {
		t.Fatalf("Domain DialSOCKS5: %v", err)
	}
	got, _ = io.ReadAll(cd)
	_ = cd.Close()
	if string(got) != "okd" {
		t.Fatalf("Domain tunnel = %q, want okd", got)
	}

	// 4. Error branches from upstream method/auth/CONNECT/reply validation.
	errCases := []struct {
		name     string
		target   string
		auth     *usocks.SOCKS5Auth
		upstream func(net.Conn)
	}{
		{
			name:   "bad-method-version",
			target: "127.0.0.1:80",
			upstream: func(c net.Conn) {
				var b [3]byte
				_, _ = io.ReadFull(c, b[:])
				_, _ = c.Write([]byte{0x04, usocks.MethodNoAuth})
			},
		},
		{
			name:   "no-acceptable-method",
			target: "127.0.0.1:80",
			upstream: func(c net.Conn) {
				var b [3]byte
				_, _ = io.ReadFull(c, b[:])
				_, _ = c.Write([]byte{usocks.Version5, usocks.MethodNoAcceptable})
			},
		},
		{
			name:   "unsupported-method",
			target: "127.0.0.1:80",
			upstream: func(c net.Conn) {
				var b [3]byte
				_, _ = io.ReadFull(c, b[:])
				_, _ = c.Write([]byte{usocks.Version5, 0x99})
			},
		},
		{
			name:   "upstream-demands-auth-when-nil",
			target: "127.0.0.1:80",
			upstream: func(c net.Conn) {
				var b [3]byte
				_, _ = io.ReadFull(c, b[:])
				_, _ = c.Write([]byte{usocks.Version5, usocks.MethodUserPass})
			},
		},
		{
			name:   "credential-too-long",
			target: "127.0.0.1:80",
			auth:   &usocks.SOCKS5Auth{Username: strings.Repeat("u", 256), Password: "p"},
			upstream: func(c net.Conn) {
				var b [3]byte
				_, _ = io.ReadFull(c, b[:])
				_, _ = c.Write([]byte{usocks.Version5, usocks.MethodUserPass})
			},
		},
		{
			name:   "auth-eof",
			target: "127.0.0.1:80",
			auth:   &usocks.SOCKS5Auth{Username: "u", Password: "p"},
			upstream: func(c net.Conn) {
				var b [16]byte
				_, _ = io.ReadFull(c, b[:3])
				_, _ = c.Write([]byte{usocks.Version5, usocks.MethodUserPass})
				_, _ = io.ReadFull(c, b[:5])
			},
		},
		{
			name:   "bad-target-no-port",
			target: "not-host-port",
			upstream: func(c net.Conn) {
				var b [3]byte
				_, _ = io.ReadFull(c, b[:])
				_, _ = c.Write([]byte{usocks.Version5, usocks.MethodNoAuth})
			},
		},
		{
			name:   "bad-target-port-range",
			target: "127.0.0.1:70000",
			upstream: func(c net.Conn) {
				var b [3]byte
				_, _ = io.ReadFull(c, b[:])
				_, _ = c.Write([]byte{usocks.Version5, usocks.MethodNoAuth})
			},
		},
		{
			name:   "target-domain-too-long",
			target: strings.Repeat("a", 256) + ":80",
			upstream: func(c net.Conn) {
				var b [3]byte
				_, _ = io.ReadFull(c, b[:])
				_, _ = c.Write([]byte{usocks.Version5, usocks.MethodNoAuth})
			},
		},
		{
			name:   "reply-eof",
			target: "127.0.0.1:80",
			upstream: func(c net.Conn) {
				var b [16]byte
				_, _ = io.ReadFull(c, b[:3])
				_, _ = c.Write([]byte{usocks.Version5, usocks.MethodNoAuth})
				_, _ = io.ReadFull(c, b[:10])
			},
		},
		{
			name:   "reply-bad-version",
			target: "127.0.0.1:80",
			upstream: func(c net.Conn) {
				var b [16]byte
				_, _ = io.ReadFull(c, b[:3])
				_, _ = c.Write([]byte{usocks.Version5, usocks.MethodNoAuth})
				_, _ = io.ReadFull(c, b[:10])
				_, _ = c.Write([]byte{0x04, usocks.RepSuccess, 0, usocks.AtypIPv4})
			},
		},
		{
			name:   "reply-bad-atyp",
			target: "127.0.0.1:80",
			upstream: func(c net.Conn) {
				var b [16]byte
				_, _ = io.ReadFull(c, b[:3])
				_, _ = c.Write([]byte{usocks.Version5, usocks.MethodNoAuth})
				_, _ = io.ReadFull(c, b[:10])
				_, _ = c.Write([]byte{usocks.Version5, usocks.RepSuccess, 0, 0x99})
			},
		},
		{
			name:   "reply-domain-len-eof",
			target: "127.0.0.1:80",
			upstream: func(c net.Conn) {
				var b [16]byte
				_, _ = io.ReadFull(c, b[:3])
				_, _ = c.Write([]byte{usocks.Version5, usocks.MethodNoAuth})
				_, _ = io.ReadFull(c, b[:10])
				_, _ = c.Write([]byte{usocks.Version5, usocks.RepSuccess, 0, usocks.AtypDomain})
			},
		},
	}

	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			upAddr := serveOneSOCKSUpstream(t, tc.upstream)
			if conn, err := usocks.DialSOCKS5(ctx, upAddr, tc.target, tc.auth); err == nil {
				_ = conn.Close()
				t.Fatalf("%s: expected error, got nil", tc.name)
			}
		})
	}
}

// TestUDPAssociateMultipleMalformedAndShutdown exercises multiple UDP
// associations (second associate hits started relay), malformed UDP datagrams
// (truncated, non-zero FRAG, bad ATYP), and clean Shutdown/Wait teardown.
func TestUDPAssociateMultipleMalformedAndShutdown(t *testing.T) {
	srv := usocks.NewServer(usocks.Options{
		UDPIdleTimeout: 150 * time.Millisecond,
	})
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve() }()
	var (
		ln  net.Addr
		err error
	)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		l, lerr := srv.Listen("127.0.0.1:0")
		if lerr == nil {
			ln = l.Addr()
			t.Cleanup(func() { _ = l.Close() })
			err = nil
			break
		}
		err = lerr
		time.Sleep(time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}

	// Open two UDP associations to hit both initial startLocked and already-started path.
	openAssoc := func() (net.Conn, *net.UDPAddr) {
		c, err := net.DialTimeout("tcp", ln.String(), 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = c.Write([]byte{usocks.Version5, 1, usocks.MethodNoAuth})
		var sel [2]byte
		if _, err := io.ReadFull(c, sel[:]); err != nil {
			t.Fatal(err)
		}
		_, _ = c.Write([]byte{usocks.Version5, usocks.CmdUDPAssociate, 0, usocks.AtypIPv4, 0, 0, 0, 0, 0, 0})
		var rep [10]byte
		if _, err := io.ReadFull(c, rep[:]); err != nil {
			t.Fatal(err)
		}
		if rep[1] != usocks.RepSuccess {
			t.Fatalf("UDP associate rep = %d", rep[1])
		}
		port := int(rep[8])<<8 | int(rep[9])
		return c, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}
	}

	c1, relay1 := openAssoc()
	c2, _ := openAssoc()
	defer c1.Close()
	defer c2.Close()

	// Send malformed SOCKS5 UDP packets (too short, non-zero FRAG, bad ATYP, truncated domain).
	uc, err := net.DialUDP("udp4", nil, relay1)
	if err != nil {
		t.Fatal(err)
	}
	defer uc.Close()
	for _, bad := range [][]byte{
		{0, 0},                                      // truncated header
		{0, 0, 1, usocks.AtypIPv4, 127, 0, 0, 1, 0, 80}, // non-zero FRAG
		{0, 0, 0, 0x99, 1, 2, 3, 4, 0, 80},          // unknown ATYP
		{0, 0, 0, usocks.AtypDomain, 20, 'a', 'b'},  // truncated domain
	} {
		_, _ = uc.Write(bad)
	}

	// Wait briefly for sweep tick, then close server cleanly so udpRelay.wait() runs.
	time.Sleep(120 * time.Millisecond)
	_ = srv.Close()
	<-serveDone
	_ = srv.Wait()
}

type denyPolicy struct{}

func (denyPolicy) Allow(context.Context, *usocks.Request) error {
	return io.ErrClosedPipe
}

type denyLimiter struct{}

func (denyLimiter) Admit(context.Context, *usocks.Request) (func(), error) {
	return nil, io.ErrClosedPipe
}

// TestServerPolicyLimiterAndUnsupportedCmd exercises Policy/Limiter denials,
// unsupported BIND command, MaxUDPAssociations cap, and dial error reply codes.
func TestServerPolicyLimiterAndUnsupportedCmd(t *testing.T) {
	startSrv := func(opts usocks.Options) string {
		srv := usocks.NewServer(opts)
		done := make(chan error, 1)
		go func() { done <- srv.Serve() }()
		var (
			ln  net.Addr
			err error
		)
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			l, lerr := srv.Listen("127.0.0.1:0")
			if lerr == nil {
				ln = l.Addr()
				t.Cleanup(func() {
					_ = l.Close()
					_ = srv.Close()
					<-done
				})
				err = nil
				break
			}
			err = lerr
			time.Sleep(time.Millisecond)
		}
		if err != nil {
			t.Fatal(err)
		}
		return ln.String()
	}

	sendReq := func(addr string, req []byte) byte {
		c, err := net.DialTimeout("tcp", addr, 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = c.Write([]byte{usocks.Version5, 1, usocks.MethodNoAuth})
		var sel [2]byte
		if _, err := io.ReadFull(c, sel[:]); err != nil {
			t.Fatal(err)
		}
		_, _ = c.Write(req)
		var rep [10]byte
		if _, err := io.ReadFull(c, rep[:]); err != nil {
			t.Fatal(err)
		}
		return rep[1]
	}

	// 1. Policy denial -> RepNotAllowed.
	addrPolicy := startSrv(usocks.Options{Policy: denyPolicy{}})
	if rep := sendReq(addrPolicy, []byte{usocks.Version5, usocks.CmdConnect, 0, usocks.AtypIPv4, 127, 0, 0, 1, 0, 80}); rep != usocks.RepNotAllowed {
		t.Fatalf("Policy deny rep = %d, want %d", rep, usocks.RepNotAllowed)
	}

	// 2. Limiter denial -> RepNotAllowed.
	addrLimiter := startSrv(usocks.Options{Limiter: denyLimiter{}})
	if rep := sendReq(addrLimiter, []byte{usocks.Version5, usocks.CmdConnect, 0, usocks.AtypIPv4, 127, 0, 0, 1, 0, 80}); rep != usocks.RepNotAllowed {
		t.Fatalf("Limiter deny rep = %d, want %d", rep, usocks.RepNotAllowed)
	}

	// 3. Unsupported CmdBind (0x02) -> RepCommandNotSupported, and MaxUDPAssociations cap.
	addrCap := startSrv(usocks.Options{MaxUDPAssociations: 1})
	if rep := sendReq(addrCap, []byte{usocks.Version5, 0x02, 0, usocks.AtypIPv4, 127, 0, 0, 1, 0, 80}); rep != usocks.RepCommandNotSupported {
		t.Fatalf("CmdBind rep = %d, want %d", rep, usocks.RepCommandNotSupported)
	}
	// Hold 1 UDP association open, then try a 2nd which must be rejected.
	c1, err := net.DialTimeout("tcp", addrCap, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	_ = c1.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = c1.Write([]byte{usocks.Version5, 1, usocks.MethodNoAuth})
	var sel [2]byte
	_, _ = io.ReadFull(c1, sel[:])
	_, _ = c1.Write([]byte{usocks.Version5, usocks.CmdUDPAssociate, 0, usocks.AtypIPv4, 0, 0, 0, 0, 0, 0})
	var rep1 [10]byte
	_, _ = io.ReadFull(c1, rep1[:])
	if rep1[1] != usocks.RepSuccess {
		t.Fatalf("first UDP associate = %d, want success", rep1[1])
	}
	if rep2 := sendReq(addrCap, []byte{usocks.Version5, usocks.CmdUDPAssociate, 0, usocks.AtypIPv4, 0, 0, 0, 0, 0, 0}); rep2 == usocks.RepSuccess {
		t.Fatal("second UDP associate past MaxUDPAssociations=1 succeeded")
	}

	// 4. MaxConcurrentDials=1: second concurrent CONNECT receives RepGeneralFailure.
	inDial := make(chan struct{})
	releaseDial := make(chan struct{})
	addrSem := startSrv(usocks.Options{
		MaxConcurrentDials: 1,
		Dial: func(ctx context.Context, target string) (net.Conn, error) {
			select {
			case <-inDial:
			default:
				close(inDial)
			}
			<-releaseDial
			return nil, io.EOF
		},
	})
	firstDone := make(chan byte, 1)
	go func() {
		firstDone <- sendReq(addrSem, []byte{usocks.Version5, usocks.CmdConnect, 0, usocks.AtypIPv4, 127, 0, 0, 1, 0, 80})
	}()
	select {
	case <-inDial:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first dial to enter")
	}
	if rep := sendReq(addrSem, []byte{usocks.Version5, usocks.CmdConnect, 0, usocks.AtypIPv4, 127, 0, 0, 1, 0, 80}); rep != usocks.RepGeneralFailure {
		t.Fatalf("dialSem-full rep = %d, want %d", rep, usocks.RepGeneralFailure)
	}
	close(releaseDial)
	<-firstDone
}

type simpleAuth struct{}

func (simpleAuth) Authenticate(_ context.Context, user, pass string) error {
	if user == "u" && pass == "p" {
		return nil
	}
	return io.ErrClosedPipe
}

// TestServerMalformedHandshakesAndOptions exercises SOCKS5 greeting/auth/request
// parser error paths, fragmented handshake reads, oversized handshake rejection,
// custom DialTimeout/UDPReassemblyTimeout/InboundLimit, and malformed UDP headers.
func TestServerMalformedHandshakesAndOptions(t *testing.T) {
	srv := usocks.NewServer(usocks.Options{
		DialTimeout:          2 * time.Second,
		UDPReassemblyTimeout: 6 * time.Second,
		InboundLimit:         64 << 10,
		Authenticator:        simpleAuth{},
	})
	done := make(chan error, 1)
	go func() { done <- srv.Serve() }()
	var (
		ln  net.Addr
		err error
	)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		l, lerr := srv.Listen("127.0.0.1:0")
		if lerr == nil {
			ln = l.Addr()
			t.Cleanup(func() {
				_ = l.Close()
				_ = srv.Close()
				<-done
			})
			err = nil
			break
		}
		err = lerr
		time.Sleep(time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.String()

	sendSteps := func(steps ...[]byte) {
		c, err := net.DialTimeout("tcp", addr, 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		for _, s := range steps {
			if _, err := c.Write(s); err != nil {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		var tmp [64]byte
		_, _ = c.Read(tmp[:])
	}

	// 1. Bad greeting version (0x04).
	sendSteps([]byte{0x04, 1, 0})

	// 2. Bad RFC 1929 auth version (0x02).
	sendSteps([]byte{usocks.Version5, 1, usocks.MethodUserPass}, []byte{0x02, 1, 'u', 1, 'p'})

	// 3. Fragmented auth (incomplete username then incomplete password then valid auth) +
	//    bad request version (0x04).
	sendSteps(
		[]byte{usocks.Version5, 1, usocks.MethodUserPass},
		[]byte{0x01, 1},          // partial user
		[]byte{'u', 1},           // partial pass
		[]byte{'p'},              // completes auth
		[]byte{0x04, 1, 0, 1},    // bad req version
	)

	// 4. Valid auth followed by fragmented IPv4, IPv6, domain, empty domain, unknown ATYP.
	authOK := []byte{0x01, 1, 'u', 1, 'p'}
	sendSteps([]byte{usocks.Version5, 1, usocks.MethodUserPass}, authOK, []byte{usocks.Version5, usocks.CmdConnect, 0, usocks.AtypIPv4, 127}, []byte{0, 0, 1, 0, 80})
	sendSteps([]byte{usocks.Version5, 1, usocks.MethodUserPass}, authOK, []byte{usocks.Version5, usocks.CmdConnect, 0, usocks.AtypIPv6, 0, 0})
	sendSteps([]byte{usocks.Version5, 1, usocks.MethodUserPass}, authOK, []byte{usocks.Version5, usocks.CmdConnect, 0, usocks.AtypDomain, 0})    // empty domain
	sendSteps([]byte{usocks.Version5, 1, usocks.MethodUserPass}, authOK, []byte{usocks.Version5, usocks.CmdConnect, 0, usocks.AtypDomain, 5, 'a'}) // truncated domain
	sendSteps([]byte{usocks.Version5, 1, usocks.MethodUserPass}, authOK, []byte{usocks.Version5, usocks.CmdConnect, 0, 0x99, 1, 2, 3, 4})          // unknown ATYP

	// 5. Oversized handshake exceeding maxHandshakeBytes.
	sendSteps([]byte{usocks.Version5, 255}, make([]byte, 2048))

	// 6. UDP associate with truncated IPv4, IPv6, empty-domain, and FRAG=0x80 (pos 0) datagrams.
	c, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	_, _ = c.Write([]byte{usocks.Version5, 1, usocks.MethodUserPass})
	var sel [2]byte
	_, _ = io.ReadFull(c, sel[:])
	_, _ = c.Write(authOK)
	var authRep [2]byte
	_, _ = io.ReadFull(c, authRep[:])
	_, _ = c.Write([]byte{usocks.Version5, usocks.CmdUDPAssociate, 0, usocks.AtypIPv4, 0, 0, 0, 0, 0, 0})
	var rep [10]byte
	if _, err := io.ReadFull(c, rep[:]); err == nil && rep[1] == usocks.RepSuccess {
		port := int(rep[8])<<8 | int(rep[9])
		uc, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
		if err == nil {
			defer uc.Close()
			for _, pkt := range [][]byte{
				{0, 0, 0, usocks.AtypIPv4, 127, 0},              // truncated IPv4
				{0, 0, 0, usocks.AtypIPv6, 0, 0, 0},             // truncated IPv6
				{0, 0, 0, usocks.AtypDomain, 0, 0, 80},          // empty domain
				{0, 0, 0x80, usocks.AtypIPv4, 127, 0, 0, 1, 0, 80, 'x'}, // FRAG=0x80 (position 0 invalid)
				{0, 0, 2, usocks.AtypIPv4, 127, 0, 0, 1, 0, 80, 'y'},    // out-of-order frag missing pos 1
			} {
				_, _ = uc.Write(pkt)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}
