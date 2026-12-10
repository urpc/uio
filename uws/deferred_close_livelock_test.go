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
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/blockio"
	"github.com/urpc/uio/umux"
	"github.com/urpc/uio/uws"
)

// TestUpgradeConnOnFlowControlledStreamCloseDoesNotLivelock reproduces C5:
// When a uws.Server upgrades a flow-controlled uio.Conn (*umux.Stream whose
// OutboundLimit() == WindowSize == 256 KiB), exhausting the peer's flow-control
// window causes stream.WriteOwned to return ErrOutboundOverflow while
// stream.OutboundBuffered() == 0. Calling wsConn.Close() must NOT spin forever
// in sendDeferredClose() (100% CPU livelock); Close must return promptly and
// CloseTimeout must bound teardown.
func TestUpgradeConnOnFlowControlledStreamCloseDoesNotLivelock(t *testing.T) {
	const win = 256 << 10

	wsOpenCh := make(chan *uws.Conn, 1)
	srvStreamCh := make(chan uio.Conn, 1)
	wsClosedCh := make(chan uws.CloseEvent, 1)
	ws := uws.NewServer(uws.Options{
		CloseTimeout: 150 * time.Millisecond,
		Handler: &upgradeCaptureHandler{
			onOpen: func(c *uws.Conn) {
				wsOpenCh <- c
			},
		},
	})
	t.Cleanup(func() { _ = ws.Close(nil) })

	// Wrap upgradeCaptureHandler to also capture OnClose.
	ws.Handler = uwsCloseCapture{
		onOpen:  func(c *uws.Conn) { wsOpenCh <- c },
		onClose: func(_ *uws.Conn, ev uws.CloseEvent) { wsClosedCh <- ev },
	}

	// Host umux server that upgrades incoming streams via ws.UpgradeConn and
	// routes subsequent stream callbacks to the uws driver stored in Userdata.
	muxSrv := umux.NewServer(umux.Config{
		WindowSize: win,
		Handler: uio.FuncHandler{
			Read: func(c uio.Conn) error {
				if drv, ok := c.Userdata().(uio.Handler); ok {
					return drv.OnRead(c)
				}
				chunk := c.PeekChunk()
				idx := bytes.Index(chunk, []byte("\r\n\r\n"))
				if idx < 0 {
					return nil
				}
				head := append([]byte(nil), chunk[:idx+4]...)
				_, _ = c.Discard(len(head))
				srvStreamCh <- c
				_, _ = ws.UpgradeConn(c, head)
				return nil
			},
			Timer: func(c uio.Conn) error {
				if drv, ok := c.Userdata().(uio.Handler); ok {
					return drv.OnTimer(c)
				}
				return nil
			},
			Close: func(c uio.Conn, err error) {
				if drv, ok := c.Userdata().(uio.Handler); ok {
					drv.OnClose(c, err)
				}
			},
		},
	})
	ln, err := muxSrv.Listen("tcp://127.0.0.1:0")
	if err != nil {
		t.Fatalf("umux Listen: %v", err)
	}
	t.Cleanup(func() {
		_ = muxSrv.Close(nil)
		_ = muxSrv.Wait()
	})

	muxCli := umux.NewClient(umux.Config{
		WindowSize: win,
		Handler:    &blockio.Handler{},
	})
	t.Cleanup(func() {
		_ = muxCli.Close(nil)
		_ = muxCli.Wait()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, err := muxCli.Dial(ctx, "tcp://"+ln.Addr().String())
	if err != nil {
		t.Fatalf("umux Dial: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close(nil) })

	st, err := sess.Open(ctx)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	bc, err := blockio.Wrap(st)
	if err != nil {
		t.Fatalf("blockio.Wrap: %v", err)
	}
	defer bc.Close()
	_ = bc.SetDeadline(time.Now().Add(5 * time.Second))

	// Send WebSocket upgrade handshake over the umux stream.
	_, err = fmt.Fprintf(bc, "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(bc)
	dummyReq, _ := http.NewRequest("GET", "http://x/ws", nil)
	resp, err := http.ReadResponse(br, dummyReq)
	if err != nil || resp.StatusCode != 101 {
		t.Fatalf("upgrade over umux stream failed: resp=%v err=%v", resp, err)
	}

	srvStream := <-srvStreamCh
	wsConn := <-wsOpenCh

	// Client stops reading; server exhausts st's 256 KiB flow-control window
	// down to < 2 bytes. Flush between bursts so we actually exhaust sendWin
	// rather than hitting transient OutboundBuffered backpressure before TCP
	// drains st.out.
	payload := bytes.Repeat([]byte("Z"), 16<<10)
	for range 64 {
		err := wsConn.SendBinary(payload)
		if errors.Is(err, uws.ErrBackpressure) {
			_ = srvStream.Flush()
			time.Sleep(5 * time.Millisecond)
			if errors.Is(wsConn.SendBinary(payload), uws.ErrBackpressure) {
				break
			}
			continue
		}
		if err != nil {
			t.Fatalf("SendBinary: %v", err)
		}
	}
	// Drain any remaining sub-16 KiB send window with 2-byte frames until
	// OutboundBuffered() == 0 AND SendBinary(nil) still returns ErrBackpressure
	// (proving sendWin.avail < 2 while OutboundBuffered() == 0).
	hitBP := false
	for range 20000 {
		err := wsConn.SendBinary(nil) // 2-byte wire frame
		if errors.Is(err, uws.ErrBackpressure) {
			_ = srvStream.Flush()
			deadline := time.Now().Add(200 * time.Millisecond)
			for srvStream.OutboundBuffered() > 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if srvStream.OutboundBuffered() == 0 && errors.Is(wsConn.SendBinary(nil), uws.ErrBackpressure) {
				hitBP = true
				break
			}
			continue
		}
		if err != nil {
			t.Fatalf("SendBinary(nil): %v", err)
		}
	}
	if !hitBP {
		t.Fatalf("expected sendWin exhausted while OutboundBuffered==0 (got OutboundBuffered=%d)", srvStream.OutboundBuffered())
	}

	// Calling Close must return immediately (not spin forever in sendDeferredClose)
	// and CloseTimeout (150ms) must tear down the connection.
	closeReturned := make(chan error, 1)
	go func() {
		closeReturned <- wsConn.Close(1000, "bye")
	}()

	select {
	case err := <-closeReturned:
		if err != nil {
			t.Fatalf("wsConn.Close returned error: %v", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("wsConn.Close hung in sendDeferredClose livelock (C5)")
	}

	select {
	case <-wsClosedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("wsConn did not close within CloseTimeout after deferred close (C5)")
	}
}

type uwsCloseCapture struct {
	onOpen  func(*uws.Conn)
	onClose func(*uws.Conn, uws.CloseEvent)
}

func (h uwsCloseCapture) OnOpen(c *uws.Conn) {
	if h.onOpen != nil {
		h.onOpen(c)
	}
}
func (uwsCloseCapture) OnMessage(*uws.Conn, uws.Message) {}
func (h uwsCloseCapture) OnClose(c *uws.Conn, ev uws.CloseEvent) {
	if h.onClose != nil {
		h.onClose(c, ev)
	}
}
