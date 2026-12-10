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

package ubridge

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/urpc/uio"
)

// TestBridgeOnReadVsCleanOnCloseDoesNotLeakPausedLeg reproduces H15: if a clean
// OnClose of partner c executes while leg a is inside OnRead between setting
// own.waiting=true and calling hold(own), leg a must not remain permanently
// read-paused when c is gone and a's own peer subsequently sends FIN.
func TestBridgeOnReadVsCleanOnCloseDoesNotLeakPausedLeg(t *testing.T) {
	const limit = 16 << 10

	// Model a umux stream leg whose session window is credit-blocked (0 bytes
	// queued on the stream itself, Write returns ErrOutboundOverflow) and which
	// closes cleanly with io.EOF while the real TCP client leg is entering hold().
	upStream := newBridgeOwnedConn(nil)
	upStream.creditBlocked.Store(true)

	var pairedClient uio.Conn
	pairedDone := make(chan struct{})
	br := &Bridge{
		InboundLimit: limit,
		Dial: func(_ context.Context, _ uio.Conn, _ DialFunc) (uio.Conn, error) {
			return upStream, nil
		},
		OnPair: func(client, _ uio.Conn) {
			pairedClient = client
			close(pairedDone)
		},
	}
	ev := br.Events()

	started := make(chan struct{})
	br.Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(started) }}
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
	cli, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	<-pairedDone

	var hookOnce sync.Once
	hookTriggered := make(chan struct{})
	hookFn := func(c uio.Conn) {
		if c != pairedClient || c.InboundBuffered() < limit {
			return
		}
		hookOnce.Do(func() {
			// Partner stream closes cleanly with io.EOF right before own.waiting=true / hold().
			upStream.state.Store(uint32(uio.StateClosed))
			br.OnClose(upStream, io.EOF)
			close(hookTriggered)
		})
	}
	testHookOnReadBeforeHold.Store(&hookFn)
	defer testHookOnReadBeforeHold.Store(nil)

	// Send >= limit bytes so client leg hits InboundLimit and enters hold().
	if _, err := cli.Write(bytes.Repeat([]byte("B"), limit*2)); err != nil {
		t.Fatal(err)
	}

	select {
	case <-hookTriggered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for client leg to reach waiting/hold window")
	}
	_ = cli.Close()

	// Both legs must drain and close cleanly with zero leaked or paused legs.
	deadline := time.Now().Add(1000 * time.Millisecond)
	for time.Now().Before(deadline) {
		st := br.Stats()
		if st.ActiveLegs == 0 && st.PausedLegs == 0 && st.Transport.ActiveConnections == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("leaked paused leg after OnRead/OnClose race: %+v", br.Stats())
}

// TestBridgeOnCloseJoinedEOFWithUnflushedAbortsPartner reproduces M13: when a
// leg closes with errors.Join(io.EOF, uio.UnflushedError{...}), errors.Is(err, io.EOF)
// is true, so OnClose must NOT treat it as a clean EOF half-close; it must
// abort the surviving partner so truncation is reported instead of masked.
func TestBridgeOnCloseJoinedEOFWithUnflushedAbortsPartner(t *testing.T) {
	br := &Bridge{}
	a := &bridgeOwnedConn{bridgeReadConn: newBridgeReadConn(nil)}
	c := &bridgeOwnedConn{bridgeReadConn: newBridgeReadConn(nil)}
	if err := br.Pair(a, c); err != nil {
		t.Fatalf("Pair: %v", err)
	}

	joined := errors.Join(io.EOF, uio.UnflushedError{Remaining: 64})
	br.OnClose(a, joined)

	if c.state.Load()&uint32(uio.StateClosing|uio.StateClosed) == 0 {
		t.Fatalf("partner was not aborted on joined EOF+UnflushedError (writeCloses=%d)", c.writeCloses.Load())
	}
}
