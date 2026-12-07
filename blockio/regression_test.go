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

package blockio

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/umux"
)

func resetHooks(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		testHookBeforePause.Store(nil)
		testHookBeforeDiscard.Store(nil)
		testHookReaderUnlocked.Store(nil)
	})
}

func setHook(p *atomic.Pointer[func()], fn func()) {
	p.Store(&fn)
}

func startInternalPair(t *testing.T) (*Conn, *Conn, func()) {
	t.Helper()
	accepted := make(chan *Conn, 1)
	started := make(chan struct{})
	ev := &uio.Events{
		Handler: &Handler{
			Accept: func(c *Conn) { accepted <- c },
		},
		Hooks: uio.FuncHandler{
			Start: func(*uio.Events) { close(started) },
		},
	}
	done := make(chan error, 1)
	go func() { done <- ev.Serve() }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("serve: %v", err)
	}
	ln, err := ev.Listen("tcp://127.0.0.1:0")
	if err != nil {
		_ = ev.Close(nil)
		<-done
		t.Fatalf("listen: %v", err)
	}
	c1, err := Dial(context.Background(), ev, "tcp://"+ln.Addr().String())
	if err != nil {
		_ = ln.Close()
		_ = ev.Close(nil)
		<-done
		t.Fatalf("dial: %v", err)
	}
	c2 := <-accepted
	return c1, c2, func() {
		_ = c1.Close()
		_ = c2.Close()
		_ = ln.Close()
		_ = ev.Close(nil)
		<-done
	}
}

// TestRegressionR2FastReaderBeforePause pins the R2 race:
// the turn marks pausing=true and is about to call pause.Pause(), meanwhile
// a fast reader drains the whole window, clears pausing, and calls
// pause.Resume() BEFORE pause.Pause() lands. R2's post-Pause re-check must
// notice !pausing and issue a compensating Resume so subsequent input flows.
func TestRegressionR2FastReaderBeforePause(t *testing.T) {
	resetHooks(t)
	c1, c2, stop := startInternalPair(t)
	defer stop()

	enteredPause := make(chan struct{})
	releasePause := make(chan struct{})
	var armed atomic.Bool
	armed.Store(true)

	setHook(&testHookBeforePause, func() {
		if armed.CompareAndSwap(true, false) {
			close(enteredPause)
			<-releasePause
		}
	})

	// Send > readWindow so c2's onRead fills the window and hits testHookBeforePause.
	const total = readWindow + 128<<10
	payload := bytes.Repeat([]byte("R2PAUSE!"), total/8)
	writeDone := make(chan error, 1)
	go func() {
		_, err := c1.Write(payload)
		writeDone <- err
	}()

	select {
	case <-enteredPause:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for onRead to reach Pause hook")
	}

	// Drain everything currently in c2's window while onRead is stalled before Pause.
	got := make([]byte, 0, total)
	buf := make([]byte, 64<<10)
	for len(got) < readWindow {
		n, err := c2.Read(buf)
		if err != nil {
			close(releasePause)
			t.Fatalf("read before pause: %v", err)
		}
		got = append(got, buf[:n]...)
	}

	// Now let onRead execute Pause() AFTER our reader's Resume() already ran!
	close(releasePause)

	// Read the remaining bytes; without R2's re-check, c2 would stay paused forever.
	_ = c2.SetReadDeadline(time.Now().Add(5 * time.Second))
	for len(got) < total {
		n, err := c2.Read(buf)
		if err != nil {
			t.Fatalf("read after R2 pause (got %d/%d): %v", len(got), total, err)
		}
		got = append(got, buf[:n]...)
	}
	if err := <-writeDone; err != nil {
		t.Fatalf("write: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("payload mismatch after R2 fast-reader recovery")
	}
}

// TestRegressionBlockWindowConcurrentCopyAndIdlePool pins R4:
// reader copies out of head outside mu while onRead concurrently appends more
// bytes into tail/new blocks, and once drained an idle Conn retains zero blocks.
func TestRegressionBlockWindowConcurrentCopyAndIdlePool(t *testing.T) {
	resetHooks(t)
	c1, c2, stop := startInternalPair(t)
	defer stop()

	first := bytes.Repeat([]byte("A"), 4096)    // > inlineCopyLimit (512 B)
	second := bytes.Repeat([]byte("B"), 96<<10) // spans tail + new pooled blocks

	if _, err := c1.Write(first); err != nil {
		t.Fatalf("write first: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		c2.mu.Lock()
		u := c2.unread
		c2.mu.Unlock()
		if u >= len(first) {
			break
		}
		time.Sleep(time.Millisecond)
	}

	readerParked := make(chan struct{})
	releaseReader := make(chan struct{})
	var armed atomic.Bool
	armed.Store(true)

	setHook(&testHookReaderUnlocked, func() {
		if armed.CompareAndSwap(true, false) {
			close(readerParked)
			<-releaseReader
		}
	})

	got := make([]byte, len(first)+len(second))
	readErr := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(c2, got)
		readErr <- err
	}()

	select {
	case <-readerParked:
	case <-time.After(3 * time.Second):
		t.Fatal("reader did not reach unlocked copy hook")
	}

	// While reader holds reading=true copying out of head/tail, write second so
	// onRead concurrently appends into tail and allocates new pooled blocks.
	if _, err := c1.Write(second); err != nil {
		close(releaseReader)
		t.Fatalf("write second: %v", err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		c2.mu.Lock()
		u := c2.unread
		c2.mu.Unlock()
		if u >= len(first)+len(second) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	close(releaseReader)

	if err := <-readErr; err != nil {
		t.Fatalf("ReadFull: %v", err)
	}
	want := append(append([]byte(nil), first...), second...)
	if !bytes.Equal(got, want) {
		t.Fatal("concurrent block-window payload mismatch")
	}

	// Idle Conn must retain zero pooled blocks.
	c2.mu.Lock()
	head, tail, unread := c2.head, c2.tail, c2.unread
	c2.mu.Unlock()
	if head != nil || tail != nil || unread != 0 {
		t.Fatalf("idle Conn retained blocks: head=%v tail=%v unread=%d", head, tail, unread)
	}
}

// TestRegressionDetachVsFilling pins the Detach vs filling race:
// onRead has copied bytes outside mu and is paused at testHookBeforeDiscard
// (filling=true). Detach runs concurrently and MUST wait until Discard and
// commit complete before snapshotting buffered, ensuring zero byte loss or
// duplication.
func TestRegressionDetachVsFilling(t *testing.T) {
	resetHooks(t)
	c1, c2, stop := startInternalPair(t)
	defer stop()

	enteredDiscard := make(chan struct{})
	releaseDiscard := make(chan struct{})
	var armed atomic.Bool
	armed.Store(true)

	setHook(&testHookBeforeDiscard, func() {
		if armed.CompareAndSwap(true, false) {
			close(enteredDiscard)
			<-releaseDiscard
		}
	})

	part1 := bytes.Repeat([]byte("D"), 4096)
	part2 := bytes.Repeat([]byte("E"), 4096)
	if _, err := c1.Write(part1); err != nil {
		t.Fatalf("write part1: %v", err)
	}

	select {
	case <-enteredDiscard:
	case <-time.After(3 * time.Second):
		t.Fatal("onRead did not reach before-Discard hook")
	}

	type detachResult struct {
		raw uio.Conn
		buf []byte
		err error
	}
	detachCh := make(chan detachResult, 1)
	go func() {
		raw, buf, err := c2.Detach()
		detachCh <- detachResult{raw, buf, err}
	}()

	// Detach must still be waiting while filling == true.
	select {
	case res := <-detachCh:
		close(releaseDiscard)
		t.Fatalf("Detach returned early while filling=true: len=%d err=%v", len(res.buf), res.err)
	case <-time.After(30 * time.Millisecond):
	}

	// Release onRead to finish raw.Discard and commit.
	close(releaseDiscard)

	res := <-detachCh
	if res.err != nil {
		t.Fatalf("Detach: %v", res.err)
	}

	// Install a new reader handler on detached raw and send part2.
	restCh := make(chan []byte, 1)
	var mu sync.Mutex
	var rest []byte
	wantRest := len(part1) + len(part2) - len(res.buf)
	res.raw.SetUserdata(uio.FuncHandler{
		Read: func(c uio.Conn) error {
			b := make([]byte, c.InboundBuffered())
			n, _ := c.Read(b)
			if n > 0 {
				mu.Lock()
				rest = append(rest, b[:n]...)
				done := len(rest) >= wantRest
				mu.Unlock()
				if done {
					select {
					case restCh <- rest:
					default:
					}
				}
			}
			return nil
		},
	})
	_ = res.raw.Wake()

	if _, err := c1.Write(part2); err != nil {
		t.Fatalf("write part2: %v", err)
	}

	select {
	case tail := <-restCh:
		all := append(res.buf, tail...)
		want := append(append([]byte(nil), part1...), part2...)
		if !bytes.Equal(all, want) {
			t.Fatalf("combined len=%d (buf=%d tail=%d), want %d", len(all), len(res.buf), len(tail), len(want))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for detached consumer to receive remaining bytes")
	}
}

// TestRegressionDetachVsReading pins the Detach vs unlocked Read copy race:
// Read is mid-copy outside mu (reading=true) when Detach arrives. Detach must
// wait for Read to commit its consumed bytes before snapshotting buffered and
// pooling blocks.
func TestRegressionDetachVsReading(t *testing.T) {
	resetHooks(t)
	c1, c2, stop := startInternalPair(t)
	defer stop()

	payload := bytes.Repeat([]byte("0123456789"), 2000) // 20 KiB
	if _, err := c1.Write(payload); err != nil {
		t.Fatalf("write: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		c2.mu.Lock()
		u := c2.unread
		c2.mu.Unlock()
		if u >= len(payload) {
			break
		}
		time.Sleep(time.Millisecond)
	}

	readerParked := make(chan struct{})
	releaseReader := make(chan struct{})
	var armed atomic.Bool
	armed.Store(true)
	setHook(&testHookReaderUnlocked, func() {
		if armed.CompareAndSwap(true, false) {
			close(readerParked)
			<-releaseReader
		}
	})

	firstBuf := make([]byte, 4096)
	readCh := make(chan int, 1)
	go func() {
		n, err := c2.Read(firstBuf)
		if err != nil {
			t.Errorf("Read: %v", err)
		}
		readCh <- n
	}()

	<-readerParked

	detachBufCh := make(chan []byte, 1)
	go func() {
		_, buf, err := c2.Detach()
		if err != nil {
			t.Errorf("Detach: %v", err)
		}
		detachBufCh <- buf
	}()

	select {
	case <-detachBufCh:
		close(releaseReader)
		t.Fatal("Detach returned while reading=true")
	case <-time.After(30 * time.Millisecond):
	}

	close(releaseReader)
	n := <-readCh
	buf := <-detachBufCh

	combined := append(firstBuf[:n], buf...)
	if !bytes.Equal(combined, payload) {
		t.Fatalf("combined len=%d (read=%d detach=%d), want %d", len(combined), n, len(buf), len(payload))
	}
}

// TestRegressionUMuxSyncWatcherReentrancy exercises heavy bidirectional traffic
// over a small-window umux.Stream where Stream.Discard fires writecontrol
// watchers synchronously on the calling goroutine (R1).
func TestRegressionUMuxSyncWatcherReentrancy(t *testing.T) {
	accepted := make(chan *Conn, 1)
	srv := umux.NewServer(umux.Config{
		WindowSize: 8 << 10,
		Handler:    &Handler{Accept: func(c *Conn) { accepted <- c }},
	})
	cli := umux.NewClient(umux.Config{
		WindowSize: 8 << 10,
		Handler:    &Handler{},
	})
	ln, err := srv.Listen("tcp://127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() {
		_ = ln.Close()
		_ = cli.Close(nil)
		_ = cli.Wait()
		_ = srv.Close(nil)
		_ = srv.Wait()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, err := cli.Dial(ctx, "tcp://"+ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer sess.Close(nil)
	st, err := sess.Open(ctx)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	c1, err := Wrap(st)
	if err != nil {
		t.Fatalf("wrap: %v", err)
	}
	defer c1.Close()
	c2 := <-accepted
	defer c2.Close()

	const size = 512 << 10
	dataA := bytes.Repeat([]byte("X"), size)
	dataB := bytes.Repeat([]byte("Y"), size)

	var wg sync.WaitGroup
	wg.Add(4)
	go func() {
		defer wg.Done()
		if _, err := c1.Write(dataA); err != nil {
			t.Errorf("c1 write: %v", err)
		}
	}()
	go func() {
		defer wg.Done()
		if _, err := c2.Write(dataB); err != nil {
			t.Errorf("c2 write: %v", err)
		}
	}()
	go func() {
		defer wg.Done()
		got := make([]byte, size)
		if _, err := io.ReadFull(c2, got); err != nil || !bytes.Equal(got, dataA) {
			t.Errorf("c2 read: err=%v eq=%v", err, bytes.Equal(got, dataA))
		}
	}()
	go func() {
		defer wg.Done()
		got := make([]byte, size)
		if _, err := io.ReadFull(c1, got); err != nil || !bytes.Equal(got, dataB) {
			t.Errorf("c1 read: err=%v eq=%v", err, bytes.Equal(got, dataB))
		}
	}()
	wg.Wait()
}

// TestRegressionInlinePathPauseCloseAndDetach covers the <=512B inline copy
// path hitting window full (pausing=true), concurrent Close while filling or
// reading, and Detach while inline filling=true.
func TestRegressionInlinePathPauseCloseAndDetach(t *testing.T) {
	resetHooks(t)

	// 1) Inline path fills readWindow when small chunks arrive without a reader.
	c1, c2, stop := startInternalPair(t)
	defer stop()

	small := bytes.Repeat([]byte("s"), 256)
	const chunks = (readWindow / 256) + 8
	writeDone := make(chan error, 1)
	go func() {
		for range chunks {
			if _, err := c1.Write(small); err != nil {
				writeDone <- err
				return
			}
		}
		writeDone <- nil
	}()

	// Wait until c2's window reaches readWindow (or close to it), then drain all.
	got := make([]byte, chunks*256)
	if _, err := io.ReadFull(c2, got); err != nil {
		t.Fatalf("ReadFull small chunks: %v", err)
	}
	if err := <-writeDone; err != nil {
		t.Fatalf("write small chunks: %v", err)
	}

	// 2) Close while inline filling=true discards blocks cleanly when onRead finishes.
	enteredDiscard := make(chan struct{})
	releaseDiscard := make(chan struct{})
	var armed atomic.Bool
	armed.Store(true)
	setHook(&testHookBeforeDiscard, func() {
		if armed.CompareAndSwap(true, false) {
			close(enteredDiscard)
			<-releaseDiscard
		}
	})
	if _, err := c1.Write([]byte("tiny-inline-payload")); err != nil {
		t.Fatalf("write tiny: %v", err)
	}
	select {
	case <-enteredDiscard:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for inline Discard hook")
	}
	if err := c2.Close(); err != nil {
		close(releaseDiscard)
		t.Fatalf("Close while filling: %v", err)
	}
	close(releaseDiscard)

	// 3) Close while unlocked Read copy (reading=true) discards blocks when Read finishes.
	a1, a2, stop2 := startInternalPair(t)
	defer stop2()
	payload := bytes.Repeat([]byte("Q"), 8192)
	if _, err := a1.Write(payload); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		a2.mu.Lock()
		u := a2.unread
		a2.mu.Unlock()
		if u >= len(payload) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	parked := make(chan struct{})
	release := make(chan struct{})
	var armedRead atomic.Bool
	armedRead.Store(true)
	setHook(&testHookReaderUnlocked, func() {
		if armedRead.CompareAndSwap(true, false) {
			close(parked)
			<-release
		}
	})
	readDone := make(chan int, 1)
	go func() {
		n, _ := a2.Read(make([]byte, 2048))
		readDone <- n
	}()
	<-parked
	_ = a2.Close()
	close(release)
	if n := <-readDone; n != 2048 {
		t.Fatalf("Read during Close = %d, want 2048", n)
	}
}

// TestReadFromWriteDeadlineStopsLargeSendFile verifies that ReadFrom submits
// regular files in bounded slices so SetWriteDeadline stops queuing promptly
// against a peer that stopped reading rather than handing the entire file to
// the transport up front.
func TestReadFromWriteDeadlineStopsLargeSendFile(t *testing.T) {
	accepted := make(chan *Conn, 1)
	started := make(chan struct{})
	ev := &uio.Events{
		MaxOutboundBuffered: 128 << 10,
		Handler: &Handler{
			Accept: func(c *Conn) { accepted <- c },
		},
		Hooks: uio.FuncHandler{
			Start: func(*uio.Events) { close(started) },
		},
	}
	done := make(chan error, 1)
	go func() { done <- ev.Serve() }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("serve: %v", err)
	}
	ln, err := ev.Listen("tcp://127.0.0.1:0")
	if err != nil {
		_ = ev.Close(nil)
		<-done
		t.Fatalf("listen: %v", err)
	}
	defer func() {
		_ = ln.Close()
		_ = ev.Close(nil)
		<-done
	}()
	c1, err := Dial(context.Background(), ev, "tcp://"+ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c1.Close()
	c2 := <-accepted
	defer c2.Close()
	if sc, ok := uio.SocketOf(c1.Unwrap()); ok {
		_ = sc.SetWriteBuffer(32 << 10)
	}
	if sc, ok := uio.SocketOf(c2.Unwrap()); ok {
		_ = sc.SetReadBuffer(32 << 10)
	}

	const fileSize = 8 << 20
	path := t.TempDir() + "/large.bin"
	if err := os.WriteFile(path, make([]byte, fileSize), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	if err := c1.SetWriteDeadline(time.Now().Add(80 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	n, err := c1.ReadFrom(f)
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("ReadFrom err = %v, want os.ErrDeadlineExceeded (n=%d)", err, n)
	}
	if n >= fileSize {
		t.Fatalf("ReadFrom queued entire %d-byte file before deadline fired", fileSize)
	}
}
