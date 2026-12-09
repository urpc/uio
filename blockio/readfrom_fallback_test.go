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
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/blockio"
)

// TestConnReadFromUserspaceFallback exercises blockio.Conn.ReadFrom when
// uio.SendFile refuses the range with ErrOutboundOverflow (e.g., on a layered
// connection with a small MaxOutboundBuffered), forcing the chunked userspace
// fallback loop for both *os.File and *io.LimitedReader sources.
func TestConnReadFromUserspaceFallback(t *testing.T) {
	payload := bytes.Repeat([]byte("blockio-fallback-chunk-"), 8192) // ~184 KiB
	path := filepath.Join(t.TempDir(), "payload.bin")
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	connCh := make(chan net.Conn, 1)
	ev := &uio.Events{MaxOutboundBuffered: 16 << 10}
	started := make(chan struct{})
	ev.Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(started) }}
	ev.Handler = &blockio.Handler{
		Accept: func(c *blockio.Conn) {
			connCh <- c
		},
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- ev.Serve() }()
	<-started
	t.Cleanup(func() {
		_ = ev.Close(nil)
		<-serveDone
	})

	ln, err := ev.Listen("127.0.0.1:0", uio.WithLayers(uio.PassThroughLayer))
	if err != nil {
		t.Fatal(err)
	}
	cli, err := net.DialTimeout("tcp", ln.Addr().String(), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	_ = cli.SetDeadline(time.Now().Add(10 * time.Second))

	srvConn := <-connCh

	// Copy first 96 KiB via *io.LimitedReader and the remainder via *os.File.
	// Pre-fill the outbound queue slightly so the initial SendFile sees
	// OutboundBuffered > 0 and exercises both retry and userspace fallback.
	const prefixLen = 12 << 10
	prefix := bytes.Repeat([]byte("P"), prefixLen)
	const limitLen = 96 << 10

	errCh := make(chan error, 1)
	go func() {
		defer srvConn.Close()
		f, err := os.Open(path)
		if err != nil {
			errCh <- err
			return
		}
		defer f.Close()

		if _, err := srvConn.Write(prefix); err != nil {
			errCh <- err
			return
		}
		lr := &io.LimitedReader{R: f, N: limitLen}
		n1, err := io.Copy(srvConn, lr)
		if err != nil {
			errCh <- err
			return
		}
		if n1 != limitLen || lr.N != 0 {
			errCh <- fmt.Errorf("limited copy: n=%d rem=%d, want %d/0", n1, lr.N, limitLen)
			return
		}
		n2, err := io.Copy(srvConn, f)
		if err != nil {
			errCh <- err
			return
		}
		if wantN2 := int64(len(payload) - limitLen); n2 != wantN2 {
			errCh <- fmt.Errorf("tail copy: n=%d, want %d", n2, wantN2)
			return
		}
		errCh <- nil
	}()

	got, err := io.ReadAll(cli)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("server copy: %v", err)
	}
	want := append(prefix, payload...)
	if !bytes.Equal(got, want) {
		t.Fatalf("got %d bytes, want %d bytes", len(got), len(want))
	}
}

// TestConnReadFromUMuxUserspaceFallback exercises blockio.Conn.ReadFrom over a
// umux stream whose SendFile buffers in userspace and refuses ranges larger
// than the stream window with ErrOutboundOverflow, triggering the chunked
// userspace fallback loop for both *io.LimitedReader and *os.File.
func TestConnReadFromUMuxUserspaceFallback(t *testing.T) {
	payload := bytes.Repeat([]byte("umux-readfrom-fallback!"), 24000) // ~552 KiB > default 256 KiB umux window
	path := filepath.Join(t.TempDir(), "umux-payload.bin")
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	cliConn, srvConn, cleanup, err := makeUMuxPipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	_ = cliConn.SetDeadline(time.Now().Add(10 * time.Second))
	_ = srvConn.SetDeadline(time.Now().Add(10 * time.Second))

	const limitLen = 300 << 10
	// Delay client reads briefly until the server fills umux's 256 KiB stream
	// window and triggers SendFile -> ErrOutboundOverflow -> ReadFrom fallback.
	startRead := make(chan struct{})
	errCh := make(chan error, 1)
	go func() {
		defer srvConn.Close()
		f, err := os.Open(path)
		if err != nil {
			errCh <- err
			return
		}
		defer f.Close()
		// Pre-fill 240 KiB of the 256 KiB stream window so the 256 KiB SendFile
		// range overflows umux's window on both native and stdio backends.
		if _, err := srvConn.Write(bytes.Repeat([]byte("W"), 240<<10)); err != nil {
			close(startRead)
			errCh <- err
			return
		}
		go func() {
			time.Sleep(25 * time.Millisecond)
			close(startRead)
		}()
		lr := &io.LimitedReader{R: f, N: limitLen}
		n1, err := io.Copy(srvConn, lr)
		if err != nil {
			errCh <- err
			return
		}
		if n1 != limitLen || lr.N != 0 {
			errCh <- fmt.Errorf("limited copy: n=%d rem=%d, want %d/0", n1, lr.N, limitLen)
			return
		}
		n2, err := io.Copy(srvConn, f)
		if err != nil {
			errCh <- err
			return
		}
		if wantN2 := int64(len(payload) - limitLen); n2 != wantN2 {
			errCh <- fmt.Errorf("tail copy: n=%d, want %d", n2, wantN2)
			return
		}
		errCh <- nil
	}()

	<-startRead
	got, err := io.ReadAll(cliConn)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("umux server ReadFrom: %v", err)
	}
	want := append(bytes.Repeat([]byte("W"), 240<<10), payload...)
	if !bytes.Equal(got, want) {
		t.Fatalf("got %d bytes, want %d bytes", len(got), len(want))
	}
}

type blockingReader struct{ unblock <-chan struct{} }

func (b blockingReader) Read([]byte) (int, error) {
	<-b.unblock
	return 0, io.EOF
}

// TestConnReadFromOnTurnImmediateErr verifies that Conn.ReadFrom called on the
// connection's own turn fails immediately with blockio.ErrOnTurn, even for an
// empty file, a zero-limit LimitedReader, or a blocking non-file reader.
func TestConnReadFromOnTurnImmediateErr(t *testing.T) {
	dir := t.TempDir()
	emptyPath := filepath.Join(dir, "empty.bin")
	if err := os.WriteFile(emptyPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	nonEmptyPath := filepath.Join(dir, "data.bin")
	if err := os.WriteFile(nonEmptyPath, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	unblock := make(chan struct{})
	t.Cleanup(func() { close(unblock) })

	resultCh := make(chan error, 1)
	var h blockio.Handler
	var bound *blockio.Conn
	ev := &uio.Events{}
	started := make(chan struct{})
	ev.Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(started) }}
	ev.Handler = uio.FuncHandler{
		Open: func(raw uio.Conn) {
			h.OnOpen(raw)
			c := blockio.Of(raw)
			if c == nil {
				resultCh <- errors.New("blockio.Of returned nil after OnOpen")
				return
			}
			bound = c
		},
		Read: func(raw uio.Conn) error {
			emptyFile, err := os.Open(emptyPath)
			if err != nil {
				resultCh <- err
				return err
			}
			defer emptyFile.Close()
			if n, err := bound.ReadFrom(emptyFile); n != 0 || !errors.Is(err, blockio.ErrOnTurn) {
				resultCh <- errors.New("empty file ReadFrom on turn did not return ErrOnTurn")
				return nil
			}

			dataFile, err := os.Open(nonEmptyPath)
			if err != nil {
				resultCh <- err
				return err
			}
			defer dataFile.Close()
			if n, err := bound.ReadFrom(&io.LimitedReader{R: dataFile, N: 0}); n != 0 || !errors.Is(err, blockio.ErrOnTurn) {
				resultCh <- errors.New("zero-limit LimitedReader ReadFrom on turn did not return ErrOnTurn")
				return nil
			}

			if n, err := bound.ReadFrom(blockingReader{unblock: unblock}); n != 0 || !errors.Is(err, blockio.ErrOnTurn) {
				resultCh <- errors.New("blocking non-file ReadFrom on turn did not return ErrOnTurn")
				return nil
			}

			resultCh <- nil
			_ = raw.Close()
			return nil
		},
		Close: func(raw uio.Conn, err error) {
			h.OnClose(raw, err)
		},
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
	cli, err := net.DialTimeout("tcp", ln.Addr().String(), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	if _, err := cli.Write([]byte("trigger")); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-resultCh:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for on-turn ReadFrom checks")
	}
}
