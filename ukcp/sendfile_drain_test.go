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

package ukcp

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/urpc/uio"
)

// TestSendFileFollowedByCloseOverSmallSendWindowDrainsCleanly reproduces M1a:
// calling uio.SendFile followed immediately by Conn.Close() over an ARQ layer
// (ukcp) whose SendWindow*MSS is smaller than the file must continue delivering
// inbound ACK datagrams and layer timers to ukcp during stackDraining instead
// of discarding socket input and timing out after 5s lingerTimeout.
func TestSendFileFollowedByCloseOverSmallSendWindowDrainsCleanly(t *testing.T) {
	const fileSize = 96 << 10
	want := bytes.Repeat([]byte("Z"), fileSize)

	tmp := filepath.Join(t.TempDir(), "arq_sendfile.bin")
	if err := os.WriteFile(tmp, want, 0o600); err != nil {
		t.Fatal(err)
	}

	opts := Options{
		SendWindow:  16, // ~22 KiB < 96 KiB file: requires multiple ACK rounds during stackDraining!
		RecvWindow:  64,
		MaxBuffered: 64 << 10,
	}

	srvEv := &uio.Events{
		Handler: uio.FuncHandler{
			Open: func(c uio.Conn) {
				f, err := os.Open(tmp)
				if err != nil {
					_ = c.Abort(err)
					return
				}
				_, serr := uio.SendFile(c, f, 0, fileSize)
				_ = f.Close()
				if serr != nil {
					_ = c.Abort(serr)
					return
				}
				_ = c.Close()
			},
		},
	}
	srvStarted := make(chan struct{})
	srvEv.Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(srvStarted) }}
	srvDone := make(chan error, 1)
	go func() { srvDone <- srvEv.Serve() }()
	<-srvStarted
	t.Cleanup(func() {
		_ = srvEv.Close(nil)
		<-srvDone
	})

	ln, err := srvEv.Listen("udp://127.0.0.1:0", uio.WithLayers(ServerLayer(opts)))
	if err != nil {
		t.Fatal(err)
	}

	gotCh := make(chan []byte, 1)
	var recvBuf bytes.Buffer
	cliEv := &uio.Events{
		Handler: uio.FuncHandler{
			Read: func(c uio.Conn) error {
				for {
					chunk := c.PeekChunk()
					if len(chunk) == 0 {
						break
					}
					recvBuf.Write(chunk)
					_, _ = c.Discard(len(chunk))
				}
				if recvBuf.Len() >= fileSize {
					select {
					case gotCh <- append([]byte(nil), recvBuf.Bytes()...):
					default:
					}
				}
				return nil
			},
		},
	}
	cliStarted := make(chan struct{})
	cliEv.Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(cliStarted) }}
	cliDone := make(chan error, 1)
	go func() { cliDone <- cliEv.Serve() }()
	<-cliStarted
	t.Cleanup(func() {
		_ = cliEv.Close(nil)
		<-cliDone
	})

	cliConn, err := cliEv.Dial("udp://"+ln.Addr().String(), uio.WithLayers(ClientLayer(opts)))
	if err != nil {
		t.Fatal(err)
	}
	defer cliConn.Close()
	// Send 1 byte to trigger UDP session establishment on server.
	if _, err := cliConn.Write([]byte("!")); err != nil {
		t.Fatal(err)
	}

	select {
	case got := <-gotCh:
		if !bytes.Equal(got, want) {
			t.Fatalf("received file mismatch (len=%d, want %d)", len(got), len(want))
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatalf("SendFile+Close over ukcp hung during stackDraining (received %d/%d bytes — ACKs were discarded!)",
			recvBuf.Len(), fileSize)
	}

	// Server virtual UDP peer must retire promptly once final ACKs arrive
	// (OnTurnEnd must keep running during stackDraining rather than stranding
	// held output until the 5s lingerTimeout).
	retired := false
	for deadline := time.Now().Add(600 * time.Millisecond); time.Now().Before(deadline); {
		if srvEv.Stats().ActiveConnections == 0 {
			retired = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !retired {
		t.Fatalf("server virtual UDP peer stranded in stackDraining (ActiveConnections=%d, want 0)",
			srvEv.Stats().ActiveConnections)
	}
}
