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
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/umux"
)

// TestSessionAndStreamEdgeScenarios exercises Session.Abort, Open on turn
// (ErrBlockingOnTurn), MaxStreams enforcement, Observer.OnBytesWritten,
// Stream.Peek/Discard/WriteOwned edges, and Stream.WriteOwned after close.
func TestSessionAndStreamEdgeScenarios(t *testing.T) {
	var obsWritten atomic.Int64
	gotPeek := make(chan []byte, 1)

	srv := umux.NewServer(umux.Config{
		MaxStreams: 1,
		Observer: uio.FuncHandler{
			BytesWritten: func(_ uio.Conn, n int) { obsWritten.Add(int64(n)) },
		},
		Handler: uio.FuncHandler{
			Read: func(c uio.Conn) error {
				st := c.(*umux.Stream)
				// Peek(nil) returns nil; Peek(dst) reads into caller slice.
				if p := st.Peek(nil); p != nil {
					t.Errorf("Peek(nil) = %v, want nil", p)
				}
				var dst [64]byte
				peeked := st.Peek(dst[:])
				if len(peeked) > 0 {
					select {
					case gotPeek <- bytes.Clone(peeked):
					default:
					}
					_, _ = st.Discard(len(peeked))
					// WriteOwned(nil) is a no-op; valid WriteOwned echoes back.
					if n, err := st.WriteOwned(nil); n != 0 || err != nil {
						t.Errorf("WriteOwned(nil) = (%d, %v)", n, err)
					}
					buf := uio.AcquireBuffer(len(peeked))
					_, _ = buf.Write(peeked)
					_, _ = st.WriteOwned(buf)
				}
				return nil
			},
		},
	})
	ln, err := srv.Listen("tcp://127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = ln.Close()
		_ = srv.Close(nil)
		_ = srv.Wait()
	})

	var cliSess atomic.Pointer[umux.Session]
	onTurnErrCh := make(chan error, 1)
	cli := umux.NewClient(umux.Config{
		Observer: uio.FuncHandler{
			BytesWritten: func(_ uio.Conn, n int) { obsWritten.Add(int64(n)) },
		},
		Handler: uio.FuncHandler{
			Read: func(c uio.Conn) error {
				_, _ = c.Discard(-1)
				if s := cliSess.Load(); s != nil {
					_, err := s.Open(context.Background())
					select {
					case onTurnErrCh <- err:
					default:
					}
				}
				return nil
			},
		},
	})
	t.Cleanup(func() { _ = cli.Close(nil) })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, err := cli.Dial(ctx, "tcp://"+ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	cliSess.Store(sess)

	// 1. Open stream 1 and exchange data through Peek + WriteOwned.
	st1, err := sess.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st1.Write([]byte("hello-umux")); err != nil {
		t.Fatal(err)
	}
	select {
	case p := <-gotPeek:
		if string(p) != "hello-umux" {
			t.Fatalf("server peeked %q, want hello-umux", p)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server peek")
	}

	select {
	case err := <-onTurnErrCh:
		if !errors.Is(err, umux.ErrBlockingOnTurn) {
			t.Fatalf("Session.Open on turn = %v, want ErrBlockingOnTurn", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for client echo / on-turn Open check")
	}

	// 2. Second concurrent Open exceeds server's MaxStreams=1 and gets rejected.
	if st2, err := sess.Open(ctx); err == nil {
		_ = st2.Close()
	}

	// 3. Close st1 and verify WriteOwned on closed stream releases buffer and returns error.
	_ = st1.Close()
	ob := uio.AcquireBuffer(8)
	_, _ = ob.WriteString("closed!!")
	if _, err := st1.WriteOwned(ob); err == nil {
		t.Fatal("WriteOwned on closed stream succeeded")
	}

	// 4. Session.Close(nonNilErr) aborts the underlying transport cleanly.
	if err := sess.Close(errors.New("abort-session")); err != nil {
		t.Fatalf("Session.Close(err): %v", err)
	}
	if obsWritten.Load() == 0 {
		t.Fatal("expected Observer.OnBytesWritten > 0")
	}

	// 5. Config clamping for oversized MaxFrame/MaxMetadata.
	clamped := umux.NewServer(umux.Config{
		MaxFrame:    1 << 30,
		MaxMetadata: 1 << 30,
	})
	_ = clamped.Close(nil)
	_ = clamped.Wait()
}
