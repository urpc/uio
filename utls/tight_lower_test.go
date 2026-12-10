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
	"math/big"
	"net"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/utls"
)

// cap8KLowerLayer enforces an 8 KiB atomic write limit (smaller than a 16 KiB
// TLS record) without reporting OutboundLimit(), modeling a constrained lower
// layer such as ukcp with MaxBuffered=8192.
type cap8KLowerLayer struct{}

func (cap8KLowerLayer) Attach(uio.LayerContext) uio.LayerHandler { return cap8KLowerHandler{} }

type cap8KLowerHandler struct{ uio.PassThrough }

func (cap8KLowerHandler) OnWrite(ctx uio.LayerContext, p []byte) (int, error) {
	if len(p) > 8192 {
		return 0, uio.ErrOutboundOverflow
	}
	return ctx.Lower().Write(p)
}

func testSelfSignedTLS(t *testing.T) (*tls.Config, *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	pool := x509.NewCertPool()
	parsed, _ := x509.ParseCertificate(der)
	pool.AddCert(parsed)
	return &tls.Config{Certificates: []tls.Certificate{cert}},
		&tls.Config{RootCAs: pool, ServerName: "127.0.0.1"}
}

// TestUTLSOverTight8KLowerDoesNotDeadlock reproduces M3: after 1 MiB of traffic
// crypto/tls graduates from ~1.3 KiB slow-start records to full 16 KiB (~16406 B)
// TLS records; over a lower layer whose per-write budget is 8 KiB (< 16406 B),
// utls must dynamically split ciphertext writes instead of failing Lower().Write
// with ErrOutboundOverflow forever once 16 KiB records kick in.
func TestUTLSOverTight8KLowerDoesNotDeadlock(t *testing.T) {
	srvTLS, cliTLS := testSelfSignedTLS(t)
	const size = 1200 << 10
	want := bytes.Repeat([]byte("T"), size)

	gotCh := make(chan []byte, 1)
	var recv bytes.Buffer

	srvEv := &uio.Events{
		Handler: uio.FuncHandler{
			Read: func(c uio.Conn) error {
				for {
					chunk := c.PeekChunk()
					if len(chunk) == 0 {
						break
					}
					recv.Write(chunk)
					_, _ = c.Discard(len(chunk))
				}
				if recv.Len() >= size {
					select {
					case gotCh <- append([]byte(nil), recv.Bytes()...):
					default:
					}
				}
				return nil
			},
		},
	}
	srvStarted := make(chan struct{})
	srvEv.Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(srvStarted) }}
	srvDone := make(chan error, 1)
	go func() { srvDone <- srvEv.Serve() }()
	<-srvStarted
	t.Cleanup(func() {
		_ = srvEv.Close(nil)
		<-srvDone
	})

	ln, err := srvEv.Listen("127.0.0.1:0", uio.WithLayers(cap8KLowerLayer{}, utls.ServerLayer(utls.LayerOptions{TLSConfig: srvTLS})))
	if err != nil {
		t.Fatal(err)
	}

	cliEv := &uio.Events{Handler: uio.FuncHandler{}}
	cliStarted := make(chan struct{})
	cliEv.Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(cliStarted) }}
	cliDone := make(chan error, 1)
	go func() { cliDone <- cliEv.Serve() }()
	<-cliStarted
	t.Cleanup(func() {
		_ = cliEv.Close(nil)
		<-cliDone
	})

	c, err := cliEv.Dial(ln.Addr().String(), uio.WithLayers(cap8KLowerLayer{}, utls.ClientLayer(utls.LayerOptions{TLSConfig: cliTLS})))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// Stream 1.2 MiB in 32 KiB chunks so crypto/tls crosses its 1 MiB dynamic
	// record-sizing threshold and begins emitting 16 KiB+overhead TLS records.
	go func() {
		for off := 0; off < len(want); {
			step := min(32<<10, len(want)-off)
			n, werr := c.Write(want[off : off+step])
			off += n
			if werr != nil {
				time.Sleep(time.Millisecond)
			}
		}
	}()

	select {
	case got := <-gotCh:
		if !bytes.Equal(got, want) {
			t.Fatalf("payload mismatch (len=%d, want %d)", len(got), len(want))
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatalf("utls deadlocked flushing 16 KiB TLS records over 8 KiB lower layer (received %d/%d)",
			recv.Len(), size)
	}
}
