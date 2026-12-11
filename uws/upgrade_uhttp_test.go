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
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/uhttp"
	"github.com/urpc/uio/utls"
	"github.com/urpc/uio/uws"
)

type uhttpUpgradeCtxKey struct{}

func startUHTTPServer(t *testing.T, h uhttp.Handler, lopts ...uio.ListenOption) string {
	t.Helper()
	srv := uhttp.NewServer(uhttp.Options{Handler: h})
	done := make(chan error, 1)
	go func() { done <- srv.Serve() }()
	t.Cleanup(func() {
		_ = srv.Close()
		<-done
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		ln, err := srv.Listen("127.0.0.1:0", lopts...)
		if err == nil {
			return ln.Addr().String()
		}
		if time.Now().After(deadline) {
			t.Fatalf("Listen: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
}

func makeTestTLSConfig(t *testing.T) *tls.Config {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}},
	}
}

type upgradeCaptureHandler struct {
	onOpen    func(*uws.Conn)
	onMessage func(*uws.Conn, uws.Message)
}

func (h *upgradeCaptureHandler) OnOpen(c *uws.Conn) {
	if h.onOpen != nil {
		h.onOpen(c)
	}
}

func (h *upgradeCaptureHandler) OnMessage(c *uws.Conn, m uws.Message) {
	if h.onMessage != nil {
		h.onMessage(c, m)
	}
	_ = c.Send(m.Type(), m.Bytes())
}

func (*upgradeCaptureHandler) OnClose(*uws.Conn, uws.CloseEvent) {}

func writeMaskedTextFrame(t *testing.T, w io.Writer, payload string) {
	t.Helper()
	mask := []byte{0x11, 0x22, 0x33, 0x44}
	frame := []byte{0x81, byte(0x80 | len(payload))}
	frame = append(frame, mask...)
	for i := 0; i < len(payload); i++ {
		frame = append(frame, payload[i]^mask[i%4])
	}
	if _, err := w.Write(frame); err != nil {
		t.Fatalf("write frame: %v", err)
	}
}

func readUnmaskedTextFrame(t *testing.T, br *bufio.Reader) string {
	t.Helper()
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		t.Fatalf("read frame header: %v", err)
	}
	if hdr[0] != 0x81 || hdr[1]&0x80 != 0 {
		t.Fatalf("unexpected frame header: %x", hdr)
	}
	buf := make([]byte, hdr[1]&0x7f)
	if _, err := io.ReadFull(br, buf); err != nil {
		t.Fatalf("read frame payload: %v", err)
	}
	return string(buf)
}

// TestUpgradeUHTTPMiddlewareAndUserdata verifies that UpgradeUHTTP reads the
// post-middleware *uhttp.Request directly (preserving Header edits, StripPrefix
// URI.Path, PathValue, and Context), carries w.Header() into the 101 response
// without duplicating WS-managed headers, delivers WithUpgradeUserdata before
// OnOpen, and lazily builds Conn.Request() from the post-middleware request.
func TestUpgradeUHTTPMiddlewareAndUserdata(t *testing.T) {
	type sessionMeta struct {
		token     string
		realIP    string
		room      string
		path      string
		traceID   string
		subproto  string
		onOpenReq string
	}
	openCh := make(chan sessionMeta, 1)
	var msgReqWasNil atomic.Bool

	ws := uws.NewServer(uws.Options{
		Subprotocols: []string{"drpc.v1"},
		Handler: &upgradeCaptureHandler{
			onOpen: func(c *uws.Conn) {
				meta := c.Userdata().(*sessionMeta)
				req := c.Request()
				if req != nil {
					meta.onOpenReq = fmt.Sprintf("auth=%s|ip=%s|path=%s|q=%s|trace=%v",
						req.Header.Get("Authorization"),
						req.Header.Get("X-Real-Ip"),
						req.URL.Path,
						req.URL.RawQuery,
						req.Context().Value(uhttpUpgradeCtxKey{}),
					)
				}
				meta.subproto = c.Subprotocol()
				openCh <- *meta
			},
			onMessage: func(c *uws.Conn, _ uws.Message) {
				msgReqWasNil.Store(c.Request() == nil)
			},
		},
	})
	t.Cleanup(func() { _ = ws.Close(nil) })

	mux := uhttp.NewServeMux()
	mux.HandleFunc("GET /rooms/{room}", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		meta := &sessionMeta{
			token:   strings.Clone(r.Header.Get("Authorization")),
			realIP:  strings.Clone(r.Header.Get("X-Real-Ip")),
			room:    strings.Clone(r.PathValue("room")),
			path:    string(r.URI.Path),
			traceID: r.Context().Value(uhttpUpgradeCtxKey{}).(string),
		}
		if _, err := ws.UpgradeUHTTP(w, r, uws.WithUpgradeUserdata(meta)); err != nil {
			t.Errorf("UpgradeUHTTP unexpected error: %v", err)
		}
	})

	// Outer middleware modifies r.Header, r.Context, and w.Header before StripPrefix + mux.
	wrapped := uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		r.Header.Set("Authorization", "Bearer rewritten-by-middleware")
		r.Header.Set("X-Real-Ip", "10.20.30.40")
		// Also rewrite Sec-WebSocket-Protocol in middleware to prove UpgradeUHTTP
		// validates against r.Header instead of stale r.RawHead().
		r.Header.Set("Sec-WebSocket-Protocol", "drpc.v1")
		r.SetContext(context.WithValue(r.Context(), uhttpUpgradeCtxKey{}, "trace-99"))
		w.Header().Set("X-Request-Id", "req-777")
		w.Header().Add("Set-Cookie", "sid=xyz; Path=/")
		// Managed headers on w.Header() must be skipped to avoid duplicates in 101.
		w.Header().Set("Upgrade", "ignored-dup")
		uhttp.StripPrefix("/api", mux).ServeHTTP(w, r)
	})

	addr := startUHTTPServer(t, wrapped)

	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(c)

	fmt.Fprintf(c, "GET /api/rooms/alpha?mode=fast HTTP/1.1\r\n"+
		"Host: example.com\r\n"+
		"Upgrade: websocket\r\n"+
		"Connection: Upgrade\r\n"+
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n"+
		"Sec-WebSocket-Version: 13\r\n"+
		"Authorization: Bearer stale-wire-token\r\n\r\n")

	req, _ := http.NewRequest("GET", "http://example.com/api/rooms/alpha?mode=fast", nil)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		t.Fatalf("ReadResponse: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Request-Id"); got != "req-777" {
		t.Fatalf("101 X-Request-Id = %q, want req-777", got)
	}
	if got := resp.Header.Get("Set-Cookie"); got != "sid=xyz; Path=/" {
		t.Fatalf("101 Set-Cookie = %q, want sid=xyz; Path=/", got)
	}
	if got := resp.Header.Values("Upgrade"); len(got) != 1 || !strings.EqualFold(got[0], "websocket") {
		t.Fatalf("101 Upgrade headers = %v, want single websocket", got)
	}
	if got := resp.Header.Get("Sec-WebSocket-Protocol"); got != "drpc.v1" {
		t.Fatalf("101 Sec-WebSocket-Protocol = %q, want drpc.v1", got)
	}

	meta := <-openCh
	if meta.token != "Bearer rewritten-by-middleware" || meta.realIP != "10.20.30.40" ||
		meta.room != "alpha" || meta.path != "/rooms/alpha" || meta.traceID != "trace-99" ||
		meta.subproto != "drpc.v1" {
		t.Fatalf("unexpected OnOpen metadata: %+v", meta)
	}
	wantReq := "auth=Bearer rewritten-by-middleware|ip=10.20.30.40|path=/rooms/alpha|q=mode=fast|trace=trace-99"
	if meta.onOpenReq != wantReq {
		t.Fatalf("OnOpen Conn.Request() = %q, want %q", meta.onOpenReq, wantReq)
	}

	writeMaskedTextFrame(t, c, "hello-uhttp-ws")
	if got := readUnmaskedTextFrame(t, br); got != "hello-uhttp-ws" {
		t.Fatalf("echo = %q, want hello-uhttp-ws", got)
	}
	if !msgReqWasNil.Load() {
		t.Fatal("Conn.Request() was non-nil after OnOpen returned")
	}
}

// TestUpgradeUHTTPRejectionDoesNotHijack verifies that invalid RFC 6455
// headers, CheckOrigin failures, Authorize rejections, and closed servers are
// answered through uhttp.ResponseWriter before w.Hijack(), so outer middleware
// observes the true HTTP status code.
func TestUpgradeUHTTPRejectionDoesNotHijack(t *testing.T) {
	t.Run("bad_headers_and_origin_and_authorize", func(t *testing.T) {
		var observedStatus atomic.Int32
		ws := uws.NewServer(uws.Options{
			Handler: &upgradeCaptureHandler{},
		})
		ws.CheckOrigin = func(r *http.Request) bool {
			return r.Header.Get("Origin") == "https://allowed.example"
		}
		ws.Authorize = func(r *http.Request) (any, error) {
			if r.Header.Get("X-Auth") != "pass" {
				return nil, &uws.RejectError{
					Status: http.StatusForbidden,
					Reason: "nope",
					Header: http.Header{"X-Reject": {"1"}},
				}
			}
			return "auth-userdata", nil
		}
		t.Cleanup(func() { _ = ws.Close(nil) })

		h := uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			if r.Header.Get("X-Rewrite-Origin") == "1" {
				r.Header.Set("Origin", "https://allowed.example")
			}
			_, _ = ws.UpgradeUHTTP(w, r)
			observedStatus.Store(int32(w.Status()))
		})
		addr := startUHTTPServer(t, h)

		send := func(raw string) *http.Response {
			c, err := net.DialTimeout("tcp", addr, 2*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Close() })
			_ = c.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err := io.WriteString(c, raw); err != nil {
				t.Fatal(err)
			}
			req, _ := http.NewRequest("GET", "http://x/ws", nil)
			resp, err := http.ReadResponse(bufio.NewReader(c), req)
			if err != nil {
				t.Fatalf("ReadResponse: %v", err)
			}
			return resp
		}

		// 1. Missing Sec-WebSocket-Key -> 400 through uhttp.
		r1 := send("GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\n\r\n")
		_, _ = io.ReadAll(r1.Body)
		if r1.StatusCode != 400 || observedStatus.Load() != 400 {
			t.Fatalf("missing key: resp=%d observed=%d, want 400", r1.StatusCode, observedStatus.Load())
		}

		// 2. Origin rejected -> 400 through uhttp.
		r2 := send("GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\nOrigin: https://evil.example\r\n\r\n")
		_, _ = io.ReadAll(r2.Body)
		if r2.StatusCode != 400 || observedStatus.Load() != 400 {
			t.Fatalf("bad origin: resp=%d observed=%d, want 400", r2.StatusCode, observedStatus.Load())
		}

		// 3. Middleware rewrites Origin to allowed, but Authorize rejects -> 403 + custom header/reason.
		r3 := send("GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\nX-Rewrite-Origin: 1\r\n\r\n")
		body3, _ := io.ReadAll(r3.Body)
		if r3.StatusCode != 403 || observedStatus.Load() != 403 || r3.Header.Get("X-Reject") != "1" || string(body3) != "nope" {
			t.Fatalf("auth reject: status=%d observed=%d hdr=%q body=%q", r3.StatusCode, observedStatus.Load(), r3.Header.Get("X-Reject"), body3)
		}

		// 4. Closed server -> 500 through uhttp.
		_ = ws.Close(nil)
		r4 := send("GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\nX-Rewrite-Origin: 1\r\nX-Auth: pass\r\n\r\n")
		_, _ = io.ReadAll(r4.Body)
		if r4.StatusCode != 500 || observedStatus.Load() != 500 {
			t.Fatalf("closed server: resp=%d observed=%d, want 500", r4.StatusCode, observedStatus.Load())
		}
	})
}

// TestUpgradeUHTTPTLSAndUserdataPrecedence verifies wss:// TLS state propagation
// into ServeHTTP, Conn.Request().TLS, and Conn.TLSState(), as well as
// WithUpgradeUserdata and Authorize precedence (non-nil overrides, nil preserves)
// on both UpgradeUHTTP and UpgradeConn.
func TestUpgradeUHTTPTLSAndUserdataPrecedence(t *testing.T) {
	tlsCfg := makeTestTLSConfig(t)
	type openInfo struct {
		ud        any
		reqHasTLS bool
		connTLS   bool
	}
	infoCh := make(chan openInfo, 4)

	ws := uws.NewServer(uws.Options{
		Handler: &upgradeCaptureHandler{
			onOpen: func(c *uws.Conn) {
				_, hasConnTLS := c.TLSState()
				req := c.Request()
				infoCh <- openInfo{
					ud:        c.Userdata(),
					reqHasTLS: req != nil && req.TLS != nil && req.TLS.HandshakeComplete,
					connTLS:   hasConnTLS,
				}
			},
		},
	})
	ws.Authorize = func(r *http.Request) (any, error) {
		if v := r.Header.Get("X-Auth-Override"); v != "" {
			return v, nil
		}
		return nil, nil
	}
	t.Cleanup(func() { _ = ws.Close(nil) })

	var serveHTTPTLS atomic.Bool
	addr := startUHTTPServer(t, uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		if r.TLS() != nil && r.TLS().HandshakeComplete {
			serveHTTPTLS.Store(true)
		}
		if strings.HasPrefix(string(r.URI.Path), "/raw") {
			raw, err := w.Hijack()
			if err != nil {
				return
			}
			_, _ = ws.UpgradeConn(raw, r.RawHead(), uws.WithUpgradeUserdata("from-raw"))
			return
		}
		_, _ = ws.UpgradeUHTTP(w, r, uws.WithUpgradeUserdata("from-uhttp"))
	}), uio.WithLayers(utls.ServerLayer(utls.LayerOptions{TLSConfig: tlsCfg})))

	for _, tc := range []struct {
		path     string
		override string
		wantUD   string
	}{
		{"/uhttp-keep", "", "from-uhttp"},
		{"/uhttp-override", "auth-uhttp", "auth-uhttp"},
		{"/raw-keep", "", "from-raw"},
		{"/raw-override", "auth-raw", "auth-raw"},
	} {
		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", addr, &tls.Config{InsecureSkipVerify: true})
		if err != nil {
			t.Fatalf("%s tls.Dial: %v", tc.path, err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		br := bufio.NewReader(conn)

		extraHdr := ""
		if tc.override != "" {
			extraHdr = "X-Auth-Override: " + tc.override + "\r\n"
		}
		fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: localhost\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n%s\r\n", tc.path, extraHdr)
		req, _ := http.NewRequest("GET", "https://localhost"+tc.path, nil)
		resp, err := http.ReadResponse(br, req)
		if err != nil || resp.StatusCode != 101 {
			t.Fatalf("%s upgrade failed: resp=%v err=%v", tc.path, resp, err)
		}
		info := <-infoCh
		if info.ud != tc.wantUD || !info.reqHasTLS || !info.connTLS {
			t.Fatalf("%s OnOpen info = %+v, want ud=%q with TLS", tc.path, info, tc.wantUD)
		}
		writeMaskedTextFrame(t, conn, tc.wantUD)
		if got := readUnmaskedTextFrame(t, br); got != tc.wantUD {
			t.Fatalf("%s echo = %q, want %q", tc.path, got, tc.wantUD)
		}
	}
	if !serveHTTPTLS.Load() {
		t.Fatal("r.TLS() was nil inside ServeHTTP on wss://")
	}
}

// TestUpgradeUHTTPURLAndHostSemantics verifies that buildHTTPRequestFromUHTTP
// handles double-slash paths without authority confusion, decodes percent-encoded
// relative paths after StripPrefix("/api/", ...), honors RFC 9112 §3.3 Host
// precedence for absolute-form requests, and removes Host from req.Header.
func TestUpgradeUHTTPURLAndHostSemantics(t *testing.T) {
	type capturedReq struct {
		host       string
		hdrHost    string
		scheme     string
		urlHost    string
		path       string
		rawQuery   string
		requestURI string
	}
	capCh := make(chan capturedReq, 4)

	ws := uws.NewServer(uws.Options{
		Handler: &upgradeCaptureHandler{
			onOpen: func(c *uws.Conn) {
				req := c.Request()
				capCh <- capturedReq{
					host:       req.Host,
					hdrHost:    req.Header.Get("Host"),
					scheme:     req.URL.Scheme,
					urlHost:    req.URL.Host,
					path:       req.URL.Path,
					rawQuery:   req.URL.RawQuery,
					requestURI: req.RequestURI,
				}
			},
		},
	})
	t.Cleanup(func() { _ = ws.Close(nil) })

	h := uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		if strings.HasPrefix(string(r.URI.Path), "/api/") {
			uhttp.StripPrefix("/api/", uhttp.HandlerFunc(func(w2 uhttp.ResponseWriter, r2 *uhttp.Request) {
				_, _ = ws.UpgradeUHTTP(w2, r2)
			})).ServeHTTP(w, r)
			return
		}
		_, _ = ws.UpgradeUHTTP(w, r)
	})
	addr := startUHTTPServer(t, h)

	cases := []struct {
		name    string
		target  string
		hostHdr string
		want    capturedReq
	}{
		{
			name:    "double_slash_origin_form",
			target:  "//evil.example/ws?a=1",
			hostHdr: "good.example",
			want: capturedReq{
				host:       "good.example",
				hdrHost:    "",
				scheme:     "",
				urlHost:    "",
				path:       "//evil.example/ws",
				rawQuery:   "a=1",
				requestURI: "//evil.example/ws?a=1",
			},
		},
		{
			name:    "strip_prefix_trailing_slash_percent_encoded",
			target:  "/api/room%201?k=v",
			hostHdr: "example.com",
			want: capturedReq{
				host:       "example.com",
				hdrHost:    "",
				scheme:     "",
				urlHost:    "",
				path:       "room 1",
				rawQuery:   "k=v",
				requestURI: "room%201?k=v",
			},
		},
		{
			name:    "absolute_form_host_precedence",
			target:  "http://target.example/ws?x=1",
			hostHdr: "proxy.example",
			want: capturedReq{
				host:       "target.example",
				hdrHost:    "",
				scheme:     "http",
				urlHost:    "target.example",
				path:       "/ws",
				rawQuery:   "x=1",
				requestURI: "http://target.example/ws?x=1",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := net.DialTimeout("tcp", addr, 2*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Close() })
			_ = c.SetDeadline(time.Now().Add(5 * time.Second))
			br := bufio.NewReader(c)

			fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n", tc.target, tc.hostHdr)
			req, _ := http.NewRequest("GET", "http://example.com/", nil)
			resp, err := http.ReadResponse(br, req)
			if err != nil || resp.StatusCode != 101 {
				t.Fatalf("upgrade failed: resp=%v err=%v", resp, err)
			}
			got := <-capCh
			if got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestUpgradeUHTTPEarlyFrameCompressionAndHeaderSanitization verifies:
// 1) WebSocket frames arriving in the same TCP packet as the upgrade request are delivered;
// 2) permessage-deflate negotiation works while skipping duplicate Sec-WebSocket-Extensions on w.Header();
// 3) control characters / CRLF injection attempts in w.Header() are filtered out.
func TestUpgradeUHTTPEarlyFrameCompressionAndHeaderSanitization(t *testing.T) {
	ws := uws.NewServer(uws.Options{
		EnableCompression: true,
		Handler:           &upgradeCaptureHandler{},
	})
	t.Cleanup(func() { _ = ws.Close(nil) })

	addr := startUHTTPServer(t, uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		w.Header().Set("X-Safe", "ok-value")
		w.Header().Set("X-Injected", "bad\r\nX-Evil: 1")
		w.Header().Set("X-Control", "bad\x01val")
		w.Header().Set("Sec-WebSocket-Extensions", "bogus-dup")
		_, _ = ws.UpgradeUHTTP(w, r)
	}))

	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(c)

	// Bundle upgrade request + masked text frame in a single write (no compression
	// offered on first sub-check so we can read the unmasked frame directly).
	mask := []byte{0x11, 0x22, 0x33, 0x44}
	payload := "early-frame-hello"
	frame := []byte{0x81, byte(0x80 | len(payload))}
	frame = append(frame, mask...)
	for i := range len(payload) {
		frame = append(frame, payload[i]^mask[i%4])
	}
	reqBytes := append([]byte("GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n"), frame...)
	if _, err := c.Write(reqBytes); err != nil {
		t.Fatal(err)
	}
	dummyReq, _ := http.NewRequest("GET", "http://x/ws", nil)
	resp, err := http.ReadResponse(br, dummyReq)
	if err != nil || resp.StatusCode != 101 {
		t.Fatalf("early frame upgrade failed: resp=%v err=%v", resp, err)
	}
	if resp.Header.Get("X-Safe") != "ok-value" || resp.Header.Get("X-Injected") != "" || resp.Header.Get("X-Evil") != "" || resp.Header.Get("X-Control") != "" {
		t.Fatalf("unexpected sanitized 101 headers: %v", resp.Header)
	}
	if got := readUnmaskedTextFrame(t, br); got != payload {
		t.Fatalf("early frame echo = %q, want %q", got, payload)
	}

	// Second connection negotiates permessage-deflate and verifies Sec-WebSocket-Extensions
	// is emitted only once (ignoring bogus-dup preset on w.Header()).
	c2, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c2.Close() })
	_ = c2.SetDeadline(time.Now().Add(5 * time.Second))
	br2 := bufio.NewReader(c2)
	fmt.Fprintf(c2, "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Extensions: permessage-deflate\r\n\r\n")
	resp2, err := http.ReadResponse(br2, dummyReq)
	if err != nil || resp2.StatusCode != 101 {
		t.Fatalf("deflate upgrade failed: resp=%v err=%v", resp2, err)
	}
	exts := resp2.Header.Values("Sec-WebSocket-Extensions")
	if len(exts) != 1 || !strings.Contains(exts[0], "permessage-deflate") {
		t.Fatalf("Sec-WebSocket-Extensions = %v, want single permessage-deflate", exts)
	}
}

// TestUpgradeUHTTPRFC6455RejectMatrixAndHijackErrors covers RFC 6455 rejection
// cases, preset Transfer-Encoding cleanup on rejection, and post-Write / double-Hijack
// safety when w.Hijack() fails.
func TestUpgradeUHTTPRFC6455RejectMatrixAndHijackErrors(t *testing.T) {
	ws := uws.NewServer(uws.Options{Handler: &upgradeCaptureHandler{}})
	t.Cleanup(func() { _ = ws.Close(nil) })

	var doubleUpgradeStatus atomic.Int32
	addr := startUHTTPServer(t, uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		switch string(r.URI.Path) {
		case "/already-wrote":
			w.WriteHeader(uhttp.StatusOK)
			_, _ = w.WriteString("partial")
			if _, err := ws.UpgradeUHTTP(w, r); err == nil {
				t.Errorf("UpgradeUHTTP succeeded after Write")
			}
		case "/double-upgrade":
			if _, err := ws.UpgradeUHTTP(w, r); err != nil {
				t.Errorf("first UpgradeUHTTP failed: %v", err)
				return
			}
			if _, err := ws.UpgradeUHTTP(w, r); err == nil {
				t.Errorf("second UpgradeUHTTP unexpectedly succeeded")
			}
			doubleUpgradeStatus.Store(int32(w.Status()))
		case "/preset-te":
			w.Header().Set("Transfer-Encoding", "chunked")
			_, _ = ws.UpgradeUHTTP(w, r)
		default:
			_, _ = ws.UpgradeUHTTP(w, r)
		}
	}))

	sendRaw := func(raw string) *http.Response {
		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.WriteString(c, raw); err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest("GET", "http://x/ws", nil)
		resp, err := http.ReadResponse(bufio.NewReader(c), req)
		if err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		return resp
	}

	rejectCases := []struct {
		name string
		raw  string
	}{
		{"post_method", "POST /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n"},
		{"http_1_0", "GET /ws HTTP/1.0\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n"},
		{"non_zero_body", "GET /ws HTTP/1.1\r\nHost: x\r\nContent-Length: 4\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\nabcd"},
		{"chunked_body", "GET /ws HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n0\r\n\r\n"},
		{"expect_header", "GET /ws HTTP/1.1\r\nHost: x\r\nExpect: 100-continue\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n"},
		{"duplicate_key", "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n"},
		{"duplicate_version", "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Version: 13\r\n\r\n"},
		{"bad_version", "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 12\r\n\r\n"},
		{"bad_key", "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: not-base64\r\nSec-WebSocket-Version: 13\r\n\r\n"},
		{"bad_subprotocol_token", "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Protocol: bad proto\r\n\r\n"},
		{"preset_te_cleared_on_reject", "GET /preset-te HTTP/1.1\r\nHost: x\r\n\r\n"},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			resp := sendRaw(tc.raw)
			_, _ = io.ReadAll(resp.Body)
			if resp.StatusCode != 400 {
				t.Fatalf("%s: status = %d, want 400", tc.name, resp.StatusCode)
			}
			if tc.name == "preset_te_cleared_on_reject" && len(resp.TransferEncoding) != 0 {
				t.Fatalf("preset Transfer-Encoding leaked on rejection: %v", resp.TransferEncoding)
			}
		})
	}

	t.Run("already_wrote_preserves_body", func(t *testing.T) {
		resp := sendRaw("GET /already-wrote HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 || string(body) != "partial" {
			t.Fatalf("status=%d body=%q, want 200 \"partial\"", resp.StatusCode, body)
		}
	})

	t.Run("double_upgrade_does_not_corrupt_stream", func(t *testing.T) {
		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		br := bufio.NewReader(c)

		fmt.Fprintf(c, "GET /double-upgrade HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
		req, _ := http.NewRequest("GET", "http://x/double-upgrade", nil)
		resp, err := http.ReadResponse(br, req)
		if err != nil || resp.StatusCode != 101 {
			t.Fatalf("double-upgrade status=%v err=%v", resp, err)
		}
		writeMaskedTextFrame(t, c, "still-clean")
		if got := readUnmaskedTextFrame(t, br); got != "still-clean" {
			t.Fatalf("echo after double UpgradeUHTTP = %q, want still-clean", got)
		}
		if got := doubleUpgradeStatus.Load(); got != 0 {
			t.Fatalf("w.Status() after double UpgradeUHTTP = %d, want 0", got)
		}
	})

	t.Run("mixed_case_reject_headers_and_preset_status_guarded", func(t *testing.T) {
		ws2 := uws.NewServer(uws.Options{Handler: &upgradeCaptureHandler{}})
		ws2.Authorize = func(*http.Request) (any, error) {
			return nil, &uws.RejectError{
				Status: http.StatusForbidden,
				Reason: "denied",
				Header: http.Header{
					"x-dup": {"a"},
					"X-Dup": {"b"},
				},
			}
		}
		t.Cleanup(func() { _ = ws2.Close(nil) })

		addr2 := startUHTTPServer(t, uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			if string(r.URI.Path) == "/preset-status" {
				w.WriteHeader(http.StatusAccepted)
				_, _ = ws2.UpgradeUHTTP(w, r)
				return
			}
			_, _ = ws2.UpgradeUHTTP(w, r)
		}))

		sendTo := func(target, raw string) *http.Response {
			c, err := net.DialTimeout("tcp", target, 2*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Close() })
			_ = c.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err := io.WriteString(c, raw); err != nil {
				t.Fatal(err)
			}
			req, _ := http.NewRequest("GET", "http://x/", nil)
			resp, err := http.ReadResponse(bufio.NewReader(c), req)
			if err != nil {
				t.Fatalf("ReadResponse: %v", err)
			}
			return resp
		}

		rDup := sendTo(addr2, "GET /dup HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
		_, _ = io.ReadAll(rDup.Body)
		vals := rDup.Header.Values("X-Dup")
		if rDup.StatusCode != 403 || len(vals) != 2 {
			t.Fatalf("mixed-case reject headers: status=%d X-Dup=%v, want 403 and 2 values", rDup.StatusCode, vals)
		}

		rPreset := sendTo(addr2, "GET /preset-status HTTP/1.1\r\nHost: x\r\n\r\n")
		bodyPreset, _ := io.ReadAll(rPreset.Body)
		if rPreset.StatusCode != http.StatusAccepted || len(bodyPreset) != 0 {
			t.Fatalf("preset status: status=%d body=%q, want 202 empty body", rPreset.StatusCode, bodyPreset)
		}
	})
}

// TestUpgradeUHTTPOnOpenPanicClosesConnAndReclaimsStats verifies that if
// Handler.OnOpen panics during UpgradeUHTTP, finishUpgradeConn closes raw and
// reclaims uws active connection accounting instead of leaving a zombie socket.
func TestUpgradeUHTTPOnOpenPanicClosesConnAndReclaimsStats(t *testing.T) {
	ws := uws.NewServer(uws.Options{
		Handler: &upgradeCaptureHandler{
			onOpen: func(*uws.Conn) {
				panic("onopen boom")
			},
		},
	})
	t.Cleanup(func() { _ = ws.Close(nil) })

	addr := startUHTTPServer(t, uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		_, _ = ws.UpgradeUHTTP(w, r)
	}))

	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	br := bufio.NewReader(c)

	fmt.Fprintf(c, "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
	req, _ := http.NewRequest("GET", "http://x/ws", nil)
	resp, err := http.ReadResponse(br, req)
	if err != nil || resp.StatusCode != 101 {
		t.Fatalf("status=%v err=%v", resp, err)
	}
	// After OnOpen panics, the server must close the TCP connection promptly.
	buf := make([]byte, 16)
	if _, err := br.Read(buf); err == nil {
		t.Fatal("expected server to close connection after OnOpen panic")
	}

	deadline := time.Now().Add(2 * time.Second)
	for ws.Stats().ActiveConnections != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("uws ActiveConnections = %d after OnOpen panic, want 0", ws.Stats().ActiveConnections)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestUpgradeUHTTPSlowOnOpenShortHeartbeatStartsAfterHandoff verifies that
// beginHeartbeat runs after upgradeDriver is installed on raw, so a slow OnOpen
// exceeding HeartbeatInterval never drops the first heartbeat timer on *httpConn.
func TestUpgradeUHTTPSlowOnOpenShortHeartbeatStartsAfterHandoff(t *testing.T) {
	ws := uws.NewServer(uws.Options{
		Handler: &upgradeCaptureHandler{
			onOpen: func(*uws.Conn) {
				time.Sleep(120 * time.Millisecond)
			},
		},
		HeartbeatInterval: 60 * time.Millisecond,
		HeartbeatTimeout:  300 * time.Millisecond,
	})
	t.Cleanup(func() { _ = ws.Close(nil) })

	addr := startUHTTPServer(t, uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		_, _ = ws.UpgradeUHTTP(w, r)
	}))

	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	br := bufio.NewReader(c)

	fmt.Fprintf(c, "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
	req, _ := http.NewRequest("GET", "http://x/ws", nil)
	resp, err := http.ReadResponse(br, req)
	if err != nil || resp.StatusCode != 101 {
		t.Fatalf("status=%v err=%v", resp, err)
	}
	// Expect a WebSocket Ping frame (opcode 0x9, FIN=1 -> 0x89) promptly after OnOpen completes.
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		t.Fatalf("waiting for server heartbeat ping: %v", err)
	}
	if hdr[0] != 0x89 {
		t.Fatalf("first frame opcode byte = 0x%x, want 0x89 (Ping)", hdr[0])
	}
}

type asyncUpgradeExec struct{}

func (asyncUpgradeExec) Submit(task uio.IOTask) bool {
	go task.RunTask()
	return true
}

func (asyncUpgradeExec) SubmitBatch(tasks []uio.IOTask) int {
	for _, task := range tasks {
		go task.RunTask()
	}
	return len(tasks)
}

func TestAsyncTLSUpgradeUHTTPConcurrentDisconnectNoDataRace(t *testing.T) {
	tlsCfg := makeTestTLSConfig(t)
	for _, earlyFrame := range []bool{false, true} {
		name := "plain_layer_node"
		if earlyFrame {
			name = "hijack_prefix_conn"
		}
		t.Run(name, func(t *testing.T) {
			const workers = 8
			openChs := make([]chan chan struct{}, workers)
			closedChs := make([]chan struct{}, workers)
			for i := range workers {
				openChs[i] = make(chan chan struct{}, 4)
				closedChs[i] = make(chan struct{}, 4)
			}
			ws := uws.NewServer(uws.Options{
				Handler: &cbHandler{
					onOpen: func(c *uws.Conn) {
						idx := c.Userdata().(int)
						rel := make(chan struct{})
						openChs[idx] <- rel
						<-rel
					},
					onClose: func(c *uws.Conn, _ uws.CloseEvent) {
						idx := c.Userdata().(int)
						closedChs[idx] <- struct{}{}
					},
				},
			})
			t.Cleanup(func() { _ = ws.Close(nil) })

			srv := uhttp.NewServer(uhttp.Options{
				MaxOutboundBuffered: 64 << 10,
				Executor:            asyncUpgradeExec{},
				Handler: uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
					idx := int(r.URI.RawQuery[0] - '0')
					_, _ = ws.UpgradeUHTTP(w, r, uws.WithUpgradeUserdata(idx))
				}),
			})
			done := make(chan error, 1)
			go func() { done <- srv.Serve() }()
			t.Cleanup(func() {
				_ = srv.Close()
				<-done
			})

			var addr string
			deadline := time.Now().Add(5 * time.Second)
			for {
				ln, err := srv.Listen("127.0.0.1:0", uio.WithLayers(utls.ServerLayer(utls.LayerOptions{TLSConfig: tlsCfg})))
				if err == nil {
					addr = ln.Addr().String()
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("Listen: %v", err)
				}
				time.Sleep(time.Millisecond)
			}

			var wg sync.WaitGroup
			for wIdx := range workers {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					reqBytes := fmt.Sprintf("GET /ws?%d HTTP/1.1\r\nHost: localhost\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n", idx)
					if earlyFrame {
						// Masked 2-byte text frame ("hi") pipelined behind the HTTP upgrade
						// forces w.Hijack() to return *hijackPrefixConn wrapping *layerNode,
						// and leaves decrypted bytes in layerNode's delivery buffer.
						reqBytes += "\x81\x82\x01\x02\x03\x04\x69\x6b"
					}
					for range 16 {
						rawTCP, err := net.DialTimeout("tcp", addr, 2*time.Second)
						if err != nil {
							t.Errorf("Dial: %v", err)
							return
						}
						cli := tls.Client(rawTCP, &tls.Config{InsecureSkipVerify: true})
						_ = cli.SetDeadline(time.Now().Add(2 * time.Second))
						if _, err := io.WriteString(cli, reqBytes); err != nil {
							_ = rawTCP.Close()
							t.Errorf("WriteString: %v", err)
							return
						}
						var rel chan struct{}
						select {
						case rel = <-openChs[idx]:
						case <-time.After(2 * time.Second):
							_ = rawTCP.Close()
							t.Errorf("worker %d timed out waiting for OnOpen", idx)
							return
						}
						// Send TLS close_notify first so utls processes it on a turn
						// and sets layerNode.ended = true while OnOpen is still paused.
						_ = cli.CloseWrite()
						time.Sleep(100 * time.Microsecond)
						if tc, ok := rawTCP.(*net.TCPConn); ok {
							_ = tc.SetLinger(0)
						}
						// Now race stack.closed -> releaseDelivery() on the turn against
						// finishUpgradeConn resuming off-turn after OnOpen returns.
						close(rel)
						_ = rawTCP.Close()
						select {
						case <-closedChs[idx]:
						case <-time.After(2 * time.Second):
							t.Errorf("worker %d timed out waiting for OnClose after concurrent disconnect", idx)
							return
						}
					}
				}(wIdx)
			}
			wg.Wait()
		})
	}
}
