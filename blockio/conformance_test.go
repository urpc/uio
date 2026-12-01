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
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/nettest"

	"github.com/urpc/uio"
	"github.com/urpc/uio/blockio"
	"github.com/urpc/uio/umux"
	"github.com/urpc/uio/utls"
)

func TestConformanceTCP(t *testing.T) {
	nettest.TestConn(t, func() (net.Conn, net.Conn, func(), error) {
		return makeTCPPipe(false, nil, nil)
	})
}

func TestConformanceTCPHalfOpen(t *testing.T) {
	nettest.TestConn(t, func() (net.Conn, net.Conn, func(), error) {
		return makeTCPPipe(true, nil, nil)
	})
}

func TestConformanceUnix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix domain sockets unsupported on windows")
	}
	nettest.TestConn(t, func() (net.Conn, net.Conn, func(), error) {
		sock := filepath.Join(t.TempDir(), "blockio.sock")
		return makeAddrPipe("unix://"+sock, false, nil, nil)
	})
}

func TestConformanceTLS(t *testing.T) {
	srvCfg, cliCfg := makeTestTLSConfigs(t)
	nettest.TestConn(t, func() (net.Conn, net.Conn, func(), error) {
		return makeTCPPipe(
			false,
			[]uio.Layer{utls.ServerLayer(utls.LayerOptions{TLSConfig: srvCfg})},
			[]uio.Layer{utls.ClientLayer(utls.LayerOptions{TLSConfig: cliCfg})},
		)
	})
}

func TestConformanceUMux(t *testing.T) {
	nettest.TestConn(t, makeUMuxPipe)
}

func startEvents(ev *uio.Events) (stop func(), err error) {
	started := make(chan struct{})
	prev := ev.Hooks
	ev.Hooks = uio.FuncHandler{
		Start: func(e *uio.Events) {
			if prev != nil {
				prev.OnStart(e)
			}
			close(started)
		},
		Stop: func(e *uio.Events) {
			if prev != nil {
				prev.OnStop(e)
			}
		},
	}
	done := make(chan error, 1)
	go func() {
		done <- ev.Serve()
	}()
	select {
	case <-started:
		return func() {
			_ = ev.Close(nil)
			<-done
		}, nil
	case err := <-done:
		return nil, err
	}
}

func makeTCPPipe(allowHalfOpen bool, srvLayers, cliLayers []uio.Layer) (net.Conn, net.Conn, func(), error) {
	return makeAddrPipe("tcp://127.0.0.1:0", allowHalfOpen, srvLayers, cliLayers)
}

func makeAddrPipe(listenAddr string, allowHalfOpen bool, srvLayers, cliLayers []uio.Layer) (net.Conn, net.Conn, func(), error) {
	accepted := make(chan *blockio.Conn, 1)

	ev := &uio.Events{
		AllowHalfOpen: allowHalfOpen,
		Handler: &blockio.Handler{
			Accept: func(c *blockio.Conn) {
				select {
				case accepted <- c:
				default:
					_ = c.Close()
				}
			},
		},
	}

	stopEv, err := startEvents(ev)
	if err != nil {
		return nil, nil, nil, err
	}

	var listenOpts []uio.ListenOption
	if len(srvLayers) > 0 {
		listenOpts = append(listenOpts, uio.WithLayers(srvLayers...))
	}
	ln, err := ev.Listen(listenAddr, listenOpts...)
	if err != nil {
		stopEv()
		return nil, nil, nil, err
	}

	dialAddr := listenAddr
	if !strings.HasPrefix(listenAddr, "unix://") {
		dialAddr = "tcp://" + ln.Addr().String()
	}

	var dialOpts []uio.DialOption
	if len(cliLayers) > 0 {
		dialOpts = append(dialOpts, uio.WithLayers(cliLayers...))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	c1, err := blockio.Dial(ctx, ev, dialAddr, dialOpts...)
	if err != nil {
		_ = ln.Close()
		stopEv()
		return nil, nil, nil, err
	}

	var c2 *blockio.Conn
	select {
	case c2 = <-accepted:
	case <-time.After(5 * time.Second):
		_ = c1.Close()
		_ = ln.Close()
		stopEv()
		return nil, nil, nil, context.DeadlineExceeded
	}

	stop := func() {
		_ = c1.Close()
		_ = c2.Close()
		_ = ln.Close()
		stopEv()
	}
	return c1, c2, stop, nil
}

func makeUMuxPipe() (net.Conn, net.Conn, func(), error) {
	accepted := make(chan *blockio.Conn, 1)
	srvHandler := &blockio.Handler{
		Accept: func(c *blockio.Conn) {
			select {
			case accepted <- c:
			default:
				_ = c.Close()
			}
		},
	}
	cliHandler := &blockio.Handler{}

	srv := umux.NewServer(umux.Config{Handler: srvHandler})
	cli := umux.NewClient(umux.Config{Handler: cliHandler})

	ln, err := srv.Listen("tcp://127.0.0.1:0")
	if err != nil {
		_ = srv.Close(nil)
		_ = srv.Wait()
		return nil, nil, nil, err
	}
	addr := "tcp://" + ln.Addr().String()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := cli.Dial(ctx, addr)
	if err != nil {
		_ = ln.Close()
		_ = cli.Close(nil)
		_ = srv.Close(nil)
		_ = srv.Wait()
		return nil, nil, nil, err
	}
	st, err := sess.Open(ctx)
	if err != nil {
		_ = sess.Close(nil)
		_ = ln.Close()
		_ = cli.Close(nil)
		_ = srv.Close(nil)
		_ = srv.Wait()
		return nil, nil, nil, err
	}
	c1, err := blockio.Wrap(st)
	if err != nil {
		_ = st.Close()
		_ = sess.Close(nil)
		_ = ln.Close()
		_ = cli.Close(nil)
		_ = srv.Close(nil)
		_ = srv.Wait()
		return nil, nil, nil, err
	}
	var c2 *blockio.Conn
	select {
	case c2 = <-accepted:
	case <-ctx.Done():
		_ = c1.Close()
		_ = sess.Close(nil)
		_ = ln.Close()
		_ = cli.Close(nil)
		_ = srv.Close(nil)
		_ = srv.Wait()
		return nil, nil, nil, ctx.Err()
	}

	stop := func() {
		_ = c1.Close()
		_ = c2.Close()
		_ = sess.Close(nil)
		_ = ln.Close()
		_ = cli.Close(nil)
		_ = cli.Wait()
		_ = srv.Close(nil)
		_ = srv.Wait()
	}
	return c1, c2, stop, nil
}

func makeTestTLSConfigs(t *testing.T) (serverCfg, clientCfg *tls.Config) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("keypair: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(certPEM)
	serverCfg = &tls.Config{Certificates: []tls.Certificate{cert}}
	clientCfg = &tls.Config{RootCAs: pool, ServerName: "localhost"}
	return serverCfg, clientCfg
}
