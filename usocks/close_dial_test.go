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

package usocks

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/urpc/uio"
)

// TestServerCloseCancelsInFlightUpstreamConnectDial reproduces M11: calling
// Server.Close() while an upstream CONNECT Dial is blocked must immediately
// cancel the dial's context so Close()+Wait() returns promptly instead of
// hanging until DialTimeout expires.
func TestServerCloseCancelsInFlightUpstreamConnectDial(t *testing.T) {
	dialEntered := make(chan struct{})
	dialDone := make(chan error, 1)

	srv := NewServer(Options{
		DialTimeout: 10 * time.Second,
		Dial: func(ctx context.Context, _ string) (net.Conn, error) {
			close(dialEntered)
			<-ctx.Done()
			dialDone <- ctx.Err()
			return nil, ctx.Err()
		},
	})
	started := make(chan struct{})
	origHooks := srv.Events().Hooks
	srv.Events().Hooks = uio.FuncHandler{
		Start: func(ev *uio.Events) {
			if origHooks != nil {
				origHooks.OnStart(ev)
			}
			close(started)
		},
		Stop: func(ev *uio.Events) {
			if origHooks != nil {
				origHooks.OnStop(ev)
			}
		},
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve() }()
	<-started

	ln, err := srv.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cli, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	// SOCKS5 greeting (no auth) + CONNECT 198.51.100.1:443
	if _, err := cli.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		t.Fatal(err)
	}
	var greet [2]byte
	if _, err := cli.Read(greet[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.Write([]byte{0x05, 0x01, 0x00, 0x01, 198, 51, 100, 1, 0x01, 0xBB}); err != nil {
		t.Fatal(err)
	}

	select {
	case <-dialEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream Dial was never entered")
	}

	_ = srv.Close()

	select {
	case <-dialDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("usocks.Server.Close() did not cancel in-flight upstream Dial context")
	}
	_ = <-serveDone
}
