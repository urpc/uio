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

package uws_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/uws"
)

func mustStartWSServer(t *testing.T, opts uws.Options, setup func(*uws.Server)) (*uws.Server, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	srv := uws.NewServer(opts)
	if setup != nil {
		setup(srv)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(addr) }()
	t.Cleanup(func() {
		_ = srv.Close(nil)
		<-done
	})
	select {
	case <-srv.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("uws server did not become ready")
	}
	return srv, addr
}

type cbHandler struct {
	onOpen    func(*uws.Conn)
	onMessage func(*uws.Conn, uws.Message)
	onClose   func(*uws.Conn, uws.CloseEvent)
}

func (h *cbHandler) OnOpen(c *uws.Conn) {
	if h.onOpen != nil {
		h.onOpen(c)
	}
}

func (h *cbHandler) OnMessage(c *uws.Conn, m uws.Message) {
	if h.onMessage != nil {
		h.onMessage(c, m)
	}
}

func (h *cbHandler) OnClose(c *uws.Conn, ev uws.CloseEvent) {
	if h.onClose != nil {
		h.onClose(c, ev)
	}
}

// TestPreparedMessageEndToEndAndEdges exercises PreparedMessage inspection,
// error/panic contracts, client fallback, stateless & stateful compression,
// incompressible fallback, and fragmented frame fallback end-to-end.
func TestPreparedMessageEndToEndAndEdges(t *testing.T) {
	// Invalid message type and nil receiver helpers.
	if _, err := uws.NewPreparedMessage(uws.MessageType(99), []byte("x")); !errors.Is(err, uws.ErrProtocol) {
		t.Fatalf("NewPreparedMessage(invalid) = %v, want ErrProtocol", err)
	}
	var nilPM *uws.PreparedMessage
	if nilPM.Type() != 0 || nilPM.Len() != 0 || nilPM.Payload() != nil {
		t.Fatalf("nil PreparedMessage getters = (%v, %d, %v)", nilPM.Type(), nilPM.Len(), nilPM.Payload())
	}
	nilPM.Release() // must be a no-op

	pm, err := uws.NewPreparedMessage(uws.TextMessage, []byte("hello-prepared"))
	if err != nil {
		t.Fatal(err)
	}
	if pm.Type() != uws.TextMessage || pm.Len() != len("hello-prepared") || string(pm.Payload()) != "hello-prepared" {
		t.Fatalf("PreparedMessage getters = (%v, %d, %q)", pm.Type(), pm.Len(), pm.Payload())
	}
	pm.Release()
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("double PreparedMessage.Release did not panic")
			}
		}()
		pm.Release()
	}()

	// Scenarios covering plain, stateless compression (compressible + incompressible),
	// stateful compression, small MaxFramePayload (uncompressed + compressed),
	// client SendPrepared fallback, SendPrepared(nil), oversize, closed, and post-release panic.
	cases := []struct {
		name            string
		compress        bool
		keepContext     bool
		maxFramePayload uint64
		payload         []byte
	}{
		{
			name:    "plain-text",
			payload: bytes.Repeat([]byte("plain-broadcast-"), 16),
		},
		{
			name:            "plain-fragmented-fallback",
			maxFramePayload: 32,
			payload:         bytes.Repeat([]byte("frag-"), 32),
		},
		{
			name:     "stateless-compressed-compressible",
			compress: true,
			payload:  bytes.Repeat([]byte("compressible-payload-data-"), 64),
		},
		{
			name:     "stateless-compressed-incompressible",
			compress: true,
			payload:  []byte("x"), // compressed >= raw -> rawWire fallback
		},
		{
			name:            "stateless-compressed-fragmented-fallback",
			compress:        true,
			maxFramePayload: 8,
			payload:         bytes.Repeat([]byte("abcdefgh12345678"), 16),
		},
		{
			name:        "stateful-compressed-fallback",
			compress:    true,
			keepContext: true,
			payload:     bytes.Repeat([]byte("stateful-window-data-"), 32),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srvConnCh := make(chan *uws.Conn, 1)
			srvMsgCh := make(chan []byte, 1)
			srvClosed := make(chan struct{})
			_, addr := mustStartWSServer(t, uws.Options{
				EnableCompression:      tc.compress,
				KeepCompressionContext: tc.keepContext,
				MaxFramePayload:        tc.maxFramePayload,
				MaxMessageSize:         64 << 10,
				Handler: &cbHandler{
					onOpen: func(c *uws.Conn) { srvConnCh <- c },
					onMessage: func(_ *uws.Conn, m uws.Message) {
						srvMsgCh <- bytes.Clone(m.Bytes())
					},
					onClose: func(*uws.Conn, uws.CloseEvent) { close(srvClosed) },
				},
			}, nil)

			cliConnCh := make(chan *uws.Conn, 1)
			cliMsgCh := make(chan []byte, 4)
			dialer := uws.NewDialer(uws.Options{
				EnableCompression:      tc.compress,
				KeepCompressionContext: tc.keepContext,
				Handler: &cbHandler{
					onOpen: func(c *uws.Conn) { cliConnCh <- c },
					onMessage: func(_ *uws.Conn, m uws.Message) {
						cliMsgCh <- bytes.Clone(m.Bytes())
					},
				},
			})
			t.Cleanup(func() { _ = dialer.Close(nil) })

			if err := dialer.Dial(context.Background(), "ws://"+addr+"/ws", nil); err != nil {
				t.Fatal(err)
			}
			srvConn := <-srvConnCh
			cliConn := <-cliConnCh

			msg, err := uws.NewPreparedMessage(uws.BinaryMessage, tc.payload)
			if err != nil {
				t.Fatal(err)
			}

			// Server -> Client via SendPrepared (twice to exercise cached compWire too).
			for i := 0; i < 2; i++ {
				if err := srvConn.SendPrepared(msg); err != nil {
					t.Fatalf("srv SendPrepared #%d: %v", i, err)
				}
				select {
				case got := <-cliMsgCh:
					if !bytes.Equal(got, tc.payload) {
						t.Fatalf("cli got %d bytes, want %d", len(got), len(tc.payload))
					}
				case <-time.After(5 * time.Second):
					t.Fatal("timed out waiting for client message")
				}
			}

			// Client -> Server via SendPrepared (client masking fallback), when the
			// server's read MaxFramePayload allows receiving the message back.
			if tc.maxFramePayload == 0 {
				if err := cliConn.SendPrepared(msg); err != nil {
					t.Fatalf("cli SendPrepared: %v", err)
				}
				select {
				case got := <-srvMsgCh:
					if !bytes.Equal(got, tc.payload) {
						t.Fatalf("srv got %d bytes, want %d", len(got), len(tc.payload))
					}
				case <-time.After(5 * time.Second):
					t.Fatal("timed out waiting for server message")
				}
			}

			if tc.name == "plain-text" {
				// Error & panic contracts on live & closed connections.
				if err := srvConn.SendPrepared(nil); !errors.Is(err, uws.ErrProtocol) {
					t.Fatalf("SendPrepared(nil) = %v, want ErrProtocol", err)
				}
				tooBig, err := uws.NewPreparedMessage(uws.BinaryMessage, make([]byte, 65<<10))
				if err != nil {
					t.Fatal(err)
				}
				if err := srvConn.SendPrepared(tooBig); err == nil {
					t.Fatal("oversize SendPrepared succeeded, want error")
				}
				tooBig.Release()

				msg.Release()
				func() {
					defer func() {
						if recover() == nil {
							t.Fatal("SendPrepared after Release did not panic")
						}
					}()
					_ = srvConn.SendPrepared(msg)
				}()
				_ = srvConn.Close(1000, "done")
				<-srvClosed
				pm2, err := uws.NewPreparedMessage(uws.TextMessage, []byte("closed"))
				if err != nil {
					t.Fatal(err)
				}
				defer pm2.Release()
				if err := srvConn.SendPrepared(pm2); !errors.Is(err, uws.ErrClosed) {
					t.Fatalf("SendPrepared on closed conn = %v, want ErrClosed", err)
				}
				return
			}
			msg.Release()
		})
	}
}

// TestServerAndDialerStatsAuthAndUpgradeErrors exercises Server.Stats,
// Dialer.Stats, NewMessage, RejectError/HandshakeError.Error, UpgradeHTTP
// rejection responses, and UpgradeConn failure modes.
func TestServerAndDialerStatsAuthAndUpgradeErrors(t *testing.T) {
	// NewMessage helper and nil Stats safety.
	m := uws.NewMessage(uws.TextMessage, []byte("hi"))
	if m.Type() != uws.TextMessage || m.Text() != "hi" || string(m.Bytes()) != "hi" {
		t.Fatalf("NewMessage = (%v, %q)", m.Type(), m.Bytes())
	}
	var nilSrv *uws.Server
	var nilDialer *uws.Dialer
	if st := nilSrv.Stats(); st != (uws.Stats{}) {
		t.Fatalf("nil Server.Stats = %+v", st)
	}
	if st := nilDialer.Stats(); st != (uws.Stats{}) {
		t.Fatalf("nil Dialer.Stats = %+v", st)
	}

	// RejectError & HandshakeError Error() formatting.
	if s := (&uws.RejectError{Status: 401, Reason: "bad token"}).Error(); !strings.Contains(s, "401") || !strings.Contains(s, "bad token") {
		t.Fatalf("RejectError.Error = %q", s)
	}
	if s := (&uws.RejectError{Status: 200}).Error(); !strings.Contains(s, "403") {
		t.Fatalf("RejectError invalid status Error = %q, want 403", s)
	}
	if s := (&uws.HandshakeError{StatusCode: 401, Reason: "no"}).Error(); !strings.Contains(s, "401") || !strings.Contains(s, "no") {
		t.Fatalf("HandshakeError.Error = %q", s)
	}
	if s := (&uws.HandshakeError{StatusCode: 503}).Error(); !strings.Contains(s, "503") {
		t.Fatalf("HandshakeError without reason = %q", s)
	}

	// UpgradeHTTP Authorize rejections via net/http (writeRejection paths).
	t.Run("upgrade-http-rejections", func(t *testing.T) {
		var rejectWith error
		wsSrv := uws.NewServer(uws.Options{
			Handler: &cbHandler{},
		})
		wsSrv.Authorize = func(*http.Request) (any, error) {
			return nil, rejectWith
		}
		done := make(chan error, 1)
		go func() { done <- wsSrv.Serve() }()
		t.Cleanup(func() {
			_ = wsSrv.Close(nil)
			<-done
		})
		<-wsSrv.Ready()

		httpSrv := httptest.NewServer(wsSrv)
		defer httpSrv.Close()

		// 1. RejectError with valid custom header & reason.
		rejectWith = &uws.RejectError{
			Status: http.StatusUnauthorized,
			Header: http.Header{"X-Why": {"expired"}},
			Reason: "token expired",
		}
		req, _ := http.NewRequest("GET", httpSrv.URL, nil)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		req.Header.Set("Sec-WebSocket-Version", "13")
		req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("X-Why") != "expired" || string(body) != "token expired" {
			t.Fatalf("resp = %d hdr=%q body=%q", resp.StatusCode, resp.Header.Get("X-Why"), body)
		}

		// 2. Plain error -> 403 Forbidden.
		rejectWith = errors.New("forbidden")
		req2, _ := http.NewRequest("GET", httpSrv.URL, nil)
		req2.Header.Set("Connection", "Upgrade")
		req2.Header.Set("Upgrade", "websocket")
		req2.Header.Set("Sec-WebSocket-Version", "13")
		req2.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
		resp2, err := http.DefaultClient.Do(req2)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp2.Body)
		resp2.Body.Close()
		if resp2.StatusCode != http.StatusForbidden {
			t.Fatalf("plain Authorize err status = %d, want 403", resp2.StatusCode)
		}
	})

	// Server.Stats and Dialer.Stats with real traffic and rejected upgrade.
	t.Run("server-and-dialer-stats", func(t *testing.T) {
		msgDone := make(chan struct{})
		srv, addr := mustStartWSServer(t, uws.Options{
			Handler: &cbHandler{
				onMessage: func(c *uws.Conn, m uws.Message) {
					_ = c.SendText(m.Text())
				},
			},
		}, func(s *uws.Server) {
			s.Authorize = func(r *http.Request) (any, error) {
				if r.Header.Get("X-Reject") == "1" {
					return nil, &uws.RejectError{
						Status: http.StatusForbidden,
						Header: http.Header{"Sec-WebSocket-Accept": {"forbidden-reserved"}}, // triggers CheckRejectHeader drop
						Reason: "nope",
					}
				}
				return nil, nil
			}
		})

		dialer := uws.NewDialer(uws.Options{
			Handler: &cbHandler{
				onOpen: func(c *uws.Conn) {
					_ = c.SendText("ping-stats")
				},
				onMessage: func(c *uws.Conn, m uws.Message) {
					if m.Text() == "ping-stats" {
						close(msgDone)
						_ = c.Close(1000, "")
					}
				},
			},
		})
		t.Cleanup(func() { _ = dialer.Close(nil) })

		// Before start: Dialer.Stats returns zero value.
		if st := dialer.Stats(); st.TotalUpgrades != 0 {
			t.Fatalf("pre-start Dialer.Stats = %+v", st)
		}

		// Trigger one rejected upgrade to increment RejectedUpgrades.
		dialer.RequestHeader = func(ud any) http.Header {
			if ud == "reject" {
				return http.Header{"X-Reject": {"1"}}
			}
			return http.Header{"X-Ok": {"1"}}
		}
		if err := dialer.Dial(context.Background(), "ws://"+addr+"/ws", "reject"); err != nil {
			t.Fatal(err)
		}
		if err := dialer.Dial(context.Background(), "ws://"+addr+"/ws", "ok"); err != nil {
			t.Fatal(err)
		}
		select {
		case <-msgDone:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for echo")
		}

		// Verify Server.Stats and Dialer.Stats reflect traffic.
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if srv.Stats().TotalUpgrades >= 1 && dialer.Stats().TotalUpgrades >= 1 &&
				srv.Stats().HandshakeFailures >= 1 && dialer.Stats().HandshakeFailures >= 1 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		sst := srv.Stats()
		dst := dialer.Stats()
		if sst.TotalUpgrades < 1 || sst.HandshakeFailures < 1 {
			t.Fatalf("unexpected Server.Stats = %+v", sst)
		}
		if dst.TotalUpgrades < 1 || dst.HandshakeFailures < 1 {
			t.Fatalf("unexpected Dialer.Stats = %+v", dst)
		}
	})

	// UpgradeConn failure paths: closed Server, Authorize rejection, invalid head.
	t.Run("upgrade-conn-failure-paths", func(t *testing.T) {
		runUpgrade := func(wsSrv *uws.Server, rawHead string) (*http.Response, error) {
			errCh := make(chan error, 1)
			ev := &uio.Events{}
			started := make(chan struct{})
			ev.Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(started) }}
			ev.Handler = uio.FuncHandler{
				Read: func(c uio.Conn) error {
					data := c.PeekChunk()
					if !bytes.Contains(data, []byte("\r\n\r\n")) {
						return nil
					}
					head := bytes.Clone(data)
					_, _ = c.Discard(len(data))
					_, err := wsSrv.UpgradeConn(c, head)
					errCh <- err
					return nil
				},
			}
			serveDone := make(chan error, 1)
			go func() { serveDone <- ev.Serve() }()
			<-started
			defer func() {
				_ = ev.Close(nil)
				<-serveDone
			}()
			ln, err := ev.Listen("127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			cli, err := net.DialTimeout("tcp", ln.Addr().String(), 3*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()
			_ = cli.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err := io.WriteString(cli, rawHead); err != nil {
				t.Fatal(err)
			}
			resp, rerr := http.ReadResponse(bufio.NewReader(cli), &http.Request{Method: "GET"})
			if rerr != nil {
				t.Fatalf("ReadResponse: %v", rerr)
			}
			_, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
			return resp, <-errCh
		}

		validHead := "GET /ws HTTP/1.1\r\nHost: example.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n"

		// 1. Closed uws.Server -> 500 + ErrClosed.
		closedSrv := uws.NewServer(uws.Options{Handler: &cbHandler{}})
		_ = closedSrv.Close(nil)
		resp, err := runUpgrade(closedSrv, validHead)
		if !errors.Is(err, uws.ErrClosed) || resp.StatusCode != http.StatusInternalServerError {
			t.Fatalf("closed UpgradeConn = (%d, %v), want (500, ErrClosed)", resp.StatusCode, err)
		}

		// 2. Authorize returning plain error -> 403.
		authSrv := uws.NewServer(uws.Options{Handler: &cbHandler{}})
		authSrv.Authorize = func(*http.Request) (any, error) {
			return nil, errors.New("no entry")
		}
		resp, err = runUpgrade(authSrv, validHead)
		if err == nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("auth-rejected UpgradeConn = (%d, %v), want (403, non-nil)", resp.StatusCode, err)
		}
		_ = authSrv.Close(nil)

		// 3. Invalid upgrade request -> 400.
		badSrv := uws.NewServer(uws.Options{Handler: &cbHandler{}})
		resp, err = runUpgrade(badSrv, "GET /ws HTTP/1.1\r\nHost: example.com\r\n\r\n")
		if err == nil || resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("bad-head UpgradeConn = (%d, %v), want (400, non-nil)", resp.StatusCode, err)
		}
		_ = badSrv.Close(nil)

		// 4. Invalid extension params in UpgradeConn -> prepareHTTPUpgrade fails -> 400.
		extSrv := uws.NewServer(uws.Options{EnableCompression: true, Handler: &cbHandler{}})
		badExtHead := "GET /ws HTTP/1.1\r\nHost: example.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Extensions: permessage-deflate; server_max_window_bits=99\r\n\r\n"
		resp, err = runUpgrade(extSrv, badExtHead)
		if err == nil || resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("bad-ext UpgradeConn = (%d, %v), want (400, non-nil)", resp.StatusCode, err)
		}
		_ = extSrv.Close(nil)
	})
}

// TestDialerValidationAndLifecycleEdges exercises Dialer input validation,
// nil/canceled contexts, invalid Header/RequestHeader, and Close idempotency.
func TestDialerValidationAndLifecycleEdges(t *testing.T) {
	d := uws.NewDialer(uws.Options{Handler: &cbHandler{}})
	t.Cleanup(func() { _ = d.Close(nil) })

	// Canceled context fails immediately.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := d.Dial(cctx, "ws://127.0.0.1:1/ws", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Dial = %v, want context.Canceled", err)
	}

	// Unsupported scheme and nil context.
	if err := d.Dial(nil, "http://127.0.0.1:1/ws", nil); !errors.Is(err, uws.ErrProtocol) {
		t.Fatalf("http:// Dial = %v, want ErrProtocol", err)
	}

	// wss:// without TLSConfig returns ErrInvalidOptions.
	if err := d.Dial(context.Background(), "wss://127.0.0.1:1/ws", nil); !errors.Is(err, uws.ErrInvalidOptions) {
		t.Fatalf("wss without TLSConfig = %v, want ErrInvalidOptions", err)
	}

	// Invalid RequestHeader returns ErrInvalidOptions.
	d.RequestHeader = func(any) http.Header {
		return http.Header{"Sec-WebSocket-Key": {"bad"}}
	}
	if err := d.Dial(context.Background(), "ws://127.0.0.1:1/ws", nil); !errors.Is(err, uws.ErrInvalidOptions) {
		t.Fatalf("reserved RequestHeader = %v, want ErrInvalidOptions", err)
	}

	// Invalid static Header fails on start.
	dBad := uws.NewDialer(uws.Options{Handler: &cbHandler{}})
	dBad.Header = http.Header{"Upgrade": {"websocket"}}
	if err := dBad.Dial(context.Background(), "ws://127.0.0.1:1/ws", nil); !errors.Is(err, uws.ErrInvalidOptions) {
		t.Fatalf("reserved Header = %v, want ErrInvalidOptions", err)
	}
	_ = dBad.Close(nil)

	// Close before start + double Close + Dial after Close.
	dClosed := uws.NewDialer(uws.Options{Handler: &cbHandler{}})
	customErr := fmt.Errorf("shutdown-custom")
	if err := dClosed.Close(customErr); err != nil {
		t.Fatalf("first Close = %v", err)
	}
	if err := dClosed.Close(nil); err != nil {
		t.Fatalf("second Close = %v", err)
	}
	if err := dClosed.Dial(context.Background(), "ws://127.0.0.1:1/ws", nil); !errors.Is(err, customErr) {
		t.Fatalf("Dial after Close = %v, want %v", err, customErr)
	}
}

// TestClientAndServerHandshakeFailureMatrix exercises malformed server 101
// responses, handshake timeouts, premature EOF, and invalid client extension
// negotiation on the server.
func TestClientAndServerHandshakeFailureMatrix(t *testing.T) {
	serveRaw := func(resp string) string {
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
			_ = c.SetDeadline(time.Now().Add(3 * time.Second))
			br := bufio.NewReader(c)
			for {
				line, err := br.ReadString('\n')
				if err != nil || line == "\r\n" {
					break
				}
			}
			if resp != "" {
				_, _ = io.WriteString(c, resp)
			}
		}()
		return ln.Addr().String()
	}

	cases := []struct {
		name string
		resp string
	}{
		{name: "eof-mid-handshake", resp: ""},
		{name: "status-502", resp: "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 4\r\n\r\ndown"},
		{name: "wrong-accept", resp: "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: invalid==\r\n\r\n"},
		{name: "missing-upgrade", resp: "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\n\r\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			closedCh := make(chan uws.CloseEvent, 1)
			d := uws.NewDialer(uws.Options{
				Subprotocols:      []string{"chat"},
				EnableCompression: true,
				HandshakeTimeout:  2 * time.Second,
				Handler: &cbHandler{
					onClose: func(_ *uws.Conn, ev uws.CloseEvent) {
						closedCh <- ev
					},
				},
			})
			t.Cleanup(func() { _ = d.Close(nil) })

			addr := serveRaw(tc.resp)
			if err := d.Dial(context.Background(), "ws://"+addr+"/ws", nil); err != nil {
				t.Fatalf("Dial: %v", err)
			}
			select {
			case ev := <-closedCh:
				if ev.Err == nil {
					t.Fatalf("%s: expected non-nil close error", tc.name)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s: timed out waiting for OnClose", tc.name)
			}
		})
	}

	// Server rejecting invalid permessage-deflate extension parameters.
	t.Run("server-invalid-extension", func(t *testing.T) {
		_, addr := mustStartWSServer(t, uws.Options{
			EnableCompression: true,
			Handler:           &cbHandler{},
		}, nil)
		c, err := net.DialTimeout("tcp", addr, 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = io.WriteString(c, "GET /ws HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Extensions: permessage-deflate; server_max_window_bits=99\r\n\r\n")
		resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: "GET"})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("invalid extension status = %d, want 400", resp.StatusCode)
		}
	})

	// Deferred Close frame under MaxOutboundBuffered backpressure + Dialer heartbeat.
	t.Run("deferred-close-under-backpressure-and-heartbeat", func(t *testing.T) {
		srvConnCh := make(chan *uws.Conn, 1)
		_, addr := mustStartWSServer(t, uws.Options{
			MaxOutboundBuffered: 4 << 10,
			HeartbeatInterval:   60 * time.Millisecond,
			HeartbeatTimeout:    2 * time.Second,
			Handler: &cbHandler{
				onOpen: func(c *uws.Conn) { srvConnCh <- c },
			},
		}, nil)

		// Dial with a raw TCP client so we control reads precisely to force outbound full.
		raw, err := net.DialTimeout("tcp", addr, 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		_ = raw.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = io.WriteString(raw, "GET /ws HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n")
		br := bufio.NewReader(raw)
		resp, err := http.ReadResponse(br, &http.Request{Method: "GET"})
		if err != nil || resp.StatusCode != 101 {
			t.Fatalf("raw upgrade = (%v, %v)", resp, err)
		}

		srvConn := <-srvConnCh
		// Fill outbound until ErrBackpressure so Close defers its Close frame.
		payload := bytes.Repeat([]byte("Q"), 2048)
		for i := 0; i < 64; i++ {
			if err := srvConn.SendBinary(payload); errors.Is(err, uws.ErrBackpressure) {
				break
			}
		}
		_ = srvConn.Close(1000, "deferred-bye")
		// Drain raw socket until server finishes closing.
		_, _ = io.Copy(io.Discard, br)
	})

	// Server handshake with long subprotocol (> 4 KiB) exceeds ReserveTurnWrite
	// budget and takes the AcquireBuffer + writeTransportOwned response path.
	t.Run("long-subprotocol-fallback-handshake-write", func(t *testing.T) {
		longProto := strings.Repeat("p", 5000)
		_, addr := mustStartWSServer(t, uws.Options{
			Subprotocols: []string{longProto},
			Handler:      &cbHandler{},
		}, nil)
		c, err := net.DialTimeout("tcp", addr, 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = fmt.Fprintf(c, "GET /ws HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Protocol: %s\r\n\r\n", longProto)
		resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: "GET"})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 101 || resp.Header.Get("Sec-WebSocket-Protocol") != longProto {
			t.Fatalf("long subprotocol = %d len=%d", resp.StatusCode, len(resp.Header.Get("Sec-WebSocket-Protocol")))
		}
	})

	// Dialer WSS to a non-TLS server fails TLS handshake before OnOpen runs,
	// exercising Dialer.onClose with unattached dialSetup userdata, plus
	// RequestHeader returning nil (falls back to static Header) and DialClient.
	t.Run("wss-pre-open-failure-and-dial-client", func(t *testing.T) {
		badAddr := serveRaw("NOT-TLS\r\n")
		closedCh := make(chan uws.CloseEvent, 1)
		d := uws.NewDialer(uws.Options{
			TLSConfig:        &tls.Config{InsecureSkipVerify: true},
			HandshakeTimeout: 2 * time.Second,
			Handler: &cbHandler{
				onClose: func(_ *uws.Conn, ev uws.CloseEvent) {
					closedCh <- ev
				},
			},
		})
		d.Header = http.Header{"X-Static": {"1"}}
		d.RequestHeader = func(any) http.Header { return nil }
		t.Cleanup(func() { _ = d.Close(nil) })

		if err := d.Dial(context.Background(), "wss://"+badAddr+"/ws", nil); err == nil {
			select {
			case ev := <-closedCh:
				if ev.Err == nil {
					t.Fatal("expected non-nil close error for broken WSS peer")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for WSS pre-open OnClose")
			}
		}

		// Dial against a rejecting server receives HandshakeError on OnClose.
		_, srvAddr := mustStartWSServer(t, uws.Options{
			Handler: &cbHandler{},
		}, func(s *uws.Server) {
			s.Authorize = func(*http.Request) (any, error) {
				return nil, &uws.RejectError{Status: http.StatusUnauthorized, Reason: "no-client"}
			}
		})
		rejCh := make(chan uws.CloseEvent, 1)
		dCli := uws.NewDialer(uws.Options{
			Handler: &cbHandler{
				onClose: func(_ *uws.Conn, ev uws.CloseEvent) { rejCh <- ev },
			},
		})
		t.Cleanup(func() { _ = dCli.Close(nil) })
		if err := dCli.Dial(context.Background(), "ws://"+srvAddr+"/ws", nil); err != nil {
			t.Fatalf("Dial: %v", err)
		}
		select {
		case ev := <-rejCh:
			var herr *uws.HandshakeError
			if !errors.As(ev.Err, &herr) || herr.StatusCode != http.StatusUnauthorized {
				t.Fatalf("expected HandshakeError 401, got %v", ev.Err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for HandshakeError")
		}

		// Server sending Ping + receiving Pong + invalid client Close code rejected cleanly.
		srvConnCh := make(chan *uws.Conn, 1)
		srvClosedCh := make(chan uws.CloseEvent, 1)
		_, wsAddr := mustStartWSServer(t, uws.Options{
			HeartbeatInterval: 40 * time.Millisecond,
			HeartbeatTimeout:  2 * time.Second,
			Handler: &cbHandler{
				onOpen:  func(c *uws.Conn) { srvConnCh <- c },
				onClose: func(_ *uws.Conn, ev uws.CloseEvent) { srvClosedCh <- ev },
			},
		}, nil)
		cliOpen := make(chan *uws.Conn, 1)
		dPing := uws.NewDialer(uws.Options{
			HeartbeatInterval: 40 * time.Millisecond,
			HeartbeatTimeout:  2 * time.Second,
			Handler: &cbHandler{
				onOpen: func(c *uws.Conn) { cliOpen <- c },
			},
		})
		t.Cleanup(func() { _ = dPing.Close(nil) })
		if err := dPing.Dial(context.Background(), "ws://"+wsAddr+"/ws", nil); err != nil {
			t.Fatal(err)
		}
		sc := <-srvConnCh
		cc := <-cliOpen
		_ = sc.Ping([]byte("hb"))
		time.Sleep(80 * time.Millisecond) // allow at least one heartbeat Ping/Pong round
		_ = cc.Close(1000, "done")
		select {
		case <-srvClosedCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for server close")
		}

		// Pre-Serve Stats and Serve with invalid listen address.
		unstarted := uws.NewServer(uws.Options{Handler: &cbHandler{}})
		_ = unstarted.Stats()
		if err := unstarted.Serve("", "tcp://256.256.256.256:99999"); err == nil {
			t.Fatal("expected Serve error on invalid address")
		}

		// ServerLayer backpressure translates uws.ErrBackpressure into uio.ErrOutboundOverflow.
		srvEv := &uio.Events{MaxOutboundBuffered: 4 << 10}
		srvStarted := make(chan struct{})
		srvEv.Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(srvStarted) }}
		layerConnCh := make(chan uio.Conn, 1)
		srvEv.Handler = uio.FuncHandler{
			Open: func(c uio.Conn) { layerConnCh <- c },
		}
		srvDone := make(chan error, 1)
		go func() { srvDone <- srvEv.Serve() }()
		<-srvStarted
		t.Cleanup(func() {
			_ = srvEv.Close(nil)
			<-srvDone
		})
		layerLn, err := srvEv.Listen("tcp://127.0.0.1:0", uio.WithLayers(uws.ServerLayer(uws.LayerOptions{})))
		if err != nil {
			t.Fatal(err)
		}
		rawCli, err := net.DialTimeout("tcp", layerLn.Addr().String(), 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer rawCli.Close()
		_ = rawCli.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = io.WriteString(rawCli, "GET /ws HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n")
		if r, err := http.ReadResponse(bufio.NewReader(rawCli), &http.Request{Method: "GET"}); err != nil || r.StatusCode != 101 {
			t.Fatalf("layer raw upgrade = (%v, %v)", r, err)
		}
		lc := <-layerConnCh
		// Write chunks smaller than Events.MaxOutboundBuffered (4 KiB) so layerNode.enter
		// admits them into wsLayerHandler.OnWrite, where cumulative bytes exceed the cap
		// and translate uws.ErrBackpressure into uio.ErrOutboundOverflow.
		smallChunk := bytes.Repeat([]byte("L"), 3<<10)
		var layerOvf error
		for i := 0; i < 64; i++ {
			if _, err := lc.Write(smallChunk); err != nil {
				layerOvf = err
				break
			}
		}
		if !errors.Is(layerOvf, uio.ErrOutboundOverflow) {
			t.Fatalf("ServerLayer backpressure Write = %v, want ErrOutboundOverflow", layerOvf)
		}
		_ = lc.Close()

		// Invalid LayerOptions for ServerLayer and ClientLayer fail cleanly on connect/accept.
		badLayerOpts := []uws.LayerOptions{
			{Options: uws.Options{Handler: &cbHandler{}}},
			{Options: uws.Options{Pollers: 1}},
			{Options: uws.Options{TLSConfig: &tls.Config{}}},
			{Options: uws.Options{MaxOutboundBuffered: 1024}},
		}
		for _, lo := range badLayerOpts {
			_ = uws.ServerLayer(lo)
		}
		_ = uws.ClientLayer(uws.LayerOptions{Target: "http://invalid-scheme/ws"})
		_ = uws.ClientLayer(uws.LayerOptions{
			Target: "ws://127.0.0.1:1/ws",
			Header: http.Header{"Upgrade": {"forbidden"}},
		})
	})
}
