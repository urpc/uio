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

package uhttp

import (
	"bytes"
	"context"
	"net"
	"sync/atomic"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/ubridge"
)

// handleConnect answers a CONNECT request (RFC 9110 §9.3.6): dial the requested
// authority, reply 200, then relay the two legs bidirectionally. The connection
// is hijacked for the tunnel's lifetime (no keep-alive afterwards).
func (hc *httpConn) handleConnect() error {
	dial := hc.srv.opts.ConnectDial
	if dial == nil {
		hc.rw.reset(hc.conn, &hc.req, hc.respBuf)
		hc.rw.hc = hc
		hc.rw.WriteHeader(StatusNotImplemented)
		_, _ = hc.rw.WriteString("CONNECT not supported\n")
		_ = hc.rw.finish()
		hc.closed = true
		_ = hc.conn.Close()
		return nil
	}
	target := string(hc.req.URI.Host)
	if !validConnectAuthority(target) {
		hc.rw.reset(hc.conn, &hc.req, hc.respBuf)
		hc.rw.hc = hc
		hc.rw.asyncDispatch = false
		hc.rw.WriteHeader(StatusBadRequest)
		_, _ = hc.rw.WriteString("invalid CONNECT authority\n")
		_ = hc.rw.finish()
		hc.closed = true
		_ = hc.conn.Close()
		return nil
	}
	conn := hc.conn
	timeout := hc.srv.opts.ConnectTimeout
	hc.handOver() // the tunnel goroutines own the connection
	hc.srv.stats.stripe(hc.key).totalResponses.Add(1)
	go func() {
		ctx := context.Background()
		var cancel context.CancelFunc
		if timeout > 0 {
			ctx, cancel = context.WithTimeout(ctx, timeout)
		}
		targetConn, err := dial(ctx, target)
		if cancel != nil {
			cancel()
		}
		if err != nil {
			_, _ = conn.Write([]byte("HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
			_ = conn.Close()
			return
		}
		if _, err := conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
			_ = targetConn.Close()
			_ = conn.Close()
			return
		}
		closeBoth := func() { _ = targetConn.Close(); _ = conn.Close() }

		// The relay bridge drives both legs through the userdata handler the
		// hijacked connection delegates to: native splice where the platform
		// allows, end-to-end backpressure otherwise. Its observer feeds the
		// idle watchdog.
		var last atomic.Int64
		last.Store(time.Now().UnixNano())
		touch := func() { last.Store(time.Now().UnixNano()) }
		bridge := &ubridge.Bridge{
			Observer: uio.FuncHandler{
				BytesRead:    func(uio.Conn, int) { touch() },
				BytesWritten: func(uio.Conn, int) { touch() },
			},
		}
		if idle := hc.srv.opts.connectIdleTimeout(); idle > 0 {
			go func() {
				t := time.NewTicker(idle / 2)
				defer t.Stop()
				for range t.C {
					if bridge.Stats().ActivePairs == 0 {
						return // the tunnel ended
					}
					if time.Since(time.Unix(0, last.Load())) >= idle {
						closeBoth()
						return
					}
				}
			}()
		}

		targetLeg, err := hc.srv.ev.AdoptContext(context.Background(), targetConn, uio.WithUserdata(bridge))
		if err != nil {
			closeBoth()
			return
		}
		conn.SetUserdata(bridge)
		if err := bridge.Pair(conn, targetLeg); err != nil {
			closeBoth()
		}
	}()
	return nil
}

// validConnectAuthority reports a CONNECT authority-form target: host:port with
// a numeric port and no userinfo (RFC 9112 §3.2.1).
func validConnectAuthority(target string) bool {
	host, port, err := net.SplitHostPort(target)
	if err != nil || host == "" || port == "" {
		return false
	}
	if bytes.IndexByte(s2b(host), '@') >= 0 {
		return false
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return false
		}
	}
	return true
}
