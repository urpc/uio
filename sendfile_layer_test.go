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

	"github.com/urpc/uio/internal/writecontrol"
)

// TestSendFileLayeredTrailingWritevAndWriteOwned exercises layered SendFile
// mixed with trailing Writev, WriteOwned, multiple distinct files, and queue
// wrap-around compaction, verifying strict byte-for-byte FIFO delivery.
func TestSendFileLayeredTrailingWritevAndWriteOwned(t *testing.T) {
	const fileSize = 96 << 10 // > layerSendfileInlineMax so it queues via layerFileQueue
	path1, data1 := patternFile(t, fileSize)
	data2 := bytes.Repeat([]byte("SECOND-FILE-PAYLOAD!"), 4096) // 80 KiB
	path2 := filepath.Join(t.TempDir(), "second")
	if err := os.WriteFile(path2, data2, 0o600); err != nil {
		t.Fatal(err)
	}

	vecPartA := []byte("VEC-A-")
	vecPartB := []byte("VEC-B-END|")
	ownedPart := []byte("OWNED-AFTER-VEC|")

	// Gate layer pauses the very first OnWrite briefly so subsequent Writev,
	// WriteOwned, and second-file SendFile calls enqueue while pending > 0.
	inFirstWrite := make(chan struct{})
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	unblockFirst := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	t.Cleanup(unblockFirst)
	var once sync.Once
	gateLayer := trailingHookLayerFactory(func(ctx LayerContext, p []byte) (int, error) {
		once.Do(func() {
			close(inFirstWrite)
			<-releaseFirst
		})
		return ctx.Lower().Write(p)
	})

	connCh := make(chan Conn, 1)
	ev := &Events{}
	ev.Handler = FuncHandler{
		Read: func(c Conn) error {
			_, _ = c.Discard(-1)
			select {
			case connCh <- c:
			default:
			}
			return nil
		},
	}

	// Stack PassThroughLayer above gateLayer so WriteOwned on the top layer
	// exercises the transparent tryAppendOwned path while gateLayer holds the
	// first chunk.
	cli := dialServed(t, ev, WithLayers(gateLayer, PassThroughLayer))
	if _, err := cli.Write([]byte("go")); err != nil {
		t.Fatal(err)
	}
	srvConn := <-connCh

	f1, err := os.Open(path1)
	if err != nil {
		t.Fatal(err)
	}
	defer f1.Close()
	f2, err := os.Open(path2)
	if err != nil {
		t.Fatal(err)
	}
	defer f2.Close()

	// Enqueue first half of f1 to trigger pumpFiles and pause at gateLayer.
	if n, err := SendFile(srvConn, f1, 0, fileSize/2); err != nil || n != fileSize/2 {
		t.Fatalf("SendFile(f1 part1) = (%d, %v)", n, err)
	}
	select {
	case <-inFirstWrite:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first layered OnWrite")
	}

	// Extend f1 contiguously while queue is active.
	if n, err := SendFile(srvConn, f1, fileSize/2, fileSize/2); err != nil || n != fileSize/2 {
		t.Fatalf("SendFile(f1 part2) = (%d, %v)", n, err)
	}
	// Trailing Writev and WriteOwned must queue behind f1 via tryAppendVec / tryAppendOwned.
	if n, err := srvConn.Writev([][]byte{vecPartA, vecPartB}); err != nil || n != len(vecPartA)+len(vecPartB) {
		t.Fatalf("Writev = (%d, %v)", n, err)
	}
	ob := AcquireBuffer(len(ownedPart))
	_, _ = ob.Write(ownedPart)
	if n, err := srvConn.WriteOwned(ob); err != nil || n != len(ownedPart) {
		t.Fatalf("WriteOwned = (%d, %v)", n, err)
	}
	// Queue several distinct file segments after trailing data to exercise pushBackLocked.
	for i := 0; i < 4; i++ {
		if n, err := SendFile(srvConn, f2, 0, int64(len(data2))); err != nil || n != int64(len(data2)) {
			t.Fatalf("SendFile(f2 #%d) = (%d, %v)", i, n, err)
		}
	}

	unblockFirst()
	if err := srvConn.Close(); err != nil {
		t.Fatalf("srvConn.Close: %v", err)
	}

	var want bytes.Buffer
	want.Write(data1)
	want.Write(vecPartA)
	want.Write(vecPartB)
	want.Write(ownedPart)
	for i := 0; i < 4; i++ {
		want.Write(data2)
	}
	got, err := io.ReadAll(cli)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want.Bytes()) {
		t.Fatalf("got %d bytes, want %d bytes", len(got), want.Len())
	}
}

// TestSendFileLayeredOverflowRecovery exercises ErrOutboundOverflow during
// layered pumpFiles — both on file chunks and with partial write on trailing
// bytes — as well as admitFileRange overflow and OutboundHolder/OnTurnEnd.
func TestSendFileLayeredOverflowRecovery(t *testing.T) {
	const fileSize = 96 << 10
	path, fileData := patternFile(t, fileSize)
	trail := bytes.Repeat([]byte("T"), 4096)

	var fileOverflowOnce atomic.Bool
	var trailOverflowOnce atomic.Bool
	var turnEndCalls atomic.Int32

	layer := &heldOverflowLayerFactory{
		fileOverflowOnce:  &fileOverflowOnce,
		trailOverflowOnce: &trailOverflowOnce,
		turnEndCalls:      &turnEndCalls,
		trailByte:         'T',
	}

	ev := &Events{MaxOutboundBuffered: 512 << 10}
	var overflowErr atomic.Value
	ev.Handler = FuncHandler{
		Read: func(c Conn) error {
			_, _ = c.Discard(-1)
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer f.Close()
			if _, err := SendFile(c, f, 0, -1); err != nil {
				return err
			}
			if _, err := c.Write(trail); err != nil {
				return err
			}
			// Queue enough ranges to exceed MaxOutboundBuffered and hit admitFileRange overflow.
			for i := 0; i < 16; i++ {
				if _, err := SendFile(c, f, 0, -1); err != nil {
					overflowErr.Store(err)
					break
				}
			}
			return c.Close()
		},
	}

	cli := dialServed(t, ev, WithLayers(layer))
	if _, err := cli.Write([]byte("go")); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(cli)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(got, fileData) {
		t.Fatalf("received prefix does not match fileData (got %d bytes)", len(got))
	}
	if !bytes.HasPrefix(got[len(fileData):], trail) {
		t.Fatalf("trailing bytes after partial overflow were corrupted")
	}
	if errVal, _ := overflowErr.Load().(error); !errors.Is(errVal, ErrOutboundOverflow) {
		t.Fatalf("expected ErrOutboundOverflow from admitFileRange, got %v", errVal)
	}
	if turnEndCalls.Load() == 0 {
		t.Fatal("expected OnTurnEnd to be invoked for held bytes during pumpFiles")
	}
}

type heldOverflowLayerFactory struct {
	fileOverflowOnce  *atomic.Bool
	trailOverflowOnce *atomic.Bool
	turnEndCalls      *atomic.Int32
	trailByte         byte
}

func (f *heldOverflowLayerFactory) Attach(LayerContext) LayerHandler {
	return &heldOverflowLayer{
		factory: f,
		held:    1,
	}
}

type heldOverflowLayer struct {
	PassThrough
	factory *heldOverflowLayerFactory
	held    int
}

func (l *heldOverflowLayer) OutboundHeld(LayerContext) int { return l.held }

func (l *heldOverflowLayer) OnTurnEnd(LayerContext) {
	l.held = 0
	l.factory.turnEndCalls.Add(1)
}

func (l *heldOverflowLayer) OnWrite(ctx LayerContext, p []byte) (int, error) {
	if len(p) > 0 && p[0] == l.factory.trailByte {
		if l.factory.trailOverflowOnce.CompareAndSwap(false, true) && len(p) > 16 {
			// Write a prefix and return ErrOutboundOverflow so pumpFiles prepends
			// the unwritten remainder back to trailing and retries next turn.
			n, err := ctx.Lower().Write(p[:16])
			if err != nil {
				return n, err
			}
			ctx.Wake()
			return n, ErrOutboundOverflow
		}
	} else if l.factory.fileOverflowOnce.CompareAndSwap(false, true) {
		ctx.Wake()
		return 0, ErrOutboundOverflow
	}
	return ctx.Lower().Write(p)
}

// TestSendFileLayeredErrorPaths covers layered SendFile failure modes:
// closed connection, layer write error on file and trailing bytes, short write
// on file and trailing bytes, and truncated file during pumpFiles.
func TestSendFileLayeredErrorPaths(t *testing.T) {
	const fileSize = 96 << 10

	t.Run("closed-conn-and-unreadable-offset", func(t *testing.T) {
		path, _ := patternFile(t, fileSize)
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()

		connCh := make(chan Conn, 1)
		closed := make(chan struct{})
		ev := &Events{}
		ev.Handler = FuncHandler{
			Open: func(c Conn) {
				connCh <- c
			},
			Close: func(Conn, error) { close(closed) },
		}
		cli := dialServed(t, ev, WithLayers(PassThroughLayer))
		srvConn := <-connCh

		if _, err := SendFile(srvConn, f, fileSize+10, 64); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("SendFile past EOF = %v, want ErrUnexpectedEOF", err)
		}
		// Write-only file fails checkLayerFileReadable with a read error (EBADF).
		wf, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := SendFile(srvConn, wf, 0, fileSize); err == nil {
			t.Fatal("SendFile of write-only file on layered conn succeeded")
		}
		_ = wf.Close()
		_ = cli.Close()
		<-closed
		if _, err := SendFile(srvConn, f, 0, fileSize); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("SendFile on closed layered conn = %v, want net.ErrClosed", err)
		}
	})

	cases := []struct {
		name      string
		onWrite   func(call int, ctx LayerContext, p []byte) (int, error)
		withTrail bool
		wantErr   error
	}{
		{
			name: "file-chunk-error",
			onWrite: func(call int, ctx LayerContext, p []byte) (int, error) {
				return 0, errors.New("layer write boom")
			},
			wantErr: errors.New("layer write boom"),
		},
		{
			name: "file-chunk-short-write",
			onWrite: func(call int, ctx LayerContext, p []byte) (int, error) {
				if len(p) > 8 {
					return ctx.Lower().Write(p[:8])
				}
				return ctx.Lower().Write(p)
			},
			wantErr: io.ErrShortWrite,
		},
		{
			name: "trailing-error",
			onWrite: func(call int, ctx LayerContext, p []byte) (int, error) {
				if bytes.Equal(p, []byte("TRAIL")) {
					return 0, errors.New("trail boom")
				}
				return ctx.Lower().Write(p)
			},
			withTrail: true,
			wantErr:   errors.New("trail boom"),
		},
		{
			name: "trailing-short-write",
			onWrite: func(call int, ctx LayerContext, p []byte) (int, error) {
				if bytes.Equal(p, []byte("TRAIL")) {
					return ctx.Lower().Write(p[:2])
				}
				return ctx.Lower().Write(p)
			},
			withTrail: true,
			wantErr:   io.ErrShortWrite,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path, _ := patternFile(t, fileSize)
			var calls atomic.Int32
			layer := trailingHookLayerFactory(func(ctx LayerContext, p []byte) (int, error) {
				n := int(calls.Add(1))
				return tc.onWrite(n, ctx, p)
			})
			closeErrCh := make(chan error, 1)
			ev := &Events{}
			ev.Handler = FuncHandler{
				Read: func(c Conn) error {
					_, _ = c.Discard(-1)
					f, err := os.Open(path)
					if err != nil {
						return err
					}
					defer f.Close()
					if _, err := SendFile(c, f, 0, -1); err != nil {
						return err
					}
					if tc.withTrail {
						_, _ = c.Write([]byte("TRAIL"))
					}
					return nil
				},
				Close: func(_ Conn, err error) { closeErrCh <- err },
			}
			cli := dialServed(t, ev, WithLayers(layer))
			if _, err := cli.Write([]byte("go")); err != nil {
				t.Fatal(err)
			}
			go func() { _, _ = io.Copy(io.Discard, cli) }()
			select {
			case err := <-closeErrCh:
				if err == nil {
					t.Fatalf("%s: expected non-nil close error", tc.name)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s: timed out waiting for close", tc.name)
			}
		})
	}

	t.Run("truncated-mid-pump", func(t *testing.T) {
		path, _ := patternFile(t, 128<<10)
		inFirst := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		layer := trailingHookLayerFactory(func(ctx LayerContext, p []byte) (int, error) {
			once.Do(func() {
				close(inFirst)
				<-release
			})
			return ctx.Lower().Write(p)
		})
		closeErrCh := make(chan error, 1)
		ev := &Events{}
		ev.Handler = FuncHandler{
			Read: func(c Conn) error {
				_, _ = c.Discard(-1)
				f, err := os.Open(path)
				if err != nil {
					return err
				}
				defer f.Close()
				_, err = SendFile(c, f, 0, -1)
				return err
			},
			Close: func(_ Conn, err error) { closeErrCh <- err },
		}
		cli := dialServed(t, ev, WithLayers(layer))
		if _, err := cli.Write([]byte("go")); err != nil {
			t.Fatal(err)
		}
		select {
		case <-inFirst:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for first chunk")
		}
		// Truncate file to 0 before next chunk reads.
		if err := os.Truncate(path, 0); err != nil {
			t.Fatal(err)
		}
		close(release)
		go func() { _, _ = io.Copy(io.Discard, cli) }()
		select {
		case err := <-closeErrCh:
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("close err = %v, want io.ErrUnexpectedEOF", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for truncated-file close")
		}
	})
}

// TestSendFilePlainEdgeCases exercises plain-socket SendFile error and edge
// cases: UDP datagram refusal, closed conn refusal, inline short range behind
// queued bytes on a turn, and MaxOutboundBuffered overflow.
func TestSendFilePlainEdgeCases(t *testing.T) {
	pathSmall, dataSmall := patternFile(t, 4096)
	pathBig, dataBig := patternFile(t, 256<<10)

	t.Run("udp-unsupported", func(t *testing.T) {
		gotErr := make(chan error, 1)
		ev := &Events{}
		ev.Handler = FuncHandler{
			Read: func(c Conn) error {
				_, _ = c.Discard(-1)
				f, err := os.Open(pathSmall)
				if err != nil {
					return err
				}
				defer f.Close()
				_, err = SendFile(c, f, 0, -1)
				gotErr <- err
				return nil
			},
		}
		stop := startServing(t, ev)
		t.Cleanup(stop)
		ln, err := ev.Listen("udp://127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		uc, err := net.Dial("udp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer uc.Close()
		_, _ = uc.Write([]byte("ping"))
		select {
		case err := <-gotErr:
			if !errors.Is(err, ErrUnsupported) {
				t.Fatalf("UDP SendFile = %v, want ErrUnsupported", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for UDP SendFile")
		}
	})

	t.Run("on-turn-short-behind-pending-and-closed", func(t *testing.T) {
		prefix := bytes.Repeat([]byte("P"), 8192)
		connCh := make(chan Conn, 1)
		closed := make(chan struct{})
		ev := &Events{}
		ev.Handler = FuncHandler{
			Read: func(c Conn) error {
				_, _ = c.Discard(-1)
				if _, err := c.Write(prefix); err != nil {
					return err
				}
				fSmall, err := os.Open(pathSmall)
				if err != nil {
					return err
				}
				defer fSmall.Close()
				if n, err := SendFile(c, fSmall, 0, -1); err != nil || n != int64(len(dataSmall)) {
					t.Errorf("short SendFile on turn = (%d, %v)", n, err)
					return err
				}
				fBig, err := os.Open(pathBig)
				if err != nil {
					return err
				}
				defer fBig.Close()
				if n, err := SendFile(c, fBig, 0, -1); err != nil || n != int64(len(dataBig)) {
					t.Errorf("big SendFile on turn = (%d, %v)", n, err)
					return err
				}
				connCh <- c
				return c.Close()
			},
			Close: func(Conn, error) { close(closed) },
		}
		cli := dialServed(t, ev)
		if _, err := cli.Write([]byte("go")); err != nil {
			t.Fatal(err)
		}
		srvConn := <-connCh
		got, err := io.ReadAll(cli)
		if err != nil {
			t.Fatal(err)
		}
		var want bytes.Buffer
		want.Write(prefix)
		want.Write(dataSmall)
		want.Write(dataBig)
		if !bytes.Equal(got, want.Bytes()) {
			t.Fatalf("got %d bytes, want %d bytes", len(got), want.Len())
		}
		<-closed
		fSmall, err := os.Open(pathSmall)
		if err != nil {
			t.Fatal(err)
		}
		defer fSmall.Close()
		if _, err := SendFile(srvConn, fSmall, 0, -1); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("SendFile on closed plain conn = %v, want net.ErrClosed", err)
		}
	})

	t.Run("plain-multi-file-and-truncated-errors", func(t *testing.T) {
		// Exercises sendfile_std.go & sendfile_unix.go multi-segment push/pop,
		// write-only file refusal, past-EOF error, and overflow with small MaxOutboundBuffered.
		p2, d2 := patternFile(t, 128<<10)
		ev := &Events{MaxOutboundBuffered: 2 << 20}
		var (
			badOffErr error
			wronlyErr error
		)
		doneCheck := make(chan struct{})
		ev.Handler = FuncHandler{
			Read: func(c Conn) error {
				_, _ = c.Discard(-1)
				fBig, err := os.Open(pathBig)
				if err != nil {
					return err
				}
				defer fBig.Close()
				f2, err := os.Open(p2)
				if err != nil {
					return err
				}
				defer f2.Close()

				_, badOffErr = SendFile(c, fBig, int64(len(dataBig))+10, 64)
				wf, err := os.OpenFile(p2, os.O_WRONLY, 0)
				if err == nil {
					_, wronlyErr = SendFile(c, wf, 0, int64(len(d2)))
					_ = wf.Close()
				}
				close(doneCheck)
				// Queue alternating files + small trailing writes to exercise segment queue wrap.
				for i := 0; i < 3; i++ {
					if _, err := SendFile(c, fBig, 0, int64(len(dataBig))); err != nil {
						return err
					}
					if _, err := c.Write([]byte("MID")); err != nil {
						return err
					}
					if _, err := SendFile(c, f2, 0, int64(len(d2))); err != nil {
						return err
					}
				}
				return c.Close()
			},
		}
		cli := dialServed(t, ev)
		if _, err := cli.Write([]byte("go")); err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(cli)
		if err != nil {
			t.Fatal(err)
		}
		<-doneCheck
		if !errors.Is(badOffErr, io.ErrUnexpectedEOF) {
			t.Fatalf("badOffErr = %v, want ErrUnexpectedEOF", badOffErr)
		}
		if wronlyErr == nil {
			t.Fatal("expected error for write-only SendFile")
		}
		var want bytes.Buffer
		for i := 0; i < 3; i++ {
			want.Write(dataBig)
			want.WriteString("MID")
			want.Write(d2)
		}
		if !bytes.Equal(got, want.Bytes()) {
			t.Fatalf("got %d bytes, want %d bytes", len(got), want.Len())
		}
	})

	t.Run("plain-truncated-mid-send", func(t *testing.T) {
		// Truncate a large file right after SendFile queues it under small
		// socket/outbound backpressure so both native and stdio hit EOF error paths.
		tp, _ := patternFile(t, 2<<20)
		closedCh := make(chan error, 1)
		ev := &Events{MaxOutboundBuffered: 4 << 20}
		ev.Handler = FuncHandler{
			Read: func(c Conn) error {
				_, _ = c.Discard(-1)
				f, err := os.Open(tp)
				if err != nil {
					return err
				}
				defer f.Close()
				_, _ = SendFile(c, f, 0, -1)
				_ = os.Truncate(tp, 0)
				return nil
			},
			Close: func(_ Conn, err error) {
				closedCh <- err
			},
		}
		cli := dialServed(t, ev)
		if _, err := cli.Write([]byte("go")); err != nil {
			t.Fatal(err)
		}
		// Pause briefly so SendFile is still queued when Truncate runs, then drain.
		time.Sleep(15 * time.Millisecond)
		go func() { _, _ = io.Copy(io.Discard, cli) }()
		select {
		case <-closedCh:
		case <-time.After(5 * time.Second):
			_ = cli.Close()
			<-closedCh
		}
	})
}

type directLayerFactory struct {
	mode atomic.Int32 // 0=ok, 1=short, 2=err, 3=fallback
}

func (f *directLayerFactory) Attach(LayerContext) LayerHandler {
	return &directLayerHandler{f: f}
}

type directLayerHandler struct {
	PassThrough
	f *directLayerFactory
}

func (h *directLayerHandler) OnWriteDirect(p []byte, dst writecontrol.DirectSocket) (int, int, bool, bool, bool, error) {
	switch h.f.mode.Load() {
	case 1:
		return len(p) / 2, 0, true, false, false, nil
	case 2:
		return 0, 0, true, false, false, ErrOutboundOverflow
	case 3:
		return 0, 0, false, false, false, nil
	default:
		n, written, direct, claimed, err := dst.WriteDirectNoReport(p)
		return n, written, direct, claimed, false, err
	}
}

func (h *directLayerHandler) OnWritevDirect(vec [][]byte, dst writecontrol.DirectSocket) (int, int, bool, bool, bool, error) {
	var joined []byte
	for _, s := range vec {
		joined = append(joined, s...)
	}
	return h.OnWriteDirect(joined, dst)
}

// TestDirectSenderPlainAndLayeredEdges exercises writecontrol.DirectSender on
// both plain sockets (no OnBytesWritten callback, WriteBufferedThreshold, empty
// writes, broken peer) and layered connections (WriteDirect, WritevDirect,
// short write, fallback, overflow, active SendFile queue, multi-layer stack).
func TestDirectSenderPlainAndLayeredEdges(t *testing.T) {
	t.Run("plain-no-callback-and-threshold", func(t *testing.T) {
		connCh := make(chan Conn, 1)
		ev := &Events{WriteBufferedThreshold: 16}
		ev.Handler = FuncHandler{
			Open: func(c Conn) { connCh <- c },
		}
		cli := dialServed(t, ev)
		c := <-connCh
		ds := writecontrol.DirectSenderOf(c)
		if ds == nil {
			return // stdio backend has no direct socket sender
		}
		if n, direct, err := ds.WriteDirect(nil); !direct || err != nil || n != 0 {
			t.Fatalf("WriteDirect(nil) = (%d, %v, %v)", n, direct, err)
		}
		if n, direct, err := ds.WritevDirect(nil); !direct || err != nil || n != 0 {
			t.Fatalf("WritevDirect(nil) = (%d, %v, %v)", n, direct, err)
		}
		// Below WriteBufferedThreshold returns direct=false.
		if _, direct, err := ds.WriteDirect([]byte("tiny")); direct || err != nil {
			t.Fatalf("below threshold WriteDirect = (direct=%v, err=%v)", direct, err)
		}
		// Above WriteBufferedThreshold with no OnBytesWritten callback sends directly.
		// Retry briefly if the OnOpen turn is still releasing writeTurnHeldFlag
		// right after connCh <- c (direct=false writes zero bytes).
		msg1 := bytes.Repeat([]byte("A"), 32)
		var (
			n      int
			direct bool
			err    error
		)
		for deadline := time.Now().Add(2 * time.Second); ; {
			n, direct, err = ds.WriteDirect(msg1)
			if direct || err != nil || n != 0 || time.Now().After(deadline) {
				break
			}
			time.Sleep(time.Millisecond)
		}
		if !direct || err != nil || n != len(msg1) {
			t.Fatalf("WriteDirect = (%d, %v, %v)", n, direct, err)
		}
		msg2 := bytes.Repeat([]byte("B"), 16)
		msg3 := bytes.Repeat([]byte("C"), 16)
		if n, direct, err := ds.WritevDirect([][]byte{msg2, msg3}); !direct || err != nil || n != 32 {
			t.Fatalf("WritevDirect = (%d, %v, %v)", n, direct, err)
		}
		buf := make([]byte, 64)
		if _, err := io.ReadFull(cli, buf); err != nil {
			t.Fatal(err)
		}
		want := append(append([]byte(nil), msg1...), append(msg2, msg3...)...)
		if !bytes.Equal(buf, want) {
			t.Fatalf("received %q, want %q", buf, want)
		}
	})

	t.Run("layered-direct-sender", func(t *testing.T) {
		f := &directLayerFactory{}
		connCh := make(chan Conn, 1)
		ev := &Events{}
		ev.Handler = FuncHandler{
			Open: func(c Conn) { connCh <- c },
		}
		cli := dialServed(t, ev, WithLayers(f))
		c := <-connCh
		ds := writecontrol.DirectSenderOf(c)
		if ds == nil {
			return // stdio backend
		}
		if n, direct, err := ds.WriteDirect(nil); !direct || err != nil || n != 0 {
			t.Fatalf("WriteDirect(nil) = (%d, %v, %v)", n, direct, err)
		}
		if n, direct, err := ds.WritevDirect(nil); !direct || err != nil || n != 0 {
			t.Fatalf("WritevDirect(nil) = (%d, %v, %v)", n, direct, err)
		}
		var (
			n      int
			direct bool
			err    error
		)
		for deadline := time.Now().Add(2 * time.Second); ; {
			n, direct, err = ds.WriteDirect([]byte("hello-"))
			if direct || err != nil || n != 0 || time.Now().After(deadline) {
				break
			}
			time.Sleep(time.Millisecond)
		}
		if !direct || err != nil || n != 6 {
			t.Fatalf("layered WriteDirect = (%d, %v, %v)", n, direct, err)
		}
		if n, direct, err := ds.WritevDirect([][]byte{[]byte("vec"), []byte("!")}); !direct || err != nil || n != 4 {
			t.Fatalf("layered WritevDirect = (%d, %v, %v)", n, direct, err)
		}
		buf := make([]byte, 10)
		if _, err := io.ReadFull(cli, buf); err != nil {
			t.Fatal(err)
		}
		if string(buf) != "hello-vec!" {
			t.Fatalf("got %q, want hello-vec!", buf)
		}
		// Fallback mode (direct=false)
		f.mode.Store(3)
		if _, direct, err := ds.WriteDirect([]byte("fb")); direct || err != nil {
			t.Fatalf("fallback WriteDirect = (%v, %v)", direct, err)
		}
		if _, direct, err := ds.WritevDirect([][]byte{[]byte("fb")}); direct || err != nil {
			t.Fatalf("fallback WritevDirect = (%v, %v)", direct, err)
		}
		// Short write mode -> io.ErrShortWrite
		f.mode.Store(1)
		if _, direct, err := ds.WriteDirect([]byte("short")); !direct || !errors.Is(err, io.ErrShortWrite) {
			t.Fatalf("short WriteDirect = (%v, %v)", direct, err)
		}
		if _, direct, err := ds.WritevDirect([][]byte{[]byte("sh"), []byte("ort")}); !direct || !errors.Is(err, io.ErrShortWrite) {
			t.Fatalf("short WritevDirect = (%v, %v)", direct, err)
		}
		// Overflow mode -> ErrOutboundOverflow
		f.mode.Store(2)
		if _, direct, err := ds.WriteDirect([]byte("ovf")); !direct || !errors.Is(err, ErrOutboundOverflow) {
			t.Fatalf("overflow WriteDirect = (%v, %v)", direct, err)
		}
		if _, direct, err := ds.WritevDirect([][]byte{[]byte("ovf")}); !direct || !errors.Is(err, ErrOutboundOverflow) {
			t.Fatalf("overflow WritevDirect = (%v, %v)", direct, err)
		}
		// Close -> enter refuses with net.ErrClosed
		f.mode.Store(0)
		_ = c.Close()
		if _, direct, err := ds.WriteDirect([]byte("after")); !direct || !errors.Is(err, net.ErrClosed) {
			t.Fatalf("closed WriteDirect = (%v, %v)", direct, err)
		}
		if _, direct, err := ds.WritevDirect([][]byte{[]byte("after")}); !direct || !errors.Is(err, net.ErrClosed) {
			t.Fatalf("closed WritevDirect = (%v, %v)", direct, err)
		}
	})

	t.Run("plain-direct-eagain-and-overflow-without-callback", func(t *testing.T) {
		connCh := make(chan Conn, 1)
		ev := &Events{MaxOutboundBuffered: 256 << 10}
		ev.Handler = FuncHandler{
			Open: func(c Conn) { connCh <- c },
		}
		cli := dialServed(t, ev)
		c := <-connCh
		ds := writecontrol.DirectSenderOf(c)
		if ds == nil {
			return // stdio backend
		}
		// Blast writes without reading from cli until direct send hits EAGAIN
		// (partial write + suffix queueing) and then MaxOutboundBuffered overflow.
		chunk := bytes.Repeat([]byte("D"), 64<<10)
		hitQueued := false
		for i := 0; i < 64; i++ {
			var (
				direct bool
				err    error
			)
			if i%2 == 0 {
				_, direct, err = ds.WriteDirect(chunk)
			} else {
				_, direct, err = ds.WritevDirect([][]byte{chunk[:32<<10], chunk[32<<10:]})
			}
			if !direct || err != nil {
				hitQueued = true
				break
			}
		}
		if !hitQueued {
			t.Log("socket absorbed all writes without hitting EAGAIN/queue")
		}
		// Reset peer socket with SO_LINGER(0) so direct send sees real EPIPE/ECONNRESET.
		if tc, ok := cli.(*net.TCPConn); ok {
			_ = tc.SetLinger(0)
		}
		_ = cli.Close()
		for i := 0; i < 32; i++ {
			if _, _, err := ds.WriteDirect([]byte("after-rst")); err != nil {
				break
			}
			if _, _, err := ds.WritevDirect([][]byte{[]byte("after-"), []byte("rst")}); err != nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
}

// TestHalfOpenProbeAfterEOFAndIPv6UDP exercises AllowHalfOpen probeAfterEOF
// (peer sends FIN, then resets with SO_LINGER(0) while server keeps conn open)
// and IPv6 UDP datagram send/receive paths.
func TestHalfOpenProbeAfterEOFAndIPv6UDP(t *testing.T) {
	t.Run("half-open-fin-then-rst", func(t *testing.T) {
		gotEOF := make(chan struct{})
		srvConnCh := make(chan Conn, 1)
		closedCh := make(chan error, 1)
		ev := &Events{AllowHalfOpen: true}
		ev.Handler = FuncHandler{
			Open: func(c Conn) { srvConnCh <- c },
			Read: func(c Conn) error {
				_, _ = c.Discard(-1)
				if c.State()&StateReadEnded != 0 {
					select {
					case <-gotEOF:
					default:
						close(gotEOF)
					}
				}
				return nil
			},
			Close: func(_ Conn, err error) {
				closedCh <- err
			},
		}
		cli := dialServed(t, ev)
		srvConn := <-srvConnCh
		_, _ = cli.Write([]byte("half"))
		if tc, ok := cli.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		select {
		case <-gotEOF:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for half-open EOF")
		}
		// Reset the half-open connection so native probeAfterEOF observes the
		// hangup/RST proactively; on portable stdio (which has no kernel HUP
		// event after EOF), follow up with a probe write after a brief grace.
		if tc, ok := cli.(*net.TCPConn); ok {
			_ = tc.SetLinger(0)
		}
		_ = cli.Close()
		select {
		case <-closedCh:
		case <-time.After(200 * time.Millisecond):
			// On portable stdio (no kernel HUP event after EOF), keep probing:
			// on Windows TCP, the first small write may buffer and trigger the
			// peer RST so the error surfaces on a subsequent write.
			ticker := time.NewTicker(50 * time.Millisecond)
			defer ticker.Stop()
			deadline := time.After(5 * time.Second)
			_, _ = srvConn.Write([]byte("probe"))
		waitClose:
			for {
				select {
				case <-closedCh:
					break waitClose
				case <-ticker.C:
					_, _ = srvConn.Write([]byte("probe"))
				case <-deadline:
					t.Fatal("timed out waiting for close after RST")
				}
			}
		}
	})

	t.Run("ipv6-udp-echo", func(t *testing.T) {
		ev := &Events{}
		ev.Handler = FuncHandler{
			Read: func(c Conn) error {
				b := bytes.Clone(c.PeekChunk())
				_, _ = c.Discard(len(b))
				if len(b) > 0 {
					_, _ = c.Write(b)
				}
				return nil
			},
		}
		stop := startServing(t, ev)
		t.Cleanup(stop)
		ln, err := ev.Listen("udp://[::1]:0")
		if err != nil {
			t.Skipf("IPv6 loopback unavailable: %v", err)
		}
		uc, err := net.Dial("udp6", ln.Addr().String())
		if err != nil {
			t.Skipf("IPv6 dial unavailable: %v", err)
		}
		defer uc.Close()
		_ = uc.SetDeadline(time.Now().Add(3 * time.Second))
		for i := 0; i < 4; i++ {
			msg := []byte("ipv6-udp-echo")
			if _, err := uc.Write(msg); err != nil {
				t.Fatal(err)
			}
			var buf [64]byte
			n, err := uc.Read(buf[:])
			if err != nil || !bytes.Equal(buf[:n], msg) {
				t.Fatalf("IPv6 UDP echo = (%q, %v)", buf[:n], err)
			}
		}
	})

	t.Run("udp-peer-read-error-and-events-closed-before-serve", func(t *testing.T) {
		// 1. Events.Close before Serve makes Serve return net.ErrClosed.
		evClosed := &Events{}
		if err := evClosed.Close(nil); err != nil {
			t.Fatalf("Close before Serve: %v", err)
		}
		if err := evClosed.Serve(); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("Serve after Close = %v, want net.ErrClosed", err)
		}

		// 2. UDP server whose OnRead returns an error closes the logical peer;
		//    subsequent Write on that peer returns net.ErrClosed.
		peerClosed := make(chan Conn, 1)
		ev := &Events{}
		ev.Handler = FuncHandler{
			Open: func(Conn) {},
			Read: func(c Conn) error {
				_, _ = c.Discard(-1)
				return errors.New("drop-udp-peer")
			},
			Close: func(c Conn, _ error) {
				select {
				case peerClosed <- c:
				default:
				}
			},
		}
		stop := startServing(t, ev)
		t.Cleanup(stop)
		ln, err := ev.Listen("udp://127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		uc, err := net.Dial("udp4", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer uc.Close()
		_, _ = uc.Write([]byte("trigger-close"))
		select {
		case pc := <-peerClosed:
			if _, err := pc.Write([]byte("after-close")); !errors.Is(err, net.ErrClosed) {
				t.Fatalf("Write on closed UDP peer = %v, want net.ErrClosed", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for UDP peer close")
		}
	})

	t.Run("sendfile-nonregular-buffered-and-multi-segment-wrap", func(t *testing.T) {
		// SendFile over a non-regular *os.File (/dev/zero) hits sendFileBuffered on
		// both native and stdio; queueing 8 segments hits queue compaction on stdio.
		zeroFile, err := os.Open("/dev/zero")
		if err != nil {
			t.Skipf("/dev/zero unavailable: %v", err)
		}
		defer zeroFile.Close()
		const zeroLen = 4096

		pSeg, dSeg := patternFile(t, 80<<10)
		ev := &Events{}
		ev.Handler = FuncHandler{
			Read: func(c Conn) error {
				_, _ = c.Discard(-1)
				if _, err := SendFile(c, zeroFile, 0, zeroLen); err != nil {
					t.Errorf("/dev/zero SendFile: %v", err)
					return err
				}
				f, err := os.Open(pSeg)
				if err != nil {
					return err
				}
				defer f.Close()
				for i := 0; i < 8; i++ {
					if _, err := SendFile(c, f, 0, int64(len(dSeg))); err != nil {
						return err
					}
					if _, err := c.Write([]byte("|")); err != nil {
						return err
					}
				}
				return c.Close()
			},
		}
		cli := dialServed(t, ev)
		if _, err := cli.Write([]byte("go")); err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(cli)
		if err != nil {
			t.Fatal(err)
		}
		var want bytes.Buffer
		want.Write(make([]byte, zeroLen))
		for i := 0; i < 8; i++ {
			want.Write(dSeg)
			want.WriteByte('|')
		}
		if !bytes.Equal(got, want.Bytes()) {
			t.Fatalf("got %d bytes, want %d bytes", len(got), want.Len())
		}
	})

	t.Run("unix-stream-echo", func(t *testing.T) {
		srvPath := filepath.Join(t.TempDir(), "srv.sock")
		ev := &Events{}
		ev.Handler = FuncHandler{
			Read: func(c Conn) error {
				b := bytes.Clone(c.PeekChunk())
				_, _ = c.Discard(len(b))
				if len(b) > 0 {
					_, _ = c.Write(b)
				}
				return nil
			},
		}
		stop := startServing(t, ev)
		t.Cleanup(stop)
		if _, err := ev.Listen("unix://" + srvPath); err != nil {
			t.Skipf("unix socket unavailable: %v", err)
		}
		uc, err := net.Dial("unix", srvPath)
		if err != nil {
			t.Fatal(err)
		}
		defer uc.Close()
		_ = uc.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := uc.Write([]byte("ustream")); err != nil {
			t.Fatal(err)
		}
		var buf [32]byte
		n, err := io.ReadFull(uc, buf[:7])
		if err != nil || string(buf[:n]) != "ustream" {
			t.Fatalf("unix stream echo = (%q, %v)", buf[:n], err)
		}
	})
}

// TestSendFileLayeredFromOnOpen verifies that queuing a file range during
// OnOpen (while turnPhase is turnActive and OnOpen does not run pumpFiles)
// does not lose its wakeup and streams the full file without peer input.
func TestSendFileLayeredFromOnOpen(t *testing.T) {
	const fileSize = 512 << 10
	path, want := patternFile(t, fileSize)

	ev := &Events{MaxOutboundBuffered: 64 << 10}
	ev.Handler = FuncHandler{
		Open: func(c Conn) {
			f, err := os.Open(path)
			if err != nil {
				t.Errorf("open: %v", err)
				_ = c.Close()
				return
			}
			n, err := SendFile(c, f, 0, -1)
			_ = f.Close()
			if err != nil || n != int64(len(want)) {
				t.Errorf("SendFile in OnOpen = (%d, %v), want (%d, nil)", n, err, len(want))
			}
			_ = c.Close()
		},
	}

	cli := dialServed(t, ev, WithLayers(PassThroughLayer))
	_ = cli.SetDeadline(time.Now().Add(5 * time.Second))
	got, err := io.ReadAll(cli)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("got %d bytes, want %d bytes", len(got), len(want))
	}
}

// TestSendFileLayeredNotifiesWriteWatchAfterPump verifies that writecontrol
// watchers on a layered connection receive a notification after pumpFiles
// retires layerFileQueue accounting (even if the lower socket already drained
// and fired OnBytesWritten before fq.pending dropped to zero).
func TestSendFileLayeredNotifiesWriteWatchAfterPump(t *testing.T) {
	const fileSize = 512 << 10
	path, want := patternFile(t, fileSize)

	connCh := make(chan Conn, 1)
	ev := &Events{MaxOutboundBuffered: 1 << 20}
	ev.Handler = FuncHandler{
		Open: func(c Conn) {
			select {
			case connCh <- c:
			default:
			}
		},
	}

	cli := dialServed(t, ev, WithLayers(PassThroughLayer))
	_ = cli.SetDeadline(time.Now().Add(10 * time.Second))
	srvConn := <-connCh

	drained := make(chan struct{}, 1)
	writecontrol.Watch(srvConn, func(int) {
		if srvConn.OutboundBuffered() == 0 {
			select {
			case drained <- struct{}{}:
			default:
			}
		}
	})

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	// Send 4 back-to-back file pieces, waiting on writecontrol for
	// OutboundBuffered() == 0 between pieces (matching uhttp/blockio writeGate).
	const pieces = 4
	readErr := make(chan error, 1)
	go func() {
		buf := make([]byte, len(want))
		for range pieces {
			if _, rerr := io.ReadFull(cli, buf); rerr != nil {
				readErr <- rerr
				return
			}
			if !bytes.Equal(buf, want) {
				readErr <- errors.New("payload mismatch")
				return
			}
		}
		readErr <- nil
	}()

	for i := range pieces {
		if n, err := SendFile(srvConn, f, 0, int64(len(want))); err != nil || n != int64(len(want)) {
			t.Fatalf("piece %d SendFile = (%d, %v)", i, n, err)
		}
		deadline := time.After(5 * time.Second)
		for srvConn.OutboundBuffered() != 0 {
			select {
			case <-drained:
			case <-deadline:
				t.Fatalf("piece %d: writecontrol watcher missed drain (OutboundBuffered=%d)", i, srvConn.OutboundBuffered())
			}
		}
	}
	if err := <-readErr; err != nil {
		t.Fatalf("client read: %v", err)
	}
}
