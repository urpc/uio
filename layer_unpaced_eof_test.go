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
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// burstWithoutEndLayer forwards at most 96 KiB per OnRead call from Lower to
// Upper without ever calling Upper().End(), so a 128 KiB socket burst leaves
// 32 KiB waiting below on the first OnRead and triggers stack.inbound's second
// loop iteration where layer.paced is set.
type burstWithoutEndLayer struct{}

func (burstWithoutEndLayer) Attach(LayerContext) LayerHandler { return burstWithoutEndHandler{} }

type burstWithoutEndHandler struct{ PassThrough }

func (burstWithoutEndHandler) OnRead(ctx LayerContext) error {
	const maxStep = 96 << 10
	moved := 0
	for moved < maxStep {
		chunk := ctx.Lower().PeekChunk()
		if len(chunk) == 0 {
			return nil
		}
		if len(chunk) > maxStep-moved {
			chunk = chunk[:maxStep-moved]
		}
		_, _ = ctx.Upper().Write(chunk)
		_, _ = ctx.Lower().Discard(len(chunk))
		moved += len(chunk)
	}
	return nil
}

// expandingBottomLayer expands each inbound byte to 1 KiB so a 128-byte single-MSS
// write produces an exact 128 KiB burst in one turn regardless of OS TCP segmentation.
type expandingBottomLayer struct{}

func (expandingBottomLayer) Attach(LayerContext) LayerHandler { return expandingBottomHandler{} }

type expandingBottomHandler struct{ PassThrough }

func (expandingBottomHandler) OnRead(ctx LayerContext) error {
	block := bytes.Repeat([]byte("A"), 1024)
	for {
		chunk := ctx.Lower().PeekChunk()
		if len(chunk) == 0 {
			return nil
		}
		for range len(chunk) {
			_, _ = ctx.Upper().Write(block)
		}
		_, _ = ctx.Lower().Discard(len(chunk))
	}
}

// TestLayeredUnpacedEarlyReturnDoesNotHangEOF reproduces H1: when a layer
// delivers more than deliverBound (pacing itself), a consumer read triggers
// roomMade (paced=false, unpaced=true), and the next turn returns early in
// stack.inbound due to deliverBound/inboundFull while the peer closes without
// Upper().End(), stale unpaced=true must not keep stack.ended() false forever.
func TestLayeredUnpacedEarlyReturnDoesNotHangEOF(t *testing.T) {
	const bound = 64 << 10
	const firstStep = 96 << 10
	const payloadSize = 128 << 10

	closedCh := make(chan error, 1)
	var partialRead atomic.Bool

	ev := &Events{
		ReadBufferSize:     payloadSize,
		MaxInboundBuffered: bound,
	}
	started := make(chan struct{})
	ev.Hooks = FuncHandler{Start: func(*Events) { close(started) }}
	ev.Handler = FuncHandler{
		Read: func(c Conn) error {
			// Once the layer delivered its 96 KiB burst (with 32 KiB still
			// waiting below so layer.paced became true), consume 16 KiB to fire
			// roomMade (paced=false, unpaced=true) while leaving 80 KiB >= 64 KiB
			// buffered, and decline further reads until EOF closes the stream.
			if !partialRead.Load() && c.InboundBuffered() >= firstStep {
				partialRead.Store(true)
				_, _ = c.Discard(16 << 10)
			}
			return nil
		},
		Close: func(_ Conn, err error) {
			select {
			case closedCh <- err:
			default:
			}
		},
	}

	serveDone := make(chan error, 1)
	go func() { serveDone <- ev.Serve() }()
	<-started
	t.Cleanup(func() {
		_ = ev.Close(nil)
		<-serveDone
	})

	ln, err := ev.Listen("127.0.0.1:0", WithLayers(expandingBottomLayer{}, burstWithoutEndLayer{}))
	if err != nil {
		t.Fatal(err)
	}

	cli, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	if _, err := cli.Write(bytes.Repeat([]byte("a"), 128)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for !partialRead.Load() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !partialRead.Load() {
		t.Fatal("handler never saw full burst")
	}
	// Let the roomMade Wake turn run while 80 KiB >= bound is still held, then send FIN.
	time.Sleep(15 * time.Millisecond)
	_ = cli.Close()

	select {
	case <-closedCh:
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("layered connection hung at EOF due to stale layer.unpaced")
	}
}
