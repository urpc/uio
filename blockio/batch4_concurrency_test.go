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

package blockio_test

import (
	"bytes"
	"errors"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/blockio"
)

// TestDetachWithInstallsNextDriverBeforeResume reproduces M10: when a
// blockio.Conn has paused raw's reads because its receive window filled, and
// extra trailing bytes sit in the kernel socket, DetachWith must install the
// next userdata handler BEFORE resuming reads so the resume turn delivers
// directly to the new handler without requiring an extra manual Wake race.
func TestDetachWithInstallsNextDriverBeforeResume(t *testing.T) {
	const win = 512 << 10
	bcCh := make(chan *blockio.Conn, 1)

	ev := &uio.Events{
		Handler: uio.FuncHandler{
			Open: func(c uio.Conn) {
				bc, err := blockio.Wrap(c)
				if err != nil {
					_ = c.Close()
					return
				}
				bcCh <- bc
			},
			Read: func(c uio.Conn) error {
				if h, ok := c.Userdata().(uio.Handler); ok {
					return h.OnRead(c)
				}
				return nil
			},
			Close: func(c uio.Conn, err error) {
				if h, ok := c.Userdata().(uio.Handler); ok {
					h.OnClose(c, err)
				}
			},
		},
	}
	started := make(chan struct{})
	ev.Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(started) }}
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
	peer, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()

	bc := <-bcCh
	// Stream 2 * win bytes from a background writer so blockio fills its 512 KiB
	// window (pausing raw) while the second 512 KiB remains queued in raw/kernel
	// without deadlocking on macOS loopback socket buffer limits.
	want := bytes.Repeat([]byte("D"), win*2)
	writeDone := make(chan error, 1)
	go func() {
		_, werr := peer.Write(want)
		writeDone <- werr
	}()
	time.Sleep(25 * time.Millisecond)

	var (
		total     atomic.Int32
		prefixLen atomic.Int32
	)
	allDone := make(chan struct{})
	nextDriver := uio.FuncHandler{
		Read: func(c uio.Conn) error {
			n := c.InboundBuffered()
			if n > 0 {
				_, _ = c.Discard(n)
				if int(total.Add(int32(n))+prefixLen.Load()) >= len(want) {
					select {
					case allDone <- struct{}{}:
					default:
					}
				}
			}
			return nil
		},
	}

	_, buffered, err := bc.DetachWith(func(raw uio.Conn, buf []byte) {
		time.Sleep(15 * time.Millisecond)
		prefixLen.Store(int32(len(buf)))
		raw.SetUserdata(nextDriver)
	})
	if err != nil {
		t.Fatalf("DetachWith: %v", err)
	}
	if werr := <-writeDone; werr != nil {
		t.Fatalf("peer.Write: %v", werr)
	}
	if len(buffered)+int(total.Load()) >= len(want) {
		return
	}

	select {
	case <-allDone:
	case <-time.After(800 * time.Millisecond):
		t.Fatalf("nextDriver missed post-detach bytes (buffered=%d, driverRead=%d, want %d)",
			len(buffered), total.Load(), len(want))
	}
}

// TestWriteHonorsSmallOutboundLimitAndWallOnlyDeadlines verifies M14 and L6a.
func TestWriteHonorsSmallOutboundLimitAndWallOnlyDeadlines(t *testing.T) {
	bcCh := make(chan *blockio.Conn, 1)

	ev := &uio.Events{
		MaxOutboundBuffered: 16 << 10,
		Handler: uio.FuncHandler{
			Open: func(c uio.Conn) {
				bc, err := blockio.Wrap(c)
				if err != nil {
					_ = c.Close()
					return
				}
				bcCh <- bc
			},
			Read: func(c uio.Conn) error {
				if h, ok := c.Userdata().(uio.Handler); ok {
					return h.OnRead(c)
				}
				return nil
			},
			Close: func(c uio.Conn, err error) {
				if h, ok := c.Userdata().(uio.Handler); ok {
					h.OnClose(c, err)
				}
			},
		},
	}
	started := make(chan struct{})
	ev.Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(started) }}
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
	peer, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()

	bc := <-bcCh

	// Reader drains peer while bc.Write sends 128 KiB over 16 KiB MaxOutboundBuffered.
	payload := bytes.Repeat([]byte("W"), 128<<10)
	readDone := make(chan []byte, 1)
	go func() {
		buf := make([]byte, len(payload))
		n := 0
		for n < len(buf) {
			k, rerr := peer.Read(buf[n:])
			n += k
			if rerr != nil {
				break
			}
		}
		readDone <- buf[:n]
	}()

	if _, err := bc.Write(payload); err != nil {
		t.Fatalf("bc.Write: %v", err)
	}
	// Without M14, initial piece = 256 KiB triggers 4 ErrOutboundOverflow rejections
	// (256K -> 128K -> 64K -> 32K -> 16K) even on an empty queue! With M14, initial
	// piece is capped at OutboundLimit (16 KiB), so OutboundOverflows on empty start is 0!
	if got := ev.Stats().OutboundOverflows; got >= 4 {
		t.Fatalf("unbounded initial piece caused %d OutboundOverflows (want < 4)", got)
	}
	if got := <-readDone; !bytes.Equal(got, payload) {
		t.Fatalf("received %d bytes, want %d", len(got), len(payload))
	}

	// L6a: wall-only time.Time (no embedded monotonic reading) still unblocks Read.
	wallOnly := time.Unix(0, time.Now().Add(35*time.Millisecond).UnixNano())
	if err := bc.SetReadDeadline(wallOnly); err != nil {
		t.Fatal(err)
	}
	var one [1]byte
	_, rerr := bc.Read(one[:])
	if !errors.Is(rerr, os.ErrDeadlineExceeded) {
		t.Fatalf("Read after wall-only deadline = %v, want os.ErrDeadlineExceeded", rerr)
	}
}
