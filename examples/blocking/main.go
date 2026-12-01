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

// Blocking demonstrates the github.com/urpc/uio/blockio adapter in two
// self-contained scenarios:
//
//  1. TLS line echo: a utls server driven by blockio.Handler + bufio.Scanner,
//     dialed with blockio.Dial + utls.ClientLayer:
//
//     blockio.Dial ──▶ utls.ClientLayer ──wire──▶ utls.ServerLayer ──▶ blockio.Handler (bufio.Scanner)
//
//  2. Handshake then handoff: a proxy uses blockio.Conn for a blocking AUTH
//     handshake, calls Detach to reclaim the underlying uio.Conn plus any
//     pipelined bytes, and pairs it into ubridge.Bridge (zero-copy splice on
//     Linux) for the bulk relay phase:
//
//     client ──"AUTH" + payload──▶ blockio.Conn (handshake) ──Detach──▶ ubridge.Bridge ──▶ upstream echo
//
// Run it from the examples directory:
//
//	go run ./blocking
package main

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/blockio"
	"github.com/urpc/uio/ubridge"
	"github.com/urpc/uio/utls"
)

func main() {
	fmt.Println("=== 1. TLS line echo (utls + blockio.Handler + blockio.Dial) ===")
	runTLSEcho()

	fmt.Println("\n=== 2. Blocking handshake -> Detach -> ubridge.Bridge ===")
	runDetachBridge()
}

func runTLSEcho() {
	srvCfg, cliCfg := selfSignedTLS()

	ev := &uio.Events{
		Handler: &blockio.Handler{
			Accept: func(c *blockio.Conn) {
				defer c.Close()
				sc := bufio.NewScanner(c)
				for sc.Scan() {
					_, _ = fmt.Fprintf(c, "echo: %s\n", sc.Text())
				}
			},
		},
	}
	stop := startEvents(ev)
	defer stop()

	ln, err := ev.Listen("tcp://127.0.0.1:0",
		uio.WithLayers(utls.ServerLayer(utls.LayerOptions{TLSConfig: srvCfg})))
	if err != nil {
		log.Fatal(err)
	}
	defer ln.Close()
	fmt.Printf("tls server listening on %s\n", ln.Addr())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := blockio.Dial(ctx, ev, "tcp://"+ln.Addr().String(),
		uio.WithLayers(utls.ClientLayer(utls.LayerOptions{TLSConfig: cliCfg})))
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Close()

	br := bufio.NewReader(conn)
	for _, msg := range []string{"hello blockio", "orthogonal over utls"} {
		if _, err := fmt.Fprintf(conn, "%s\n", msg); err != nil {
			log.Fatal(err)
		}
		reply, err := br.ReadString('\n')
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("client sent %q -> received %q\n", msg, reply[:len(reply)-1])
	}
}

func runDetachBridge() {
	// Upstream non-blocking echo server.
	upEv := &uio.Events{
		Handler: uio.FuncHandler{
			Read: func(c uio.Conn) error {
				_, err := c.WriteTo(c)
				return err
			},
		},
	}
	stopUp := startEvents(upEv)
	defer stopUp()

	upLn, err := upEv.Listen("tcp://127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	defer upLn.Close()
	upAddr := "tcp://" + upLn.Addr().String()

	// Proxy: blocking AUTH handshake via blockio, then Detach into ubridge.
	br := &ubridge.Bridge{}
	var proxyEv *uio.Events
	proxyEv = &uio.Events{
		Handler: &blockio.Handler{
			Accept: func(c *blockio.Conn) {
				token := make([]byte, 4)
				if _, err := io.ReadFull(c, token); err != nil || string(token) != "AUTH" {
					_ = c.Close()
					return
				}
				if _, err := c.Write([]byte("OK")); err != nil {
					_ = c.Close()
					return
				}

				// Hand the underlying uio.Conn and any pipelined bytes to ubridge.
				raw, buffered, err := c.Detach()
				if err != nil {
					return
				}
				upstream, err := proxyEv.DialContext(context.Background(), upAddr, uio.WithUserdata(br))
				if err != nil {
					_ = raw.Close()
					return
				}
				if len(buffered) > 0 {
					if _, err := upstream.Write(buffered); err != nil {
						_ = upstream.Close()
						_ = raw.Close()
						return
					}
				}
				raw.SetUserdata(br)
				if err := br.Pair(raw, upstream); err != nil {
					_ = upstream.Close()
					_ = raw.Close()
				}
			},
		},
	}
	stopProxy := startEvents(proxyEv)
	defer stopProxy()

	proxyLn, err := proxyEv.Listen("tcp://127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	defer proxyLn.Close()
	fmt.Printf("proxy listening on %s -> upstream %s\n", proxyLn.Addr(), upLn.Addr())

	// Plain net.Conn client pipelines AUTH + early data, then exchanges more bytes.
	cli, err := net.DialTimeout("tcp", proxyLn.Addr().String(), 3*time.Second)
	if err != nil {
		log.Fatal(err)
	}
	defer cli.Close()
	_ = cli.SetDeadline(time.Now().Add(5 * time.Second))

	pipelined := "pipelined-data + "
	if _, err := io.WriteString(cli, "AUTH"+pipelined); err != nil {
		log.Fatal(err)
	}
	ack := make([]byte, 2)
	if _, err := io.ReadFull(cli, ack); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("handshake reply: %q\n", string(ack))

	rest := "relayed-by-ubridge"
	if _, err := io.WriteString(cli, rest); err != nil {
		log.Fatal(err)
	}
	want := pipelined + rest
	got := make([]byte, len(want))
	if _, err := io.ReadFull(cli, got); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("bridged echo:    %q\n", string(got))
}

func startEvents(ev *uio.Events) func() {
	started := make(chan struct{})
	ev.Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(started) }}
	done := make(chan error, 1)
	go func() { done <- ev.Serve() }()
	select {
	case <-started:
	case err := <-done:
		log.Fatal(err)
	}
	return func() {
		_ = ev.Close(nil)
		<-done
	}
}

func selfSignedTLS() (serverCfg, clientCfg *tls.Config) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		log.Fatal(err)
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
		log.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		log.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		log.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(certPEM)
	return &tls.Config{Certificates: []tls.Certificate{cert}},
		&tls.Config{RootCAs: pool, ServerName: "localhost"}
}
