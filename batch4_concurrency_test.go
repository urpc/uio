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

package uio

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

type bottomClosingRecorderLayer struct {
	triggerCh chan LayerContext
	onClosing *atomic.Bool
}

func (l bottomClosingRecorderLayer) Attach(ctx LayerContext) LayerHandler {
	select {
	case l.triggerCh <- ctx:
	default:
	}
	return &bottomClosingRecorderHandler{onClosing: l.onClosing}
}

type bottomClosingRecorderHandler struct {
	PassThrough
	onClosing *atomic.Bool
}

func (h *bottomClosingRecorderHandler) OnClosing(ctx LayerContext, _ error) {
	h.onClosing.Store(true)
	_, _ = ctx.Lower().Write([]byte("BYE"))
}

type slowRejectAfterFirstChunkLayer struct {
	onClosing *atomic.Bool
}

func (l slowRejectAfterFirstChunkLayer) Attach(LayerContext) LayerHandler {
	return &slowRejectAfterFirstChunkHandler{onClosing: l.onClosing}
}

type slowRejectAfterFirstChunkHandler struct {
	PassThrough
	writes    int
	onClosing *atomic.Bool
}

func (h *slowRejectAfterFirstChunkHandler) OnWrite(ctx LayerContext, p []byte) (int, error) {
	h.writes++
	if h.writes > 1 {
		return 0, ErrOutboundOverflow
	}
	return ctx.Lower().Write(p)
}

func (h *slowRejectAfterFirstChunkHandler) OutboundHeld(LayerContext) int {
	return 1024
}

func (h *slowRejectAfterFirstChunkHandler) OnClosing(LayerContext, error) {
	if h.onClosing != nil {
		h.onClosing.Store(true)
	}
}

// TestLowerCloseDuringSendFileDrainStillRunsOnClosing reproduces M1b: when a
// top-initiated graceful Close() enters stackDraining while a layered SendFile
// range is still queued (filePumps > 0), and a lower layer subsequently calls
// ctx.Close() or fails pumping with net.ErrClosed, the stack must drop the
// unpumpable upper file queue and execute OnClosing instead of skipping closeWalk.
func TestLowerCloseDuringSendFileDrainStillRunsOnClosing(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), "payload.bin")
	if err := os.WriteFile(tmp, bytes.Repeat([]byte("F"), 128<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(tmp)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	var bottomOnClosing atomic.Bool
	triggerCh := make(chan LayerContext, 1)
	closedDone := make(chan struct{})
	srvConnCh := make(chan Conn, 1)

	ev := &Events{}
	started := make(chan struct{})
	ev.Hooks = FuncHandler{Start: func(*Events) { close(started) }}
	ev.Handler = FuncHandler{
		Open: func(c Conn) {
			srvConnCh <- c
		},
		Close: func(Conn, error) {
			close(closedDone)
		},
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- ev.Serve() }()
	<-started
	t.Cleanup(func() {
		_ = ev.Close(nil)
		<-serveDone
	})

	ln, err := ev.Listen("127.0.0.1:0", WithLayers(
		bottomClosingRecorderLayer{triggerCh: triggerCh, onClosing: &bottomOnClosing},
		slowRejectAfterFirstChunkLayer{},
	))
	if err != nil {
		t.Fatal(err)
	}

	cli, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	srvConn := <-srvConnCh
	bottomCtx := <-triggerCh

	if _, err := SendFile(srvConn, f, 0, 128<<10); err != nil {
		t.Fatalf("SendFile: %v", err)
	}
	// Initiate graceful Close from top while filePumps > 0 (overflowed on 2nd chunk).
	_ = srvConn.Close()
	time.Sleep(15 * time.Millisecond)

	// Now lower layer initiates graceful close (or peer closes lower protocol):
	// stack must retire upper unpumpable file queue and run bottom OnClosing promptly
	// without waiting 5s for escalateFileDrain!
	_ = bottomCtx.Close()

	select {
	case <-closedDone:
	case <-time.After(1 * time.Second):
		t.Fatal("lower ctx.Close() during upper SendFile drain hung waiting for 5s escalateFileDrain")
	}
	if !bottomOnClosing.Load() {
		t.Fatal("bottom layer OnClosing did not run")
	}
}

// TestDialContextCancelLinearizesWithHandlerOnOpen reproduces L2: DialContext
// must never return a context cancellation error after Handler.OnOpen has
// already executed (invariant: after a DialContext error, no callback runs).
func TestDialContextCancelLinearizesWithHandlerOnOpen(t *testing.T) {
	srvEv := &Events{Handler: FuncHandler{}}
	srvStarted := make(chan struct{})
	srvEv.Hooks = FuncHandler{Start: func(*Events) { close(srvStarted) }}
	srvDone := make(chan error, 1)
	go func() { srvDone <- srvEv.Serve() }()
	<-srvStarted
	t.Cleanup(func() {
		_ = srvEv.Close(nil)
		<-srvDone
	})
	ln, err := srvEv.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	var cancelFn atomic.Pointer[context.CancelFunc]
	var onOpenRan atomic.Bool

	cliEv := &Events{
		Handler: FuncHandler{
			Open: func(Conn) {
				onOpenRan.Store(true)
				if fn := cancelFn.Load(); fn != nil {
					(*fn)()
					// Yield so awaitDial wakes on ctx.Done() while OnOpen is still active.
					time.Sleep(15 * time.Millisecond)
				}
			},
		},
	}
	cliStarted := make(chan struct{})
	cliEv.Hooks = FuncHandler{Start: func(*Events) { close(cliStarted) }}
	cliDone := make(chan error, 1)
	go func() { cliDone <- cliEv.Serve() }()
	<-cliStarted
	t.Cleanup(func() {
		_ = cliEv.Close(nil)
		<-cliDone
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelFn.Store(&cancel)

	c, err := cliEv.DialContext(ctx, ln.Addr().String(), WithLayers(expandingBottomLayer{}))
	if onOpenRan.Load() && err != nil {
		t.Fatalf("DialContext returned error (%v) AFTER Handler.OnOpen already ran!", err)
	}
	if !onOpenRan.Load() && err == nil {
		t.Fatal("DialContext succeeded without running Handler.OnOpen")
	}
	if c != nil {
		_ = c.Close()
	}
	_ = errors.Is(err, context.Canceled)
}
