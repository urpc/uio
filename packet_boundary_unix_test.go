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
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// TestPacketBoundarySocketDrainsBurstUnderET reproduces H4: on a message-boundary
// descriptor without unixUDPState (adopted AF_UNIX SOCK_DGRAM socketpair on
// Darwin/Linux, and native unixpacket SOCK_SEQPACKET listener on Linux), one
// recv(2) returns at most one message (n < len(buffer)), so edge-triggered
// readRound must loop until EAGAIN instead of returning early after the first
// short packet and stranding the remaining queued packets in the kernel buffer.
func TestPacketBoundarySocketDrainsBurstUnderET(t *testing.T) {
	t.Run("adopted_dgram_socketpair", func(t *testing.T) {
		fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_DGRAM, 0)
		if err != nil {
			t.Fatalf("Socketpair: %v", err)
		}
		f0 := os.NewFile(uintptr(fds[0]), "sp0")
		peerFile := os.NewFile(uintptr(fds[1]), "sp1")
		defer peerFile.Close()

		nc, err := net.FileConn(f0)
		_ = f0.Close()
		if err != nil {
			t.Fatalf("FileConn: %v", err)
		}

		openEntered := make(chan struct{})
		releaseOpen := make(chan struct{})
		msgs := make(chan string, 8)

		ev := &Events{ReadBufferSize: 4096}
		started := make(chan struct{})
		ev.Hooks = FuncHandler{Start: func(*Events) { close(started) }}
		ev.Handler = FuncHandler{
			Open: func(Conn) {
				close(openEntered)
				<-releaseOpen
			},
			Read: func(c Conn) error {
				chunk := c.PeekChunk()
				if len(chunk) > 0 {
					msgs <- string(chunk)
					_, _ = c.Discard(len(chunk))
				}
				return nil
			},
		}
		serveDone := make(chan error, 1)
		go func() { serveDone <- ev.Serve() }()
		<-started
		t.Cleanup(func() {
			_ = ev.Close(nil)
			<-serveDone
		})

		adoptedCh := make(chan error, 1)
		go func() {
			_, aerr := ev.Adopt(nc)
			adoptedCh <- aerr
		}()

		<-openEntered
		// Enqueue 3 distinct short messages while the turn is held in OnOpen so
		// all 3 sit in the kernel receive buffer before readRound runs once.
		for i := range 3 {
			msg := fmt.Sprintf("pkt-%d", i)
			if _, err := syscall.Write(int(peerFile.Fd()), []byte(msg)); err != nil {
				close(releaseOpen)
				t.Fatalf("write %d: %v", i, err)
			}
		}
		time.Sleep(10 * time.Millisecond)
		close(releaseOpen)

		if err := <-adoptedCh; err != nil {
			t.Fatalf("Adopt: %v", err)
		}

		for i := range 3 {
			want := fmt.Sprintf("pkt-%d", i)
			select {
			case got := <-msgs:
				if got != want {
					t.Fatalf("msg %d = %q, want %q", i, got, want)
				}
			case <-time.After(1500 * time.Millisecond):
				t.Fatalf("timed out waiting for packet %d (%q) — stranded in ET readRound", i, want)
			}
		}
	})

	t.Run("unixpacket_listen_dial", func(t *testing.T) {
		probePath := filepath.Join(t.TempDir(), "probe.sock")
		probeLn, err := net.Listen("unixpacket", probePath)
		if err != nil {
			t.Skipf("unixpacket unsupported on this OS: %v", err)
		}
		_ = probeLn.Close()
		_ = os.Remove(probePath)

		sockPath := filepath.Join(t.TempDir(), "seq.sock")
		openEntered := make(chan struct{})
		releaseOpen := make(chan struct{})
		msgs := make(chan string, 8)

		ev := &Events{ReadBufferSize: 4096}
		started := make(chan struct{})
		ev.Hooks = FuncHandler{Start: func(*Events) { close(started) }}
		ev.Handler = FuncHandler{
			Open: func(Conn) {
				close(openEntered)
				<-releaseOpen
			},
			Read: func(c Conn) error {
				chunk := c.PeekChunk()
				if len(chunk) > 0 {
					msgs <- string(chunk)
					_, _ = c.Discard(len(chunk))
				}
				return nil
			},
		}
		serveDone := make(chan error, 1)
		go func() { serveDone <- ev.Serve() }()
		<-started
		t.Cleanup(func() {
			_ = ev.Close(nil)
			<-serveDone
		})

		if _, err := ev.Listen("unixpacket://" + sockPath); err != nil {
			t.Fatalf("Listen unixpacket: %v", err)
		}
		cli, err := net.Dial("unixpacket", sockPath)
		if err != nil {
			t.Fatalf("Dial unixpacket: %v", err)
		}
		defer cli.Close()

		<-openEntered
		for i := range 3 {
			if _, err := cli.Write([]byte(fmt.Sprintf("seq-%d", i))); err != nil {
				close(releaseOpen)
				t.Fatalf("write %d: %v", i, err)
			}
		}
		time.Sleep(10 * time.Millisecond)
		close(releaseOpen)

		for i := range 3 {
			want := fmt.Sprintf("seq-%d", i)
			select {
			case got := <-msgs:
				if got != want {
					t.Fatalf("msg %d = %q, want %q", i, got, want)
				}
			case <-time.After(1500 * time.Millisecond):
				t.Fatalf("timed out waiting for unixpacket %d (%q)", i, want)
			}
		}
	})
}
