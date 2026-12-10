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

package umux_test

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/blockio"
	"github.com/urpc/uio/umux"
)

// TestSessionWindowReadHeldDoesNotDeadlockControlFrames reproduces C4:
// When paused/unread streams fill SessionWindow so s.readHeld becomes true,
// incoming non-payload control frames (WindowUpdate, Ping|ACK) MUST still be
// parsed so outbound flow-controlled writes unblock and KeepAlive / healthy
// streams are not starved or killed.
func TestSessionWindowReadHeldDoesNotDeadlockControlFrames(t *testing.T) {
	// Configure SessionWindow == WindowSize (256 KiB) so a single unread stream
	// filling its 256 KiB window immediately triggers s.readHeld = true.
	const win = 256 << 10

	srvPausedCh := make(chan *umux.Stream, 2)
	srvHandler := uio.FuncHandler{
		Open: func(c uio.Conn) {
			st := c.(*umux.Stream)
			// First two streams pause reads immediately so their combined incoming
			// bytes (> 256 KiB) exceed SessionWindow and set s.readHeld = true.
			select {
			case srvPausedCh <- st:
				_ = st.PauseRead()
			default:
			}
		},
		Read: func(c uio.Conn) error {
			// Healthy streams echo immediately.
			for {
				chunk := c.PeekChunk()
				if len(chunk) == 0 {
					if c.State()&uio.StateReadEnded != 0 {
						_ = c.CloseWrite()
					}
					return nil
				}
				if _, err := c.Write(chunk); err != nil {
					return err
				}
				_, _ = c.Discard(len(chunk))
			}
		},
	}

	srv := umux.NewServer(umux.Config{
		Handler:       srvHandler,
		WindowSize:    win,
		SessionWindow: win,
		KeepAlive:     300 * time.Millisecond,
	})
	ln, err := srv.Listen("tcp://127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	t.Cleanup(func() {
		_ = srv.Close(nil)
		_ = srv.Wait()
	})

	cli := umux.NewClient(umux.Config{
		Handler:       &blockio.Handler{},
		WindowSize:    win,
		SessionWindow: win,
		KeepAlive:     300 * time.Millisecond,
	})
	t.Cleanup(func() {
		_ = cli.Close(nil)
		_ = cli.Wait()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, err := cli.Dial(ctx, "tcp://"+ln.Addr().String())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close(nil) })

	// 1. Open stream 1 and stream 2, fill server's receive budget strictly past
	// SessionWindow (256 KiB + 4 KiB > 256 KiB) so server sets s.readHeld = true.
	st1, err := sess.Open(ctx)
	if err != nil {
		t.Fatalf("Open st1: %v", err)
	}
	bc1, err := blockio.Wrap(st1)
	if err != nil {
		t.Fatalf("Wrap st1: %v", err)
	}
	defer bc1.Close()

	srvSt1 := <-srvPausedCh

	st2, err := sess.Open(ctx)
	if err != nil {
		t.Fatalf("Open st2: %v", err)
	}
	bc2, err := blockio.Wrap(st2)
	if err != nil {
		t.Fatalf("Wrap st2: %v", err)
	}
	defer bc2.Close()
	srvSt2 := <-srvPausedCh

	// Fill st1 (256 KiB) + st2 (4 KiB) -> server pendingBytes = 260 KiB > SessionWindow (256 KiB) -> readHeld = true!
	fill := bytes.Repeat([]byte("F"), win)
	_ = bc1.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if _, err := bc1.Write(fill); err != nil {
		t.Fatalf("client fill st1: %v", err)
	}
	_ = bc2.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if _, err := bc2.Write(bytes.Repeat([]byte("G"), 4<<10)); err != nil {
		t.Fatalf("client fill st2: %v", err)
	}
	// Wait until server has buffered > SessionWindow (triggering readHeld = true).
	waitDL := time.Now().Add(2 * time.Second)
	for srvSt1.InboundBuffered()+srvSt2.InboundBuffered() <= win {
		if time.Now().After(waitDL) {
			t.Fatalf("server buffered = %d + %d, want > %d", srvSt1.InboundBuffered(), srvSt2.InboundBuffered(), win)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// 2. Now server fills st1 server -> client up to 256 KiB (client has NOT read yet),
	// exhausting server's sendWin on st1.
	srvWrote := 0
	for srvWrote < win {
		n, werr := srvSt1.Write(fill[srvWrote:])
		srvWrote += n
		if werr != nil {
			break
		}
	}
	if srvWrote < win {
		t.Fatalf("server wrote %d < %d to fill st1 sendWin", srvWrote, win)
	}
	// Confirm server's next write on st1 hits ErrOutboundOverflow (sendWin == 0).
	if _, werr := srvSt1.Write([]byte("extra")); werr != uio.ErrOutboundOverflow {
		t.Fatalf("expected ErrOutboundOverflow on exhausted sendWin, got %v", werr)
	}

	// 3. Client drains all 256 KiB from st1, sending WindowUpdate back to server.
	// Server is STILL in readHeld=true on st1! Before fixing C4, server refuses
	// to parse WindowUpdate, so server's sendWin stays 0 forever (deadlock), AND
	// KeepAlive Ping|ACK is blocked until the session dies after ~600ms.
	_ = bc1.SetReadDeadline(time.Now().Add(3 * time.Second))
	got := make([]byte, win)
	if _, err := io.ReadFull(bc1, got); err != nil {
		t.Fatalf("client ReadFull st1: %v", err)
	}

	// Server's sendWin on st1 must recover via the incoming WindowUpdate even
	// while srvSt1 remains paused (readHeld=true)!
	unblocked := false
	dl2 := time.Now().Add(2 * time.Second)
	for time.Now().Before(dl2) {
		n, werr := srvSt1.Write([]byte("after-window-update"))
		if werr == nil && n > 0 {
			unblocked = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !unblocked {
		t.Fatal("server st1 Write remained blocked forever despite client draining and sending WindowUpdate (C4 deadlock)")
	}

	// Wait past 2.5x KeepAlive (750ms) to confirm KeepAlive Ping/ACK also flows
	// without killing the session while readHeld=true.
	time.Sleep(800 * time.Millisecond)
	if sess.Closed() {
		t.Fatalf("session was killed by KeepAlive while readHeld=true (err=%v)", sess.Err())
	}
}
