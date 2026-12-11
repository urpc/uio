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

package ukcp

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/utls"
	"github.com/urpc/uio/uws"
)

// testTLSConfigs builds a self-signed pair for 127.0.0.1 and localhost.
func testTLSConfigs(t *testing.T) (*tls.Config, *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "ukcp.test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	server := &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	client := &tls.Config{RootCAs: pool, ServerName: "127.0.0.1"}
	return server, client
}

// A KCP stream carries every layer above it on either bottom: TLS over KCP
// over UDP or TCP, and KCP itself over TLS over TCP.
func TestComposedEchoMatrix(t *testing.T) {
	serverTLS, clientTLS := testTLSConfigs(t)
	serverKCP := func() uio.Layer { return ServerLayer(Options{}) }
	clientKCP := func() uio.Layer { return ClientLayer(Options{}) }

	cases := []struct {
		name    string
		network string
		server  []uio.Layer
		client  []uio.Layer
	}{
		{"udp_kcp", "udp", []uio.Layer{serverKCP()}, []uio.Layer{clientKCP()}},
		{"tcp_kcp", "tcp", []uio.Layer{serverKCP()}, []uio.Layer{clientKCP()}},
		{"udp_kcp_tls", "udp",
			[]uio.Layer{serverKCP(), utls.ServerLayer(utls.LayerOptions{TLSConfig: serverTLS})},
			[]uio.Layer{clientKCP(), utls.ClientLayer(utls.LayerOptions{TLSConfig: clientTLS})}},
		{"tcp_kcp_tls", "tcp",
			[]uio.Layer{serverKCP(), utls.ServerLayer(utls.LayerOptions{TLSConfig: serverTLS})},
			[]uio.Layer{clientKCP(), utls.ClientLayer(utls.LayerOptions{TLSConfig: clientTLS})}},
		{"tcp_tls_kcp", "tcp",
			[]uio.Layer{utls.ServerLayer(utls.LayerOptions{TLSConfig: serverTLS}), serverKCP()},
			[]uio.Layer{utls.ClientLayer(utls.LayerOptions{TLSConfig: clientTLS}), clientKCP()}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := newServer(t, echoHandler, tc.server...)
			ln, err := server.Listen(tc.network + "://127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ln.Close() })

			client := newCollector()
			conn, _ := dialKCP(t, client.handler(), tc.network+"://"+ln.Addr().String(), tc.client...)

			payload := payloadBytes(64 << 10)
			for off := 0; off < len(payload); off += 1024 {
				if _, err := conn.Write(payload[off : off+1024]); err != nil {
					t.Fatalf("write at %d: %v", off, err)
				}
			}
			waitUntil(t, "the echo to return", func() bool { return client.count() >= len(payload) })
			if got := client.bytes(); !bytes.Equal(got[:len(payload)], payload) {
				t.Fatalf("echo corrupted: %d bytes", len(got))
			}
		})
	}
}

// TLS records survive a lossy KCP link: every byte crosses, dropped segments
// and all.
func TestComposedEchoThroughLoss(t *testing.T) {
	serverTLS, clientTLS := testTLSConfigs(t)
	server := newServer(t, echoHandler, ServerLayer(Options{}), utls.ServerLayer(utls.LayerOptions{TLSConfig: serverTLS}))
	ln, err := server.Listen("udp://127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	proxy := newLossyProxy(t, ln.Addr().String(), 3)
	client := newCollector()
	conn, _ := dialKCP(t, client.handler(), "udp://"+proxy.addr(),
		ClientLayer(Options{}), utls.ClientLayer(utls.LayerOptions{TLSConfig: clientTLS}))

	payload := payloadBytes(64 << 10)
	for off := 0; off < len(payload); off += 1024 {
		if _, err := conn.Write(payload[off : off+1024]); err != nil {
			t.Fatalf("write at %d: %v", off, err)
		}
	}
	waitUntil(t, "the echo across the lossy link", func() bool { return client.count() >= len(payload) })
	if got := client.bytes(); !bytes.Equal(got[:len(payload)], payload) {
		t.Fatalf("echo corrupted: %d bytes", len(got))
	}
	if proxy.dropped.Load() == 0 {
		t.Fatal("the proxy dropped nothing: the lossy path was not exercised")
	}
}

// Reordered datagrams are put back in order by the engine.
func TestComposedEchoThroughReorder(t *testing.T) {
	server := newServer(t, echoHandler, ServerLayer(Options{}))
	ln, err := server.Listen("udp://127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	proxy := newLossyProxy(t, ln.Addr().String(), 0)
	proxy.reorderEvery.Store(4) // every fourth packet arrives behind the next
	client := newCollector()
	conn, _ := dialKCP(t, client.handler(), "udp://"+proxy.addr(), ClientLayer(Options{}))

	payload := payloadBytes(64 << 10)
	for off := 0; off < len(payload); off += 1024 {
		if _, err := conn.Write(payload[off : off+1024]); err != nil {
			t.Fatalf("write at %d: %v", off, err)
		}
	}
	waitUntil(t, "the echo across the reordering link", func() bool { return client.count() >= len(payload) })
	if got := client.bytes(); !bytes.Equal(got[:len(payload)], payload) {
		t.Fatalf("echo corrupted: %d bytes", len(got))
	}
	if proxy.reordered.Load() == 0 {
		t.Fatal("no packet was reordered: the path was not exercised")
	}
}

// A packet endpoint still refuses a chain whose bottom cannot take packets,
// TLS's included.
func TestPacketEndpointRefusesTLSBottom(t *testing.T) {
	serverTLS, _ := testTLSConfigs(t)
	server := newServer(t, echoHandler)
	if _, err := server.Events.Listen("udp://127.0.0.1:0", uio.WithLayers(utls.ServerLayer(utls.LayerOptions{TLSConfig: serverTLS}))); !errors.Is(err, uio.ErrLayersNeedStream) {
		t.Fatalf("udp Listen with TLS at the bottom: %v, want ErrLayersNeedStream", err)
	}
}

// A half close crosses both layers: TLS's close_notify rides KCP's end of
// stream to the peer.
func TestHalfCloseThroughKCPAndTLS(t *testing.T) {
	serverTLS, clientTLS := testTLSConfigs(t)
	sawEOF := make(chan struct{}, 1)
	// The failure this test once flaked with — CloseWrite reporting a closed
	// connection — means the stack had begun closing; these carry who ended
	// it and why into the failure.
	serverSaid := make(chan error, 1)   // what the Handler's Read returned
	serverClosed := make(chan error, 1) // the server connection's close cause
	var serverConnMu sync.Mutex
	var serverConn uio.Conn
	// AllowHalfOpen on both ends is the setting a half close is defined by.
	// With it off, the peer's whole-connection close — its answer to this
	// end's close_notify and FIN, back on loopback before CloseWrite finished
	// walking down — legitimately closes the connection, and CloseWrite then
	// reports net.ErrClosed although its close_notify already left. That race
	// is how this test flaked (rarely, on both backends); a half close needs
	// the end it is made from to stay open when the peer's end arrives.
	server := newServerHalfOpen(t, uio.FuncHandler{
		Read: func(conn uio.Conn) error {
			serverConnMu.Lock()
			serverConn = conn
			serverConnMu.Unlock()
			buf := make([]byte, 64<<10)
			for {
				n, err := conn.Read(buf)
				if n > 0 {
					continue
				}
				if err != nil {
					if errors.Is(err, io.EOF) {
						select {
						case sawEOF <- struct{}{}:
						default:
						}
					}
					select {
					case serverSaid <- err:
					default:
					}
					return err
				}
				return nil
			}
		},
		Close: func(_ uio.Conn, err error) {
			select {
			case serverClosed <- err:
			default:
			}
		},
	}, ServerLayer(Options{}), utls.ServerLayer(utls.LayerOptions{TLSConfig: serverTLS}))
	ln, err := server.Listen("udp://127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	client := newCollector()
	conn, _ := dialKCPHalfOpen(t, client.handler(), "udp://"+ln.Addr().String(),
		ClientLayer(Options{}), utls.ClientLayer(utls.LayerOptions{TLSConfig: clientTLS}))

	if _, err := conn.Write([]byte("bye")); err != nil {
		t.Fatal(err)
	}
	if err := conn.CloseWrite(); err != nil {
		var why []string
		select {
		case cerr := <-client.closed:
			why = append(why, fmt.Sprintf("client conn closed with %v", cerr))
		case <-time.After(100 * time.Millisecond):
			why = append(why, "client conn still open")
		}
		select {
		case serr := <-serverSaid:
			why = append(why, fmt.Sprintf("server handler returned %v", serr))
		default:
			why = append(why, "server handler silent")
		}
		select {
		case serr := <-serverClosed:
			why = append(why, fmt.Sprintf("server conn closed with %v", serr))
		default:
			why = append(why, "server conn open")
		}
		if s, ok := findKCPConn(conn); ok {
			s.mu.Lock()
			why = append(why, fmt.Sprintf("client kcp: fin=%v peerFin=%v lowerEnded=%v ended=%v closed=%v", s.finQueued, s.peerFin, s.lowerEnded, s.ended, s.closed))
			s.mu.Unlock()
		}
		serverConnMu.Lock()
		sc := serverConn
		serverConnMu.Unlock()
		if sc != nil {
			if s, ok := findKCPConn(sc); ok {
				s.mu.Lock()
				why = append(why, fmt.Sprintf("server kcp: fin=%v peerFin=%v lowerEnded=%v ended=%v closed=%v", s.finQueued, s.peerFin, s.lowerEnded, s.ended, s.closed))
				s.mu.Unlock()
			}
		}
		t.Fatalf("CloseWrite: %v (%s)", err, strings.Join(why, "; "))
	}
	select {
	case <-sawEOF:
	case <-time.After(testWait):
		t.Fatal("the peer never saw the end of the stream")
	}
}

// Any stream protocol rides KCP: a WebSocket handshake and messages over
// KCP over UDP.
func TestUWSOverKCP(t *testing.T) {
	server := newServer(t, echoHandler, ServerLayer(Options{}), uws.ServerLayer(uws.LayerOptions{}))
	ln, err := server.Listen("udp://127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	client := newCollector()
	target := "ws://" + ln.Addr().String() + "/"
	conn, _ := dialKCP(t, client.handler(), "udp://"+ln.Addr().String(),
		ClientLayer(Options{}), uws.ClientLayer(uws.LayerOptions{Target: target}))

	payload := payloadBytes(32 << 10)
	for off := 0; off < len(payload); off += 1024 {
		if _, err := conn.Write(payload[off : off+1024]); err != nil {
			t.Fatalf("write at %d: %v", off, err)
		}
	}
	waitUntil(t, "the websocket echo", func() bool { return client.count() >= len(payload) })
	if got := client.bytes(); !bytes.Equal(got[:len(payload)], payload) {
		t.Fatalf("echo corrupted: %d bytes", len(got))
	}
}

// A KCP layer over another KCP layer reads the layer below as the byte stream
// it is, whatever the socket beneath carries.
func TestNestedKCP(t *testing.T) {
	server := newServer(t, echoHandler,
		ServerLayer(Options{}), ServerLayer(Options{}))
	ln, err := server.Listen("udp://127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	client := newCollector()
	conn, _ := dialKCP(t, client.handler(), "udp://"+ln.Addr().String(),
		ClientLayer(Options{}), ClientLayer(Options{}))

	payload := payloadBytes(16 << 10)
	for off := 0; off < len(payload); off += 1024 {
		if _, err := conn.Write(payload[off : off+1024]); err != nil {
			t.Fatalf("write at %d: %v", off, err)
		}
	}
	waitUntil(t, "the nested echo", func() bool { return client.count() >= len(payload) })
	if got := client.bytes(); !bytes.Equal(got[:len(payload)], payload) {
		t.Fatalf("nested echo corrupted: %d bytes", len(got))
	}
}

// A layered listener dials a peer on its own socket: the returned Conn is the
// stack's top, the chain opens as a client toward the peer, and an echo crosses
// the full KCP+TLS stack — the hole-punching client role, from the bound port.
func TestLayeredDialPeer(t *testing.T) {
	serverTLS, clientTLS := testTLSConfigs(t)
	// The echo peer accepts with a server chain.
	echo := newServer(t, echoHandler, ServerLayer(Options{}), utls.ServerLayer(utls.LayerOptions{TLSConfig: serverTLS}))
	echoLn, err := echo.Listen("udp://127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = echoLn.Close() })

	// The dialing peer's listener carries a client chain: DialPeer opens it
	// toward the echo peer, and the replies route back to the dialed stack.
	client := newCollector()
	dialer := newServer(t, client.handler(), ClientLayer(Options{}), utls.ClientLayer(utls.LayerOptions{TLSConfig: clientTLS}))
	dialLn, err := dialer.Listen("udp://127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dialLn.Close() })

	packets, ok := dialLn.(uio.PacketListener)
	if !ok {
		t.Fatal("a UDP listener is not a PacketListener")
	}
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	top, err := packets.DialPeerContext(ctx, echoLn.Addr().(*net.UDPAddr).AddrPort(), nil)
	if err != nil {
		t.Fatalf("layered DialPeer: %v", err)
	}
	if uio.LayerOf(top) == nil {
		t.Fatal("DialPeer returned the socket, not the stack top")
	}
	t.Cleanup(func() { _ = top.Close() })

	payload := payloadBytes(16 << 10)
	for off := 0; off < len(payload); off += 1024 {
		if _, err := top.Write(payload[off : off+1024]); err != nil {
			t.Fatalf("write at %d: %v", off, err)
		}
	}
	waitUntil(t, "the echo through the dialed stack", func() bool { return client.count() >= len(payload) })
	if got := client.bytes(); !bytes.Equal(got[:len(payload)], payload) {
		t.Fatalf("echo corrupted: %d bytes", len(got))
	}
}

// Closing a layered DialPeer client session and re-dialing the same 4-tuple
// must not allow the peer's trailing KCP ACK/FIN or unsolicited datagrams to
// spawn a phantom inbound session on the client PacketListener (which would
// fire spurious OnOpen callbacks, trigger unsolicited handshakes/keepalives,
// and wedge subsequent DialPeerContext calls with uio.ErrPeerExists).
func TestLayeredDialPeerRedialAfterClose(t *testing.T) {
	serverTLS, clientTLS := testTLSConfigs(t)
	opts := Options{
		NoDelay:   true,
		Interval:  10 * time.Millisecond,
		Resend:    2,
		KeepAlive: 40 * time.Millisecond,
	}

	var srvOpens atomic.Int64
	echo := newServer(t, uio.FuncHandler{
		Open: func(uio.Conn) { srvOpens.Add(1) },
		Read: echoHandler.Read,
	}, ServerLayer(opts), utls.ServerLayer(utls.LayerOptions{TLSConfig: serverTLS}))
	echoLn, err := echo.Listen("udp://127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = echoLn.Close() })
	echoAddr := echoLn.Addr().(*net.UDPAddr).AddrPort()
	echoPkt := echoLn.(uio.PacketListener)

	var (
		cliOpens  atomic.Int64
		cliCloses atomic.Int64
		gotMu     sync.Mutex
		gotBuf    []byte
	)
	dialer := newServer(t, uio.FuncHandler{
		Open: func(uio.Conn) { cliOpens.Add(1) },
		Read: func(c uio.Conn) error {
			ch := c.PeekChunk()
			if len(ch) > 0 {
				gotMu.Lock()
				gotBuf = append(gotBuf, ch...)
				gotMu.Unlock()
				_, _ = c.Discard(len(ch))
			}
			return nil
		},
		Close: func(uio.Conn, error) { cliCloses.Add(1) },
	}, ClientLayer(opts), utls.ClientLayer(utls.LayerOptions{TLSConfig: clientTLS}))
	dialLn, err := dialer.Listen("udp://127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dialLn.Close() })
	packets := dialLn.(uio.PacketListener)
	dialAddr := dialLn.Addr().(*net.UDPAddr).AddrPort()

	// Unsolicited raw punch or stray UDP packet arriving before DialPeerContext
	// must not create a passive inbound client session.
	if _, err := echoPkt.WriteTo([]byte("punch"), dialAddr); err != nil {
		t.Fatal(err)
	}
	time.Sleep(25 * time.Millisecond)
	if n := cliOpens.Load(); n != 0 {
		t.Fatalf("unsolicited packet opened %d client sessions before DialPeer", n)
	}

	for round := 1; round <= 3; round++ {
		gotMu.Lock()
		gotBuf = gotBuf[:0]
		gotMu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), testWait)
		top, err := packets.DialPeerContext(ctx, echoAddr, nil)
		cancel()
		if err != nil {
			t.Fatalf("round %d: DialPeerContext: %v", round, err)
		}
		msg := []byte("round-payload")
		if _, err := top.Write(msg); err != nil {
			t.Fatalf("round %d: write: %v", round, err)
		}
		waitUntil(t, "round echo", func() bool {
			gotMu.Lock()
			defer gotMu.Unlock()
			return bytes.Equal(gotBuf, msg)
		})
		_ = top.Close()
		waitUntil(t, "client peer OnClose", func() bool {
			return cliCloses.Load() == int64(round)
		})
		// Give the server's trailing KCP ACK of client's close_notify/FIN time
		// to arrive back at dialLn after peer removal from udp.peers.
		time.Sleep(30 * time.Millisecond)
		if opens := cliOpens.Load(); opens != int64(round) {
			t.Fatalf("round %d: client opens = %d, want %d (trailing packet spawned phantom session)", round, opens, round)
		}
		if sOpens := srvOpens.Load(); sOpens != int64(round) {
			t.Fatalf("round %d: server opens = %d, want %d (trailing packet triggered phantom TLS handshake)", round, sOpens, round)
		}
	}
}
