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

package ukcp_test

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/ukcp"
)

// TestCustomMTUAndEmptyWrite exercises ukcp with a custom MTU (1200) and empty
// Write(nil) no-op over real loopback UDP sockets.
func TestCustomMTUAndEmptyWrite(t *testing.T) {
	opts := ukcp.Options{
		MTU:        1200,
		NoDelay:    true,
		Interval:   10 * time.Millisecond,
		SendWindow: 64,
		RecvWindow: 64,
	}

	srvEv := &uio.Events{}
	started := make(chan struct{})
	srvEv.Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(started) }}
	srvEv.Handler = uio.FuncHandler{
		Read: func(c uio.Conn) error {
			b := bytes.Clone(c.PeekChunk())
			_, _ = c.Discard(len(b))
			if len(b) > 0 {
				_, _ = c.Write(nil) // empty write no-op
				_, _ = c.Write(b)
			}
			return nil
		},
	}
	srvDone := make(chan error, 1)
	go func() { srvDone <- srvEv.Serve() }()
	<-started
	t.Cleanup(func() {
		_ = srvEv.Close(nil)
		<-srvDone
	})

	ln, err := srvEv.Listen("udp://127.0.0.1:0", uio.WithLayers(ukcp.ServerLayer(opts)))
	if err != nil {
		t.Fatal(err)
	}

	gotEcho := make(chan []byte, 1)
	var acc bytes.Buffer
	want := bytes.Repeat([]byte("kcp-custom-mtu-"), 512) // 7.6 KiB > MTU 1200
	cliEv := &uio.Events{}
	cliStarted := make(chan struct{})
	cliEv.Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(cliStarted) }}
	cliEv.Handler = uio.FuncHandler{
		Read: func(c uio.Conn) error {
			b := c.PeekChunk()
			if len(b) > 0 {
				acc.Write(b)
				_, _ = c.Discard(len(b))
				if acc.Len() >= len(want) {
					gotEcho <- bytes.Clone(acc.Bytes())
				}
			}
			return nil
		},
	}
	cliDone := make(chan error, 1)
	go func() { cliDone <- cliEv.Serve() }()
	<-cliStarted
	t.Cleanup(func() {
		_ = cliEv.Close(nil)
		<-cliDone
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := cliEv.DialContext(ctx, "udp://"+ln.Addr().String(), uio.WithLayers(ukcp.ClientLayer(opts)))
	if err != nil {
		t.Fatal(err)
	}
	if n, err := c.Write(nil); n != 0 || err != nil {
		t.Fatalf("empty Write = (%d, %v)", n, err)
	}
	if _, err := c.Write(want); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-gotEcho:
		if !bytes.Equal(got, want) {
			t.Fatalf("got %d bytes, want %d bytes", len(got), len(want))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ukcp echo")
	}
	_ = c.Close()
	_ = io.EOF
}
