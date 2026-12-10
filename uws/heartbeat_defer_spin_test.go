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

package uws

import (
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urpc/uio"
)

type hbCloseHandler struct {
	closedCh chan struct{}
}

func (h *hbCloseHandler) OnOpen(*Conn)             {}
func (h *hbCloseHandler) OnMessage(*Conn, Message) {}
func (h *hbCloseHandler) OnClose(*Conn, CloseEvent) {
	select {
	case h.closedCh <- struct{}{}:
	default:
	}
}

// TestHeartbeatIncompleteFrameDoesNotSpinPastDeadline reproduces H14: when an
// unpaused peer leaves an incomplete frame in InboundBuffered() and stops
// responding to heartbeat Pings, timerTick must not re-arm SetWakeDeadline(now)
// into a 0ms tight spin livelock across the deferral window.
func TestHeartbeatIncompleteFrameDoesNotSpinPastDeadline(t *testing.T) {
	closedCh := make(chan struct{}, 1)
	var timerCalls atomic.Int64

	srv := NewServer(Options{
		HeartbeatInterval: 25 * time.Millisecond,
		HeartbeatTimeout:  40 * time.Millisecond,
		Handler:           &hbCloseHandler{closedCh: closedCh},
	})
	upgradeHead := []byte("GET / HTTP/1.1\r\n" +
		"Host: 127.0.0.1\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n")

	started := make(chan struct{})
	ev := &uio.Events{
		Hooks: uio.FuncHandler{Start: func(*uio.Events) { close(started) }},
		Handler: uio.FuncHandler{
			Open: func(c uio.Conn) {
				if _, err := srv.UpgradeConn(c, upgradeHead); err != nil {
					_ = c.Close()
				}
			},
			Read: func(c uio.Conn) error {
				if h, ok := c.Userdata().(uio.Handler); ok {
					return h.OnRead(c)
				}
				return nil
			},
			Timer: func(c uio.Conn) error {
				timerCalls.Add(1)
				if h, ok := c.Userdata().(uio.Handler); ok {
					return h.OnTimer(c)
				}
				return nil
			},
			Close: func(c uio.Conn, err error) {
				if h, ok := c.Userdata().(uio.Handler); ok {
					h.OnClose(c, err)
				}
			},
		},
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- ev.Serve() }()
	<-started
	t.Cleanup(func() {
		_ = ev.Close(nil)
		<-serveDone
	})
	ln, err := ev.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	raw, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()

	// Drain 101 Switching Protocols response, then send 2 bytes of an incomplete
	// masked binary frame (0x82 = FIN+binary, 0xFE = masked + 16-bit extended
	// length missing) and never send another byte or Pong!
	var sink [256]byte
	_, _ = raw.Read(sink[:])
	if _, err := raw.Write([]byte{0x82, 0xFE}); err != nil {
		t.Fatal(err)
	}

	select {
	case <-closedCh:
	case <-time.After(1 * time.Second):
		t.Fatal("heartbeat did not expire connection with incomplete frame")
	}

	// Without H14 fix, SetWakeDeadline(now) spins thousands of OnTimer turns
	// during the 40ms deferral window; healthy heartbeat uses < 20 timer ticks.
	if calls := timerCalls.Load(); calls > 30 {
		t.Fatalf("heartbeat timer spun %d times on incomplete frame (want <= 30)", calls)
	}
}
