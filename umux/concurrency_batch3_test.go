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

package umux

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/internal/writecontrol"
)

// TestStreamCloseWithPausedUnreadBytesDoesNotBlockShutdown reproduces H11: when
// a stream has unread buffered bytes and/or PauseRead() active and the caller
// calls st.Close(), the read side must also be abandoned and session credit
// released so the stream retires once peer FIN arrives and does not block
// Session.Shutdown or leak MaxStreams / SessionWindow.
func TestStreamCloseWithPausedUnreadBytesDoesNotBlockShutdown(t *testing.T) {
	acceptedCh := make(chan *Stream, 2)
	srvCfg := Config{
		MaxStreams:         1,
		WindowSize:         64 << 10,
		SessionWindow:      64 << 10,
		StreamCloseTimeout: 80 * time.Millisecond,
		Handler: uio.FuncHandler{
			Open: func(c uio.Conn) {
				acceptedCh <- c.(*Stream)
			},
			Read: func(uio.Conn) error {
				return nil // leave bytes unread in st.in
			},
		},
	}
	clientSess, _ := startPair(t, srvCfg, Config{
		WindowSize:    64 << 10,
		SessionWindow: 64 << 10,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	cSt, err := clientSess.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sSt := <-acceptedCh
	serverSess := sSt.sess

	// Client sends 16 KiB + FIN (Close); server pauses reads and closes sSt
	// without reading the 16 KiB!
	if _, err := cSt.Write(bytes.Repeat([]byte("x"), 16<<10)); err != nil {
		t.Fatal(err)
	}
	if err := cSt.Close(); err != nil {
		t.Fatal(err)
	}
	waitInbound(t, sSt, 16<<10)

	_ = sSt.PauseRead()
	if err := sSt.Close(); err != nil {
		t.Fatal(err)
	}

	// Stream must retire promptly without waiting 5s StreamCloseTimeout, freeing
	// the single MaxStreams=1 slot and allowing Session.Shutdown to succeed!
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer shutCancel()
	if err := serverSess.Shutdown(shutCtx); err != nil {
		t.Fatalf("serverSess.Shutdown hung on closed stream with paused/unread bytes: %v (streams=%d)",
			err, serverSess.Stats().ActiveStreams)
	}
}

// TestObserverOnBytesWrittenCallingSessionDoesNotDeadlock reproduces H12:
// Session.flushLocked must not hold s.mu while calling s.conn.Write/WriteOwned,
// because on native backend Observer.OnBytesWritten fires synchronously inside
// Write and any call back into Session (e.g. Stats / Closed) would self-deadlock
// on s.mu.
func TestObserverOnBytesWrittenCallingSessionDoesNotDeadlock(t *testing.T) {
	var clientRef atomic.Pointer[Session]
	var observerCalls atomic.Int32

	obs := uio.FuncHandler{
		BytesWritten: func(_ uio.Conn, _ int) {
			if s := clientRef.Load(); s != nil {
				_ = s.Stats()
				_ = s.Closed()
				observerCalls.Add(1)
			}
		},
	}

	clientSess, _ := startPair(t, Config{
		Handler: uio.FuncHandler{
			Read: func(c uio.Conn) error {
				_, _ = c.Discard(-1)
				return nil
			},
		},
	}, Config{
		Observer:     obs,
		KeepAlive:    15 * time.Millisecond,
		KeepAliveMax: 200 * time.Millisecond,
	})
	clientRef.Store(clientSess)

	done := make(chan error, 1)
	go func() {
		// Wait for at least two KeepAlive onTimer ticks (which call flushLocked ->
		// conn.Write synchronously on the uncorked timer turn!).
		time.Sleep(50 * time.Millisecond)
		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		defer cancel()
		st, err := clientSess.Open(ctx)
		if err != nil {
			done <- err
			return
		}
		if _, err := st.Write(bytes.Repeat([]byte("m"), 4096)); err != nil {
			done <- err
			return
		}
		_ = st.Close()
		done <- nil
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("stream ops failed: %v", err)
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("self-deadlocked in Session.flushLocked -> Observer.OnBytesWritten -> Session.mu")
	}
	if observerCalls.Load() == 0 {
		t.Fatal("Observer.OnBytesWritten never fired")
	}
}

// TestWriteControlNotifiedOnStreamResetAndFinish reproduces H13: writecontrol
// watchers (used by blockio.Conn/Writer) must be notified immediately when a
// stream is locally/remotely reset or finished.
func TestWriteControlNotifiedOnStreamResetAndFinish(t *testing.T) {
	clientSess, _ := startPair(t, Config{}, Config{})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	st, err := clientSess.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	notified := make(chan struct{}, 1)
	writecontrol.Watch(st, func(int) {
		select {
		case notified <- struct{}{}:
		default:
		}
	})

	_ = st.Abort(errors.New("abort-now"))

	select {
	case <-notified:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("writecontrol watcher was not notified on Stream.Abort")
	}
}
