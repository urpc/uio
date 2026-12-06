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
		hc.replyErrorBody(StatusNotImplemented, "CONNECT not supported\n")
		return nil
	}
	target := string(hc.req.URI.Host)
	if !validConnectAuthority(target) {
		hc.replyErrorBody(StatusBadRequest, "invalid CONNECT authority\n")
		return nil
	}
	conn := hc.conn
	timeout := hc.srv.opts.ConnectTimeout
	hc.handOver() // the tunnel goroutines own the connection
	hc.srv.stats.local().totalResponses.Add(1)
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
		// The relay bridge drives both legs through the userdata handler the
		// hijacked connection delegates to: native splice where the platform
		// allows, end-to-end backpressure otherwise. Idle expiry uses each
		// leg's built-in wake timer (SetWakeDeadline/OnTimer) rather than a
		// per-tunnel watchdog goroutine, so closed tunnels release immediately
		// with no background timer left running.
		idle := hc.srv.opts.connectIdleTimeout()
		driver := &connectDriver{
			Bridge: &ubridge.Bridge{},
			idle:   idle,
		}
		driver.touch()

		targetLeg, err := hc.srv.ev.AdoptContext(context.Background(), targetConn, uio.WithUserdata(driver))
		if err != nil {
			_ = targetConn.Close()
			_ = conn.Close()
			return
		}
		driver.closeBoth = func() {
			_ = targetLeg.Close()
			_ = conn.Close()
		}
		conn.SetUserdata(driver)
		if err := driver.Pair(conn, targetLeg); err != nil {
			driver.closeBoth()
			return
		}
		if idle > 0 {
			due := time.Now().Add(idle)
			_ = conn.SetWakeDeadline(due)
			_ = targetLeg.SetWakeDeadline(due)
		} else {
			_ = conn.SetWakeDeadline(time.Time{})
		}
	}()
	return nil
}

// connectDriver embeds a per-tunnel ubridge.Bridge and enforces
// ConnectIdleTimeout via uio.Conn wake deadlines instead of a ticker goroutine.
type connectDriver struct {
	*ubridge.Bridge
	idle      time.Duration
	last      atomic.Int64
	closeBoth func()
}

func (d *connectDriver) touch() {
	d.last.Store(time.Now().UnixNano())
}

func (d *connectDriver) OnRead(c uio.Conn) error {
	d.touch()
	return d.Bridge.OnRead(c)
}

func (d *connectDriver) OnBytesRead(c uio.Conn, n int) {
	if n > 0 {
		d.touch()
	}
	d.Bridge.OnBytesRead(c, n)
}

func (d *connectDriver) OnBytesWritten(c uio.Conn, n int) {
	if n > 0 {
		d.touch()
	}
	d.Bridge.OnBytesWritten(c, n)
}

func (d *connectDriver) OnTimer(c uio.Conn) error {
	if d.idle <= 0 {
		return nil
	}
	remaining := d.idle - time.Since(time.Unix(0, d.last.Load()))
	if remaining <= 0 {
		d.closeBoth()
		return nil
	}
	_ = c.SetWakeDeadline(time.Now().Add(remaining))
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
