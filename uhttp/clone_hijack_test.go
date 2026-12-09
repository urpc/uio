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

package uhttp_test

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
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/uhttp"
	"github.com/urpc/uio/utls"
)

type cloneCtxKey struct{}

func selfSignedTLSConfig(t *testing.T) *tls.Config {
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

// TestRequestCloneDetachesFromPooledBuffers verifies that Request.Clone deep-copies
// URI, headers, path params, and TLS state into independent memory so heavy
// subsequent pool reuse cannot mutate or race with the cloned request.
func TestRequestCloneDetachesFromPooledBuffers(t *testing.T) {
	clonedCh := make(chan *uhttp.Request, 1)
	mux := uhttp.NewServeMux()
	mux.HandleFunc("GET /rooms/{id}", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		r.Header.Set("X-Middleware", "rewritten-value")
		ctx := context.WithValue(context.WithoutCancel(r.Context()), cloneCtxKey{}, "ctx-val")
		cloned := r.Clone(ctx)
		select {
		case clonedCh <- cloned:
		default:
		}
		_, _ = w.WriteString("ok")
	})
	mux.HandleFunc("GET /churn", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		_, _ = w.WriteString("churn")
	})

	addr := startServer(t, uhttp.StripPrefix("/api", mux), uhttp.Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET /api/rooms/room-42?token=alpha HTTP/1.1\r\nHost: example.com\r\nX-Origin-Tok: secret-123\r\n\r\n")
	resp := readResp(t, br, "GET")
	_, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	cloned := <-clonedCh

	// Churn the same keep-alive connection and fresh connections heavily to
	// force asyncPool recycling and head-buffer overwrite.
	for i := range 64 {
		fmt.Fprintf(c, "GET /api/churn?pad=%s HTTP/1.1\r\nHost: other.invalid\r\nX-Origin-Tok: %s\r\n\r\n",
			strings.Repeat("Z", 128), fmt.Sprintf("overwrite-%04d", i))
		r2 := readResp(t, br, "GET")
		_, _ = io.ReadAll(r2.Body)
		if r2.StatusCode != 200 {
			t.Fatalf("churn %d status = %d", i, r2.StatusCode)
		}
	}

	if cloned.Method != uhttp.MethodGet {
		t.Fatalf("cloned Method = %q", cloned.Method)
	}
	if string(cloned.URI.Path) != "/rooms/room-42" {
		t.Fatalf("cloned URI.Path = %q, want /rooms/room-42", cloned.URI.Path)
	}
	if string(cloned.URI.RawQuery) != "token=alpha" {
		t.Fatalf("cloned URI.RawQuery = %q, want token=alpha", cloned.URI.RawQuery)
	}
	if got := cloned.PathValue("id"); got != "room-42" {
		t.Fatalf("cloned PathValue(id) = %q, want room-42", got)
	}
	if got := cloned.Header.Get("X-Origin-Tok"); got != "secret-123" {
		t.Fatalf("cloned X-Origin-Tok = %q, want secret-123", got)
	}
	if got := cloned.Header.Get("X-Middleware"); got != "rewritten-value" {
		t.Fatalf("cloned X-Middleware = %q, want rewritten-value", got)
	}
	if got, _ := cloned.Context().Value(cloneCtxKey{}).(string); got != "ctx-val" {
		t.Fatalf("cloned context value = %q, want ctx-val", got)
	}
	if cloned.RawHead() != nil {
		t.Fatalf("cloned RawHead = %q, want nil", cloned.RawHead())
	}

	// Clone(nil) must panic like net/http.Request.Clone(nil).
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("Clone(nil) did not panic")
			}
		}()
		_ = cloned.Clone(nil)
	}()
}

// TestRequestClonePreservesTLS verifies that Request.Clone snapshots TLS state
// so TLS() remains non-nil after the handler finishes.
func TestRequestClonePreservesTLS(t *testing.T) {
	tlsCfg := selfSignedTLSConfig(t)
	clonedCh := make(chan *uhttp.Request, 1)
	srv := uhttp.NewServer(uhttp.Options{
		Handler: uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			clonedCh <- r.Clone(context.Background())
			_, _ = w.WriteString("tls-ok")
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
			t.Fatalf("Listen TLS: %v", err)
		}
		time.Sleep(time.Millisecond)
	}

	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", addr, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatalf("tls.Dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(conn, "GET /tls HTTP/1.1\r\nHost: localhost\r\n\r\n")
	resp := readResp(t, bufio.NewReader(conn), "GET")
	_, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	cloned := <-clonedCh
	if cloned.TLS() == nil || !cloned.TLS().HandshakeComplete {
		t.Fatalf("cloned.TLS() = %v, want completed TLS state", cloned.TLS())
	}
	// Verify TLS state was copied by value (mutating clone must not affect another clone).
	origName := cloned.TLS().ServerName
	cloned.TLS().ServerName = "mutated.example"
	if cloned.Clone(context.Background()).TLS().ServerName != "mutated.example" {
		t.Fatal("second clone did not copy mutated ServerName")
	}
	cloned.TLS().ServerName = origName
}

// TestHijackRetainsRequestStringsAcrossSubsequentTraffic verifies that once a
// handler calls Hijack, uhttp retires that request's head buffer to GC instead
// of recycling it to asyncPool, so uncloned Header/PathValue/URI strings
// retained by an upgraded connection are never overwritten by later HTTP
// requests.
func TestHijackRetainsRequestStringsAcrossSubsequentTraffic(t *testing.T) {
	type retained struct {
		req   *uhttp.Request
		token string
		room  string
		raw   string
	}
	retainedCh := make(chan retained, 1)
	hijackedConns := make(chan uio.Conn, 1)

	mux := uhttp.NewServeMux()
	mux.HandleFunc("GET /ws/{room}", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		rawConn, err := w.Hijack()
		if err != nil {
			return
		}
		// Intentionally retain uncloned strings and r itself across ServeHTTP return.
		retainedCh <- retained{
			req:   r,
			token: r.Header.Get("Authorization"),
			room:  r.PathValue("room"),
			raw:   string(r.URI.Raw),
		}
		_, _ = rawConn.Write([]byte("HTTP/1.1 101 Switching Protocols\r\n\r\n"))
		hijackedConns <- rawConn
	})
	mux.HandleFunc("GET /churn", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		_, _ = w.WriteString("ok")
	})

	addr := startServer(t, mux, uhttp.Options{})

	// 1. Hijack one connection.
	hc, hbr := dial(t, addr)
	fmt.Fprintf(hc, "GET /ws/lobby-99?k=v HTTP/1.1\r\nHost: example.com\r\nAuthorization: Bearer keep-me-intact-token\r\n\r\n")
	hresp := readResp(t, hbr, "GET")
	if hresp.StatusCode != 101 {
		t.Fatalf("hijack status = %d, want 101", hresp.StatusCode)
	}
	ret := <-retainedCh
	rawConn := <-hijackedConns
	t.Cleanup(func() { _ = rawConn.Close() })

	// 2. Churn the server with many fresh HTTP requests carrying large headers
	// so any recycled asyncState/head buffer would be overwritten immediately.
	for i := range 100 {
		c, br := dial(t, addr)
		fmt.Fprintf(c, "GET /churn?n=%d HTTP/1.1\r\nHost: overwrite.invalid\r\nAuthorization: Bearer %s\r\nX-Pad: %s\r\n\r\n",
			i, strings.Repeat("X", 64), strings.Repeat("Y", 256))
		resp := readResp(t, br, "GET")
		_, _ = io.ReadAll(resp.Body)
		_ = c.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("churn %d status = %d", i, resp.StatusCode)
		}
	}

	// 3. Verify all uncloned strings and the hijacked Request remain intact.
	if ret.token != "Bearer keep-me-intact-token" {
		t.Fatalf("retained token corrupted = %q", ret.token)
	}
	if ret.room != "lobby-99" {
		t.Fatalf("retained room corrupted = %q", ret.room)
	}
	if ret.req.Header.Get("Authorization") != "Bearer keep-me-intact-token" {
		t.Fatalf("retained req Authorization = %q", ret.req.Header.Get("Authorization"))
	}
	if ret.req.PathValue("room") != "lobby-99" {
		t.Fatalf("retained req PathValue(room) = %q", ret.req.PathValue("room"))
	}
	if ret.req.TLS() != nil {
		t.Fatalf("plain hijacked req.TLS() = %v, want nil", ret.req.TLS())
	}
}

// TestRequestCloneEdgeCases covers chunked Trailer cloning (before vs after body
// drain), >8 ServeMux path parameters (extraParams overflow), and chained
// Clone/WithContext calls preserving TLS and PathValue state.
func TestRequestCloneEdgeCases(t *testing.T) {
	t.Run("chunked_trailer_before_and_after_drain", func(t *testing.T) {
		beforeCh := make(chan *uhttp.Request, 1)
		afterCh := make(chan *uhttp.Request, 1)

		addr := startServer(t, uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			if string(r.URI.Path) == "/churn" {
				_, _ = w.WriteString("ok")
				return
			}
			// Clone before draining chunked body: must not race with trailer population.
			beforeCh <- r.Clone(context.Background())
			_, _ = io.Copy(io.Discard, r.Body)
			// Clone after draining: Trailer must be deep-copied.
			afterCh <- r.Clone(context.Background())
			_, _ = w.WriteString("done")
		}), uhttp.Options{})

		c, br := dial(t, addr)
		fmt.Fprintf(c, "POST /chunked HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\nTrailer: X-Checksum\r\n\r\n5\r\nhello\r\n0\r\nX-Checksum: sha256-abc123\r\n\r\n")
		resp := readResp(t, br, "POST")
		_, _ = io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}

		before := <-beforeCh
		after := <-afterCh

		// Churn the keep-alive connection heavily to overwrite pooled buffers.
		for i := range 32 {
			fmt.Fprintf(c, "GET /churn?i=%d HTTP/1.1\r\nHost: x\r\nX-Pad: %s\r\n\r\n", i, strings.Repeat("Q", 256))
			r2 := readResp(t, br, "GET")
			_, _ = io.ReadAll(r2.Body)
		}

		if got := before.Trailer.Get("X-Checksum"); got != "" {
			t.Fatalf("before-drain Clone Trailer = %q, want empty", got)
		}
		if got := after.Trailer.Get("X-Checksum"); got != "sha256-abc123" {
			t.Fatalf("after-drain Clone Trailer = %q, want sha256-abc123", got)
		}
	})

	t.Run("extra_path_params_and_chained_clone_with_tls", func(t *testing.T) {
		tlsCfg := selfSignedTLSConfig(t)
		clonedCh := make(chan *uhttp.Request, 1)
		mux := uhttp.NewServeMux()
		mux.HandleFunc("GET /{p1}/{p2}/{p3}/{p4}/{p5}/{p6}/{p7}/{p8}/{p9}/{p10}", func(w uhttp.ResponseWriter, r *uhttp.Request) {
			c1 := r.Clone(context.WithValue(context.Background(), cloneCtxKey{}, "v1"))
			c2 := c1.WithContext(context.WithValue(c1.Context(), cloneCtxKey{}, "v2"))
			c3 := c2.Clone(c2.Context())
			clonedCh <- c3
			_, _ = w.WriteString("ok")
		})
		srv := uhttp.NewServer(uhttp.Options{Handler: mux})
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
				t.Fatalf("Listen TLS: %v", err)
			}
			time.Sleep(time.Millisecond)
		}

		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", addr, &tls.Config{InsecureSkipVerify: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		fmt.Fprintf(conn, "GET /a1/a2/a3/a4/a5/a6/a7/a8/a9/a10 HTTP/1.1\r\nHost: localhost\r\n\r\n")
		resp := readResp(t, bufio.NewReader(conn), "GET")
		_, _ = io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}

		got := <-clonedCh
		if got.PathValue("p1") != "a1" || got.PathValue("p9") != "a9" || got.PathValue("p10") != "a10" {
			t.Fatalf("extra params = (%q, %q, %q)", got.PathValue("p1"), got.PathValue("p9"), got.PathValue("p10"))
		}
		if got.TLS() == nil || !got.TLS().HandshakeComplete {
			t.Fatalf("chained Clone lost TLS state: %v", got.TLS())
		}
		if v, _ := got.Context().Value(cloneCtxKey{}).(string); v != "v2" {
			t.Fatalf("chained Clone ctx value = %q, want v2", v)
		}
	})
}

// TestHijackRetirementAllPaths verifies head-buffer retirement and post-hijack
// ResponseWriter safety across SwitchProtocols, Hijack+panic (abortRun), and
// streaming-body Hijack (finalizeAsync/onClose).
func TestHijackRetirementAllPaths(t *testing.T) {
	type captured struct {
		token    string
		postErr  error
		postStat int
		raw      uio.Conn
	}
	capCh := make(chan captured, 4)

	addr := startServer(t, uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		switch string(r.URI.Path) {
		case "/switch":
			raw, err := w.SwitchProtocols("custom-proto")
			if err != nil {
				return
			}
			tok := r.Header.Get("X-Token")
			w.WriteHeader(uhttp.StatusInternalError)
			_, postErr := w.WriteString("must-not-write")
			capCh <- captured{token: tok, postErr: postErr, postStat: w.Status(), raw: raw}
		case "/hijack-panic":
			raw, err := w.Hijack()
			if err != nil {
				return
			}
			tok := r.Header.Get("X-Token")
			_, _ = raw.Write([]byte("HTTP/1.1 101 Switching Protocols\r\n\r\n"))
			capCh <- captured{token: tok, raw: raw}
			panic("boom after hijack")
		case "/stream-hijack-unread":
			// Unread streaming body must be rejected so Hijack cannot race with onAsyncRead.
			if _, err := w.Hijack(); err != uhttp.ErrUnsupported {
				t.Errorf("Hijack with unread streaming body = %v, want ErrUnsupported", err)
			}
			w.Header().Set("Connection", "close")
			w.WriteHeader(http.StatusConflict)
			_, _ = w.WriteString("rejected-unread")
			_ = w.Flush()
		case "/stream-hijack-drained":
			_, _ = io.Copy(io.Discard, r.Body)
			raw, err := w.Hijack()
			if err != nil {
				t.Errorf("Hijack after draining streaming body: %v", err)
				return
			}
			tok := r.Header.Get("X-Token")
			_, _ = raw.Write([]byte("HTTP/1.1 101 Switching Protocols\r\n\r\n"))
			capCh <- captured{token: tok, raw: raw}
		default:
			_, _ = w.WriteString("ok")
		}
	}), uhttp.Options{})

	// Unread streaming body (chunked) must fail Hijack cleanly without racing.
	{
		c, br := dial(t, addr)
		fmt.Fprintf(c, "POST /stream-hijack-unread HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n")
		resp := readResp(t, br, "POST")
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusConflict || string(body) != "rejected-unread" {
			t.Fatalf("unread stream hijack status=%d body=%q", resp.StatusCode, body)
		}
	}

	var kept []captured
	for _, tc := range []struct {
		name  string
		raw   string
		token string
	}{
		{
			name:  "switch_protocols",
			raw:   "GET /switch HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: custom-proto\r\nX-Token: tok-switch-proto\r\n\r\n",
			token: "tok-switch-proto",
		},
		{
			name:  "hijack_panic",
			raw:   "GET /hijack-panic HTTP/1.1\r\nHost: x\r\nX-Token: tok-hijack-panic\r\n\r\n",
			token: "tok-hijack-panic",
		},
		{
			name:  "stream_hijack_drained",
			raw:   "POST /stream-hijack-drained HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\nX-Token: tok-stream-hijack\r\n\r\n5\r\nhello\r\n0\r\n\r\n",
			token: "tok-stream-hijack",
		},
	} {
		c, br := dial(t, addr)
		if _, err := io.WriteString(c, tc.raw); err != nil {
			t.Fatalf("%s write: %v", tc.name, err)
		}
		resp := readResp(t, br, "GET")
		if resp.StatusCode != 101 {
			t.Fatalf("%s status = %d, want 101", tc.name, resp.StatusCode)
		}
		got := <-capCh
		t.Cleanup(func() { _ = got.raw.Close() })
		if tc.name == "switch_protocols" {
			if got.postErr != uhttp.ErrUnsupported || got.postStat != 0 {
				t.Fatalf("post-SwitchProtocols write=(%v, status=%d), want (ErrUnsupported, 0)", got.postErr, got.postStat)
			}
		}
		kept = append(kept, got)
	}

	// Churn fresh requests to trigger asyncPool reuse.
	for i := range 64 {
		c, br := dial(t, addr)
		fmt.Fprintf(c, "GET /churn?i=%d HTTP/1.1\r\nHost: x\r\nX-Token: %s\r\nX-Pad: %s\r\n\r\n",
			i, strings.Repeat("Z", 64), strings.Repeat("P", 256))
		resp := readResp(t, br, "GET")
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = c.Close()
	}

	wants := []string{"tok-switch-proto", "tok-hijack-panic", "tok-stream-hijack"}
	for i, want := range wants {
		if kept[i].token != want {
			t.Fatalf("path %d token corrupted = %q, want %q", i, kept[i].token, want)
		}
	}
}

// TestHijackRejectedAfterWriteHeaderAndDuringShutdown verifies that Hijack and
// SwitchProtocols fail once WriteHeader has recorded a status or once
// Server.Shutdown has started, preventing new hijacked connections from
// bypassing RegisterOnShutdown and stalling Shutdown.
func TestHijackRejectedAfterWriteHeaderAndDuringShutdown(t *testing.T) {
	t.Run("after_write_header_without_write", func(t *testing.T) {
		addr := startServer(t, uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			w.WriteHeader(http.StatusAccepted)
			if _, err := w.Hijack(); err != uhttp.ErrUnsupported {
				t.Errorf("Hijack after WriteHeader = %v, want ErrUnsupported", err)
			}
		}), uhttp.Options{})
		c, br := dial(t, addr)
		fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		resp := readResp(t, br, "GET")
		_, _ = io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("status = %d, want 202", resp.StatusCode)
		}
	})

	t.Run("during_shutdown", func(t *testing.T) {
		inHandler := make(chan struct{})
		shutdownStarted := make(chan struct{})
		hijackErrCh := make(chan error, 1)

		srv := uhttp.NewServer(uhttp.Options{
			Handler: uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
				close(inHandler)
				<-shutdownStarted
				_, err := w.Hijack()
				hijackErrCh <- err
				w.WriteHeader(uhttp.StatusServiceUnavailable)
			}),
		})
		srv.RegisterOnShutdown(func() {
			close(shutdownStarted)
		})
		serveDone := make(chan error, 1)
		go func() { serveDone <- srv.Serve() }()
		var addr string
		deadline := time.Now().Add(5 * time.Second)
		for {
			ln, err := srv.Listen("127.0.0.1:0")
			if err == nil {
				addr = ln.Addr().String()
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("Listen: %v", err)
			}
			time.Sleep(time.Millisecond)
		}

		c, br := dial(t, addr)
		fmt.Fprintf(c, "GET /ws HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		<-inHandler

		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		shutdownDone := make(chan error, 1)
		go func() { shutdownDone <- srv.Shutdown(shutdownCtx) }()

		if err := <-hijackErrCh; err != http.ErrServerClosed {
			t.Fatalf("Hijack during Shutdown = %v, want http.ErrServerClosed", err)
		}
		resp := readResp(t, br, "GET")
		_, _ = io.ReadAll(resp.Body)
		if resp.StatusCode != uhttp.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", resp.StatusCode)
		}
		if err := <-shutdownDone; err != nil {
			t.Fatalf("Shutdown failed: %v", err)
		}
		<-serveDone
	})
}
