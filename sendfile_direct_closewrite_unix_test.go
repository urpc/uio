//go:build (linux || darwin || netbsd || freebsd || openbsd || dragonfly) && !stdio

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
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestSendFileOffTurnCloseWriteRaceDoesNotAbortHalfOpen reproduces H3: when an
// off-turn SendFile passes its initial outputClosed() check and a concurrent
// CloseWrite shuts the socket's writing half before SendFile claims direct
// send, SendFile must recheck closure after claiming and return net.ErrClosed
// instead of executing sendfile(2) on SHUT_WR (EPIPE) and tearing down the
// still-open reading half of an AllowHalfOpen connection.
func TestSendFileOffTurnCloseWriteRaceDoesNotAbortHalfOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "payload.bin")
	if err := os.WriteFile(path, bytes.Repeat([]byte("S"), 64<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	connCh := make(chan Conn, 1)
	readCh := make(chan string, 1)
	closeCh := make(chan error, 1)

	ev := &Events{AllowHalfOpen: true}
	started := make(chan struct{})
	ev.Hooks = FuncHandler{Start: func(*Events) { close(started) }}
	ev.Handler = FuncHandler{
		Open: func(c Conn) { connCh <- c },
		Read: func(c Conn) error {
			chunk := c.PeekChunk()
			if len(chunk) > 0 {
				msg := string(chunk)
				_, _ = c.Discard(len(chunk))
				readCh <- msg
			}
			return nil
		},
		Close: func(_ Conn, err error) { closeCh <- err },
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
	cli, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	_ = cli.SetDeadline(time.Now().Add(5 * time.Second))

	srvConn := <-connCh

	hookFn := func(fc *fdConn) {
		_ = srvConn.CloseWrite()
		// Wait for the turn's shutWrite to execute shutdown(fd, SHUT_WR).
		deadline := time.Now().Add(2 * time.Second)
		for fc.writeState.Load()&writeShutDoneFlag == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
	}
	testHookBeforeSendFileClaim.Store(&hookFn)
	defer testHookBeforeSendFileClaim.Store(nil)

	n, sErr := SendFile(srvConn, f, 0, 64<<10)
	if n != 0 || !errors.Is(sErr, net.ErrClosed) {
		t.Fatalf("SendFile racing CloseWrite = (%d, %v), want (0, net.ErrClosed)", n, sErr)
	}

	// Client must observe clean FIN (0 bytes) from CloseWrite, then send a
	// message back on the still-open client->server half.
	got, rErr := io.ReadAll(cli)
	if rErr != nil || len(got) != 0 {
		t.Fatalf("client ReadAll after CloseWrite = (%d, %v), want (0, nil)", len(got), rErr)
	}
	if _, err := cli.Write([]byte("half-open-reply")); err != nil {
		t.Fatalf("client write on open half failed: %v", err)
	}

	select {
	case msg := <-readCh:
		if msg != "half-open-reply" {
			t.Fatalf("server read = %q, want half-open-reply", msg)
		}
	case err := <-closeCh:
		t.Fatalf("server half-open connection aborted prematurely before reading reply: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for server to receive reply on open read half")
	}

	_ = cli.Close()
	select {
	case cErr := <-closeCh:
		if cErr != nil && !errors.Is(cErr, io.EOF) {
			t.Fatalf("final OnClose err = %v, want nil or io.EOF", cErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for final OnClose")
	}
}
