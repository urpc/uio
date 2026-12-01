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
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/blockio"
	"github.com/urpc/uio/ubridge"
	"github.com/urpc/uio/uhttp"
	"github.com/urpc/uio/utls"
)

// TestScenarioTLSLineProtocol demonstrates a TLS line-echo server using
// bufio.Scanner over blockio.Handler + utls, driven by a blockio.Dial client.
func TestScenarioTLSLineProtocol(t *testing.T) {
	srvCfg, cliCfg := makeTestTLSConfigs(t)
	ev := &uio.Events{
		Handler: &blockio.Handler{
			Accept: func(c *blockio.Conn) {
				defer c.Close()
				sc := bufio.NewScanner(c)
				for sc.Scan() {
					if _, err := fmt.Fprintf(c, "echo:%s\n", sc.Text()); err != nil {
						return
					}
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

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := blockio.Dial(ctx, cliEv, "tcp://"+ln.Addr().String(),
		uio.WithLayers(utls.ClientLayer(utls.LayerOptions{TLSConfig: cliCfg})))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()

	br := bufio.NewReader(c)
	for _, msg := range []string{"hello", "blockio", "tls"} {
		if _, err := fmt.Fprintf(c, "%s\n", msg); err != nil {
			t.Fatalf("write: %v", err)
		}
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if want := "echo:" + msg + "\n"; line != want {
			t.Fatalf("got %q, want %q", line, want)
		}
	}
}

// TestScenarioNetHTTPClientOverBlockio runs stdlib net/http.Client using
// blockio.Dial as its transport DialContext against uhttp.Server.
func TestScenarioNetHTTPClientOverBlockio(t *testing.T) {
	srv := uhttp.NewServer(uhttp.Options{
		Handler: uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			_, _ = w.WriteString("hello-from-uhttp:" + string(r.URI.Path))
		}),
	})
	stopSrv, err := startEvents(srv.Events())
	if err != nil {
		t.Fatalf("start uhttp: %v", err)
	}
	defer stopSrv()

	ln, err := srv.Listen("tcp://127.0.0.1:0")
	if err != nil {
		t.Fatalf("uhttp listen: %v", err)
	}
	defer ln.Close()
	addr := ln.Addr().String()

	cliEv := &uio.Events{Handler: &blockio.Handler{}}
	stopCli, err := startEvents(cliEv)
	if err != nil {
		t.Fatalf("start cliEv: %v", err)
	}
	defer stopCli()

	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, a string) (net.Conn, error) {
				return blockio.Dial(ctx, cliEv, network+"://"+a)
			},
		},
	}
	defer client.CloseIdleConnections()

	for i := range 3 {
		resp, err := client.Get(fmt.Sprintf("http://%s/req/%d", addr, i))
		if err != nil {
			t.Fatalf("GET %d: %v", i, err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("read body %d: %v", i, err)
		}
		want := fmt.Sprintf("hello-from-uhttp:/req/%d", i)
		if string(body) != want {
			t.Fatalf("body = %q, want %q", body, want)
		}
	}
}

// TestScenarioUHTTPSwitchProtocolsWrap upgrades a uhttp request via
// SwitchProtocols and hands the raw uio.Conn to blockio.Wrap with zero changes
// to uhttp.
func TestScenarioUHTTPSwitchProtocolsWrap(t *testing.T) {
	srv := uhttp.NewServer(uhttp.Options{
		Handler: uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			raw, err := w.SwitchProtocols("chat")
			if err != nil {
				t.Errorf("SwitchProtocols: %v", err)
				return
			}
			c, err := blockio.Wrap(raw)
			if err != nil {
				t.Errorf("Wrap: %v", err)
				_ = raw.Close()
				return
			}
			go func() {
				defer c.Close()
				sc := bufio.NewScanner(c)
				for sc.Scan() {
					_, _ = fmt.Fprintf(c, "chat:%s\n", sc.Text())
				}
			}()
		}),
	})
	stopSrv, err := startEvents(srv.Events())
	if err != nil {
		t.Fatalf("start uhttp: %v", err)
	}
	defer stopSrv()

	ln, err := srv.Listen("tcp://127.0.0.1:0")
	if err != nil {
		t.Fatalf("uhttp listen: %v", err)
	}
	defer ln.Close()

	conn, err := net.DialTimeout("tcp", ln.Addr().String(), 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	_, _ = io.WriteString(conn, "GET /chat HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: chat\r\n\r\n")
	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	if err != nil || !strings.Contains(status, "101") {
		t.Fatalf("status = %q, err = %v", status, err)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("header: %v", err)
		}
		if line == "\r\n" {
			break
		}
	}

	_, _ = io.WriteString(conn, "hi-upgrade\nsecond-line\n")
	for _, want := range []string{"chat:hi-upgrade\n", "chat:second-line\n"} {
		got, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read upgraded line: %v", err)
		}
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
}

// TestScenarioDetachToUBridge performs a blocking auth handshake on
// blockio.Conn, detaches the underlying uio.Conn + buffered bytes, and hands
// the bulk data phase over to ubridge.Bridge.
func TestScenarioDetachToUBridge(t *testing.T) {
	// 1) Upstream echo server.
	upEv := &uio.Events{
		Handler: uio.FuncHandler{
			Read: func(c uio.Conn) error {
				for {
					chunk := c.PeekChunk()
					if len(chunk) == 0 {
						return nil
					}
					if _, err := c.Write(chunk); err != nil {
						return err
					}
					_, _ = c.Discard(len(chunk))
				}
			},
		},
	}
	stopUp, err := startEvents(upEv)
	if err != nil {
		t.Fatalf("start upstream: %v", err)
	}
	defer stopUp()

	upLn, err := upEv.Listen("tcp://127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen upstream: %v", err)
	}
	defer upLn.Close()
	upAddr := "tcp://" + upLn.Addr().String()

	// 2) Proxy using blockio.Handler for handshake, then Detach -> ubridge.Bridge.
	br := &ubridge.Bridge{}
	var proxyEv *uio.Events
	proxyEv = &uio.Events{
		Handler: &blockio.Handler{
			Accept: func(c *blockio.Conn) {
				// Blocking handshake: read exactly 4-byte token "AUTH".
				hdr := make([]byte, 4)
				if _, err := io.ReadFull(c, hdr); err != nil || string(hdr) != "AUTH" {
					_ = c.Close()
					return
				}
				if _, err := c.Write([]byte("OK")); err != nil {
					_ = c.Close()
					return
				}
				raw, buffered, err := c.Detach()
				if err != nil {
					return
				}
				// Closing detached Conn must NOT close raw.
				if cerr := c.Close(); !errors.Is(cerr, net.ErrClosed) {
					t.Errorf("Close after Detach = %v, want net.ErrClosed", cerr)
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
	stopProxy, err := startEvents(proxyEv)
	if err != nil {
		t.Fatalf("start proxy: %v", err)
	}
	defer stopProxy()

	proxyLn, err := proxyEv.Listen("tcp://127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen proxy: %v", err)
	}
	defer proxyLn.Close()

	// 3) Client pipelines "AUTH" + initial payload together, then sends bulk data.
	conn, err := net.DialTimeout("tcp", proxyLn.Addr().String(), 3*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))

	early := []byte("pipelined-after-auth-")
	if _, err := conn.Write(append([]byte("AUTH"), early...)); err != nil {
		t.Fatalf("write auth+early: %v", err)
	}
	ack := make([]byte, 2)
	if _, err := io.ReadFull(conn, ack); err != nil || string(ack) != "OK" {
		t.Fatalf("ack = %q, err = %v", ack, err)
	}

	bulk := bytes.Repeat([]byte("SPLICE-BRIDGE-DATA!"), 20000)
	want := append(append([]byte(nil), early...), bulk...)

	writeErr := make(chan error, 1)
	go func() {
		_, err := conn.Write(bulk)
		writeErr <- err
	}()
	got := make([]byte, len(want))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("read echoed bulk: %v", err)
	}
	if err := <-writeErr; err != nil {
		t.Fatalf("write bulk: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("bridged payload mismatch after Detach")
	}
}
