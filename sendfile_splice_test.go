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
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// patternFile writes size bytes whose values follow their offsets, so a
// misplaced byte shows where it came from.
func patternFile(t *testing.T, size int) (string, []byte) {
	t.Helper()
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i*31 + i>>11)
	}
	path := filepath.Join(t.TempDir(), "pattern")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path, data
}

// dialServed dials a fresh listener of ev, started with startServing,
// and returns the client end.
func dialServed(t *testing.T, ev *Events, opts ...ListenOption) net.Conn {
	t.Helper()
	stop := startServing(t, ev)
	t.Cleanup(stop)
	ln, err := ev.Listen("127.0.0.1:0", opts...)
	if err != nil {
		t.Fatal(err)
	}
	cli, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	_ = cli.SetDeadline(time.Now().Add(20 * time.Second))
	return cli
}

type lowerStub struct {
	Lower
	buf bytes.Buffer
}

func (c *lowerStub) WriteOwned(b *Buffer) (int, error) {
	defer ReleaseBuffer(b)
	return c.buf.Write(b.Bytes())
}

// A Lower that is no uio connection gets the range as pooled buffers; the
// range is checked against the file before anything is written.
func TestSendFileToAnyLowerWritesBuffers(t *testing.T) {
	path, data := patternFile(t, 64<<10)
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := SendFile(nil, f, 0, 1); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("SendFile(nil conn) = %v, want ErrUnsupported", err)
	}
	stub := &lowerStub{}
	if _, err := SendFile(stub, nil, 0, 1); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("SendFile(nil file) = %v, want os.ErrInvalid", err)
	}
	if n, err := SendFile(stub, f, 0, 0); n != 0 || err != nil {
		t.Fatalf("SendFile of nothing = (%d, %v)", n, err)
	}
	if _, err := SendFile(stub, f, int64(len(data)), 64); !errors.Is(err, io.ErrUnexpectedEOF) || stub.buf.Len() != 0 {
		t.Fatalf("SendFile past the end = %v with %d bytes written", err, stub.buf.Len())
	}
	if _, err := f.Seek(128, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if n, err := SendFile(stub, f, -1, 1024); n != 1024 || err != nil || !bytes.Equal(stub.buf.Bytes(), data[128:1152]) {
		t.Fatalf("SendFile from the position = (%d, %v)", n, err)
	}
	if pos, _ := f.Seek(0, io.SeekCurrent); pos != 1152 {
		t.Fatalf("position %d after sending 1024 bytes from 128", pos)
	}
	closed, err := os.CreateTemp(t.TempDir(), "closed-*")
	if err != nil {
		t.Fatal(err)
	}
	_ = closed.Close()
	if _, err := SendFile(stub, closed, -1, 10); err == nil {
		t.Fatal("SendFile from a closed file's position succeeded")
	}
	if _, err := SendFile(stub, closed, 0, -1); err == nil {
		t.Fatal("SendFile of a closed file succeeded")
	}
}

// On a turn, ranges sent in pieces, and the writes before and after them of
// every kind, leave in the order they were made.
func TestSendFileOnATurnKeepsWriteOrder(t *testing.T) {
	path, data := patternFile(t, 512<<10)
	header := []byte("HTTP/1.1 200 OK\r\nContent-Length: 524288\r\n\r\n")
	trailer := []byte("\r\n--END-OF-THE-FILE-RESPONSE--\r\n")
	ev := &Events{MaxOutboundBuffered: 2 << 20}
	ev.Handler = FuncHandler{Read: func(c Conn) error {
		_, _ = c.Discard(-1)
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		if _, err := c.Write(header); err != nil {
			return err
		}
		half := int64(len(data) / 2)
		if n, err := SendFile(c, f, 0, half); n != half || err != nil {
			t.Errorf("SendFile of the first half = (%d, %v)", n, err)
		}
		if _, err := f.Seek(half, io.SeekStart); err != nil {
			return err
		}
		if n, err := SendFile(c, f, -1, -1); n != half || err != nil {
			t.Errorf("SendFile of the rest = (%d, %v)", n, err)
		}
		if _, err := c.Write(trailer[:8]); err != nil {
			return err
		}
		if _, err := c.Writev([][]byte{trailer[8:16]}); err != nil {
			return err
		}
		tail := AcquireBuffer(len(trailer) - 16)
		_, _ = tail.Write(trailer[16:])
		if _, err := c.WriteOwned(tail); err != nil {
			return err
		}
		return c.Close()
	}}
	cli := dialServed(t, ev)
	if _, err := cli.Write([]byte("GET")); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(cli)
	if err != nil {
		t.Fatal(err)
	}
	want := append(append(append([]byte(nil), header...), data...), trailer...)
	if !bytes.Equal(got, want) {
		t.Fatalf("the peer got %d bytes in another order than header, file and trailer (%d)", len(got), len(want))
	}
}

type sendFileWrapperConn struct {
	Conn
}

func (w sendFileWrapperConn) Unwrap() Conn { return w.Conn }

// SendFile unwraps decorator connections implementing Unwrapper, preserving
// both native zero-copy on plain sockets and MaxOutboundBuffered / overflow
// accounting on layered stacks.
func TestSendFileUnwrapsDecoratorConn(t *testing.T) {
	t.Run("plain-socket-wrapper", func(t *testing.T) {
		path, data := patternFile(t, 128<<10)
		ev := &Events{}
		ev.Handler = FuncHandler{Read: func(c Conn) error {
			_, _ = c.Discard(-1)
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer f.Close()
			if n, err := SendFile(sendFileWrapperConn{c}, f, 0, -1); n != int64(len(data)) || err != nil {
				t.Errorf("SendFile via wrapper = (%d, %v), want (%d, nil)", n, err, len(data))
			}
			return c.Close()
		}}
		cli := dialServed(t, ev)
		if _, err := cli.Write([]byte("go")); err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(cli)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, data) {
			t.Fatalf("got %d bytes, want %d", len(got), len(data))
		}
	})

	t.Run("layered-wrapper-enforces-budget-and-stats", func(t *testing.T) {
		path, data := patternFile(t, 128<<10)
		firstErr := make(chan error, 1)
		secondErr := make(chan error, 1)
		ev := &Events{MaxOutboundBuffered: 32 << 10}
		ev.Handler = FuncHandler{Read: func(c Conn) error {
			_, _ = c.Discard(-1)
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer f.Close()
			// First range is admitted whole while queue is under the limit,
			// matching plain native and stdio sockets.
			_, err1 := SendFile(sendFileWrapperConn{c}, f, 0, -1)
			firstErr <- err1
			// Second range arrives while the queue is already over the limit
			// and must be refused with ErrOutboundOverflow + stats accounting.
			_, err2 := SendFile(sendFileWrapperConn{c}, f, 0, 1)
			secondErr <- err2
			return c.Close()
		}}
		cli := dialServed(t, ev, WithLayers(PassThroughLayer))
		if _, err := cli.Write([]byte("go")); err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(cli)
		if err != nil {
			t.Fatal(err)
		}
		if err := <-firstErr; err != nil {
			t.Fatalf("first SendFile via layered wrapper = %v, want nil", err)
		}
		if err := <-secondErr; !errors.Is(err, ErrOutboundOverflow) {
			t.Fatalf("second SendFile via layered wrapper = %v, want ErrOutboundOverflow", err)
		}
		if !bytes.Equal(got, data) {
			t.Fatalf("layered wrapper received %d bytes, want %d", len(got), len(data))
		}
		if got := ev.Stats().OutboundOverflows; got == 0 {
			t.Fatalf("Stats().OutboundOverflows = %d, want > 0", got)
		}
	})
}

// SendFile admits regular files larger than MaxOutboundBuffered whole on plain
// sockets (both native and stdio) and layered stacks alike, keeps strict FIFO
// order with Write calls before and after it, closes the source file early
// without losing data, and drains cleanly through Close and CloseWrite.
func TestSendFileUnifiedAdmissionAndFIFO(t *testing.T) {
	const size = 256 << 10
	path, data := patternFile(t, size)
	prefix := []byte("HEAD:")
	suffix := []byte(":TAIL")
	want := make([]byte, 0, len(prefix)+len(data)+len(suffix))
	want = append(want, prefix...)
	want = append(want, data...)
	want = append(want, suffix...)

	cases := []struct {
		name string
		opts []ListenOption
	}{
		{"plain", nil},
		{"layered", []ListenOption{WithLayers(PassThroughLayer)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev := &Events{MaxOutboundBuffered: 32 << 10}
			ev.Handler = FuncHandler{Read: func(c Conn) error {
				_, _ = c.Discard(-1)
				if _, err := c.Write(prefix); err != nil {
					t.Errorf("Write prefix: %v", err)
					return err
				}
				f, err := os.Open(path)
				if err != nil {
					return err
				}
				n, err := SendFile(c, f, 0, -1)
				_ = f.Close() // must remain readable from the duplicated descriptor
				if err != nil || n != int64(len(data)) {
					t.Errorf("SendFile = (%d, %v), want (%d, nil)", n, err, len(data))
					return err
				}
				// Queue is now over MaxOutboundBuffered, so an immediate follow-up
				// Write/SendFile must be refused while the file is queued.
				if _, err := SendFile(c, f, 0, 1); err == nil {
					t.Errorf("SendFile on closed file succeeded")
				}
				return c.Close()
			}}
			cli := dialServed(t, ev, tc.opts...)
			if _, err := cli.Write([]byte("go")); err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(cli)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want[:len(prefix)+len(data)]) {
				t.Fatalf("%s: got %d bytes, want %d", tc.name, len(got), len(prefix)+len(data))
			}
		})

		t.Run(tc.name+"-fifo-with-trailing-write", func(t *testing.T) {
			ev := &Events{} // unlimited so trailing Write queues right behind SendFile
			ev.Handler = FuncHandler{Read: func(c Conn) error {
				_, _ = c.Discard(-1)
				if _, err := c.Write(prefix); err != nil {
					return err
				}
				f, err := os.Open(path)
				if err != nil {
					return err
				}
				n, err := SendFile(c, f, 0, -1)
				_ = f.Close()
				if err != nil || n != int64(len(data)) {
					t.Errorf("SendFile = (%d, %v)", n, err)
					return err
				}
				if _, err := c.Write(suffix); err != nil {
					t.Errorf("Write suffix: %v", err)
					return err
				}
				return c.Close()
			}}
			cli := dialServed(t, ev, tc.opts...)
			if _, err := cli.Write([]byte("go")); err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(cli)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("%s FIFO mismatch: got %d bytes, want %d", tc.name, len(got), len(want))
			}
		})
	}
}

// A layered layer's trailing bytes behind a SendFile range must keep FIFO order
// against concurrent Write calls from another goroutine even while pumpFiles is
// executing OnWrite on the last trailing block.
func TestSendFileLayeredTrailingWriteFIFO(t *testing.T) {
	const fileSize = 64 << 10
	path, fileData := patternFile(t, fileSize)
	trail := []byte("TRAIL-MARKER-001")
	concurrent := []byte("CONCURRENT-AFTER-TRAIL-002")

	inTrailOnWrite := make(chan struct{})
	releaseTrail := make(chan struct{})
	var armed atomic.Bool
	var once sync.Once

	hookLayer := trailingHookLayerFactory(func(ctx LayerContext, p []byte) (int, error) {
		if armed.Load() && bytes.Contains(p, trail) {
			once.Do(func() { close(inTrailOnWrite) })
			<-releaseTrail
		}
		return ctx.Lower().Write(p)
	})

	connCh := make(chan Conn, 1)
	ev := &Events{}
	ev.Handler = FuncHandler{
		Read: func(c Conn) error {
			_, _ = c.Discard(-1)
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			n, err := SendFile(c, f, 0, -1)
			_ = f.Close()
			if err != nil || n != int64(len(fileData)) {
				t.Errorf("SendFile = (%d, %v)", n, err)
				return err
			}
			armed.Store(true)
			if _, err := c.Write(trail); err != nil {
				t.Errorf("Write trail: %v", err)
				return err
			}
			connCh <- c
			return nil
		},
	}

	cli := dialServed(t, ev, WithLayers(hookLayer))
	if _, err := cli.Write([]byte("go")); err != nil {
		t.Fatal(err)
	}
	srvConn := <-connCh

	select {
	case <-inTrailOnWrite:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for trailing OnWrite")
	}

	// While pumpFiles is inside OnWrite(trail), an external Write must queue
	// behind trail instead of bypassing the file queue ahead of it.
	writeErr := make(chan error, 1)
	go func() {
		_, err := srvConn.Write(concurrent)
		if err == nil {
			err = srvConn.Close()
		}
		writeErr <- err
	}()

	// Give the concurrent Write a moment to run against the live queue before
	// releasing trail's OnWrite.
	time.Sleep(20 * time.Millisecond)
	close(releaseTrail)

	if err := <-writeErr; err != nil {
		t.Fatalf("concurrent write/close: %v", err)
	}

	want := make([]byte, 0, len(fileData)+len(trail)+len(concurrent))
	want = append(want, fileData...)
	want = append(want, trail...)
	want = append(want, concurrent...)
	got, err := io.ReadAll(cli)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("FIFO order violated: got %d bytes, want %d (tail=%q)", len(got), len(want), got[max(0, len(got)-64):])
	}
}

type trailingHookLayerFactory func(LayerContext, []byte) (int, error)

func (f trailingHookLayerFactory) Attach(LayerContext) LayerHandler {
	return &trailingHookLayer{onWrite: f}
}

type trailingHookLayer struct {
	PassThrough
	onWrite func(LayerContext, []byte) (int, error)
}

func (l *trailingHookLayer) OnWrite(ctx LayerContext, p []byte) (int, error) {
	return l.onWrite(ctx, p)
}

// Graceful Close on a layered connection with a queued SendFile range must still
// respect LingerTimeout when the peer stops reading, closing the connection and
// releasing duplicated file descriptors instead of hanging indefinitely.
func TestSendFileLayeredGracefulCloseBoundsStalledPeer(t *testing.T) {
	saved := lingerTimeout
	lingerTimeout = 150 * time.Millisecond
	t.Cleanup(func() { lingerTimeout = saved })

	const fileSize = 8 << 20
	path, _ := patternFile(t, fileSize)

	closed := make(chan struct{})
	ev := &Events{MaxOutboundBuffered: 32 << 10}
	ev.Handler = FuncHandler{
		Read: func(c Conn) error {
			_, _ = c.Discard(-1)
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			_, err = SendFile(c, f, 0, -1)
			_ = f.Close()
			if err != nil {
				t.Errorf("SendFile: %v", err)
				return err
			}
			return c.Close()
		},
		Close: func(Conn, error) {
			close(closed)
		},
	}

	cli := dialServed(t, ev, WithLayers(PassThroughLayer))
	if _, err := cli.Write([]byte("go")); err != nil {
		t.Fatal(err)
	}
	// Never read from cli so the socket send buffer fills and pumpFiles stalls.
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("layered SendFile graceful Close hung on stalled peer")
	}
}






