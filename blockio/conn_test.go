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
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/blockio"
	"github.com/urpc/uio/umux"
	"github.com/urpc/uio/utls"
)

// TestErrOnTurn verifies that blocking calls from the connection's own turn
// immediately return ErrOnTurn across plain TCP, layered TLS, and umux streams.
func TestErrOnTurn(t *testing.T) {
	checkTurn := func(t *testing.T, makeEnv func(onRead func(uio.Conn)) (cleanup func())) {
		t.Helper()
		checked := make(chan error, 1)
		var once sync.Once
		cleanup := makeEnv(func(raw uio.Conn) {
			once.Do(func() {
				c, err := blockio.Wrap(raw)
				if err != nil {
					checked <- err
					return
				}
				if _, err := c.Read(make([]byte, 8)); !errors.Is(err, blockio.ErrOnTurn) {
					checked <- errors.New("Read did not return ErrOnTurn: " + errString(err))
					return
				}
				if _, err := c.Write([]byte("x")); !errors.Is(err, blockio.ErrOnTurn) {
					checked <- errors.New("Write did not return ErrOnTurn: " + errString(err))
					return
				}
				tmp := filepath.Join(t.TempDir(), "turn.bin")
				_ = os.WriteFile(tmp, []byte("abc"), 0o600)
				if f, ferr := os.Open(tmp); ferr == nil {
					_, rfErr := c.ReadFrom(f)
					_ = f.Close()
					if !errors.Is(rfErr, blockio.ErrOnTurn) {
						checked <- errors.New("ReadFrom did not return ErrOnTurn: " + errString(rfErr))
						return
					}
				}
				if _, _, err := c.Detach(); !errors.Is(err, blockio.ErrOnTurn) {
					checked <- errors.New("Detach did not return ErrOnTurn: " + errString(err))
					return
				}
				w, err := blockio.NewWriter(raw)
				if err != nil {
					checked <- err
					return
				}
				if _, err := w.Write([]byte("x")); !errors.Is(err, blockio.ErrOnTurn) {
					checked <- errors.New("Writer.Write did not return ErrOnTurn: " + errString(err))
					return
				}
				checked <- nil
			})
			_, _ = raw.Discard(raw.InboundBuffered())
		})
		defer cleanup()

		select {
		case err := <-checked:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for OnRead")
		}
	}

	t.Run("TCP", func(t *testing.T) {
		checkTurn(t, func(onRead func(uio.Conn)) func() {
			ev := &uio.Events{
				Handler: uio.FuncHandler{Read: func(c uio.Conn) error { onRead(c); return nil }},
			}
			stopEv, err := startEvents(ev)
			if err != nil {
				t.Fatalf("startEvents: %v", err)
			}
			ln, err := ev.Listen("tcp://127.0.0.1:0")
			if err != nil {
				stopEv()
				t.Fatalf("listen: %v", err)
			}
			cli, err := net.Dial("tcp", ln.Addr().String())
			if err != nil {
				_ = ln.Close()
				stopEv()
				t.Fatalf("dial: %v", err)
			}
			_, _ = cli.Write([]byte("ping"))
			return func() {
				_ = cli.Close()
				_ = ln.Close()
				stopEv()
			}
		})
	})

	t.Run("TLS", func(t *testing.T) {
		srvCfg, cliCfg := makeTestTLSConfigs(t)
		checkTurn(t, func(onRead func(uio.Conn)) func() {
			ev := &uio.Events{
				Handler: uio.FuncHandler{Read: func(c uio.Conn) error { onRead(c); return nil }},
			}
			stopEv, err := startEvents(ev)
			if err != nil {
				t.Fatalf("startEvents: %v", err)
			}
			ln, err := ev.Listen("tcp://127.0.0.1:0",
				uio.WithLayers(utls.ServerLayer(utls.LayerOptions{TLSConfig: srvCfg})))
			if err != nil {
				stopEv()
				t.Fatalf("listen: %v", err)
			}
			cliEv := &uio.Events{Handler: &blockio.Handler{}}
			stopCli, err := startEvents(cliEv)
			if err != nil {
				_ = ln.Close()
				stopEv()
				t.Fatalf("start cliEv: %v", err)
			}
			c, err := blockio.Dial(context.Background(), cliEv, "tcp://"+ln.Addr().String(),
				uio.WithLayers(utls.ClientLayer(utls.LayerOptions{TLSConfig: cliCfg})))
			if err != nil {
				stopCli()
				_ = ln.Close()
				stopEv()
				t.Fatalf("tls dial: %v", err)
			}
			_, _ = c.Write([]byte("ping"))
			return func() {
				_ = c.Close()
				stopCli()
				_ = ln.Close()
				stopEv()
			}
		})
	})

	t.Run("UMux", func(t *testing.T) {
		checkTurn(t, func(onRead func(uio.Conn)) func() {
			srv := umux.NewServer(umux.Config{
				Handler: uio.FuncHandler{Read: func(c uio.Conn) error { onRead(c); return nil }},
			})
			cli := umux.NewClient(umux.Config{Handler: &blockio.Handler{}})
			ln, err := srv.Listen("tcp://127.0.0.1:0")
			if err != nil {
				t.Fatalf("umux listen: %v", err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			sess, err := cli.Dial(ctx, "tcp://"+ln.Addr().String())
			if err != nil {
				_ = ln.Close()
				_ = srv.Close(nil)
				t.Fatalf("umux dial: %v", err)
			}
			st, err := sess.Open(ctx)
			if err != nil {
				_ = sess.Close(nil)
				_ = ln.Close()
				_ = srv.Close(nil)
				t.Fatalf("umux open: %v", err)
			}
			_, _ = st.Write([]byte("ping"))
			return func() {
				_ = st.Close()
				_ = sess.Close(nil)
				_ = ln.Close()
				_ = cli.Close(nil)
				_ = cli.Wait()
				_ = srv.Close(nil)
				_ = srv.Wait()
			}
		})
	})
}

func errString(err error) string {
	if err == nil {
		return "<nil>"
	}
	return err.Error()
}

// TestUnsupportedUDPAndNil verifies that datagram connections and nil inputs
// report uio.ErrUnsupported cleanly.
func TestUnsupportedUDPAndNil(t *testing.T) {
	if blockio.Of(nil) != nil {
		t.Fatal("Of(nil) != nil")
	}
	if _, err := blockio.Wrap(nil); !errors.Is(err, uio.ErrUnsupported) {
		t.Fatalf("Wrap(nil) = %v, want ErrUnsupported", err)
	}
	if _, err := blockio.NewWriter(nil); !errors.Is(err, uio.ErrUnsupported) {
		t.Fatalf("NewWriter(nil) = %v, want ErrUnsupported", err)
	}
	if _, err := blockio.Dial(context.Background(), nil, "tcp://127.0.0.1:1"); !errors.Is(err, uio.ErrUnsupported) {
		t.Fatalf("Dial(nil) = %v, want ErrUnsupported", err)
	}

	gotErr := make(chan error, 2)
	ev := &uio.Events{
		Handler: uio.FuncHandler{
			Open: func(c uio.Conn) {
				_, werr := blockio.Wrap(c)
				gotErr <- werr
				_, nwerr := blockio.NewWriter(c)
				gotErr <- nwerr
			},
			Read: func(c uio.Conn) error {
				_, _ = c.Discard(c.InboundBuffered())
				return nil
			},
		},
	}
	stopEv, err := startEvents(ev)
	if err != nil {
		t.Fatalf("startEvents: %v", err)
	}
	defer stopEv()

	ln, err := ev.Listen("udp://127.0.0.1:0")
	if err != nil {
		t.Fatalf("udp listen: %v", err)
	}
	defer ln.Close()

	pc, err := net.Dial("udp", ln.Addr().String())
	if err != nil {
		t.Fatalf("udp dial: %v", err)
	}
	defer pc.Close()
	_, _ = pc.Write([]byte("hi"))

	for range 2 {
		select {
		case err := <-gotErr:
			if !errors.Is(err, uio.ErrUnsupported) {
				t.Fatalf("UDP adapter err = %v, want ErrUnsupported", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for UDP Open")
		}
	}
}

// TestCloseWriteHalfOpen verifies bidirectional half-open shutdown semantics
// when Events.AllowHalfOpen is enabled.
func TestCloseWriteHalfOpen(t *testing.T) {
	c1, c2, stop, err := makeTCPPipe(true, nil, nil)
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	defer stop()

	bc1 := c1.(*blockio.Conn)
	bc2 := c2.(*blockio.Conn)

	req := []byte("client request before FIN")
	resp := []byte("server reply after reading client EOF")

	done := make(chan error, 1)
	go func() {
		got, err := io.ReadAll(bc2)
		if err != nil {
			done <- err
			return
		}
		if !bytes.Equal(got, req) {
			done <- errors.New("server request mismatch")
			return
		}
		if _, err := bc2.Write(resp); err != nil {
			done <- err
			return
		}
		if err := bc2.CloseWrite(); err != nil {
			done <- err
			return
		}
		done <- nil
	}()

	if _, err := bc1.Write(req); err != nil {
		t.Fatalf("c1 write: %v", err)
	}
	if err := bc1.CloseWrite(); err != nil {
		t.Fatalf("c1 CloseWrite: %v", err)
	}
	gotResp, err := io.ReadAll(bc1)
	if err != nil {
		t.Fatalf("c1 readall: %v", err)
	}
	if !bytes.Equal(gotResp, resp) {
		t.Fatalf("resp = %q, want %q", gotResp, resp)
	}
	if err := <-done; err != nil {
		t.Fatalf("server: %v", err)
	}

	// First Close succeeds; second returns net.ErrClosed.
	if err := bc1.Close(); err != nil {
		t.Fatalf("first Close = %v", err)
	}
	if err := bc1.Close(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("second Close = %v, want net.ErrClosed", err)
	}
	if err := bc1.CloseWrite(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("CloseWrite after Close = %v, want net.ErrClosed", err)
	}
}

// TestDeadlineRecoveryAndEmptyWrite checks deadline expiry recovery, repeated
// timer reuse, and empty-slice Read/Write edge cases.
func TestDeadlineRecoveryAndEmptyWrite(t *testing.T) {
	c1, c2, stop, err := makeTCPPipe(false, nil, nil)
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	defer stop()

	// Repeated SetReadDeadline calls reuse the single timer cleanly.
	for i := range 20 {
		if err := c1.SetReadDeadline(time.Now().Add(time.Duration(i+10) * time.Millisecond)); err != nil {
			t.Fatalf("SetReadDeadline: %v", err)
		}
	}
	// Past deadline fails empty Write and Read immediately.
	past := time.Now().Add(-time.Second)
	if err := c1.SetDeadline(past); err != nil {
		t.Fatalf("SetDeadline(past): %v", err)
	}
	if _, err := c1.Write(nil); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("Write(nil) past deadline = %v, want ErrDeadlineExceeded", err)
	}
	if _, err := c1.Read(nil); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("Read(nil) past deadline = %v, want ErrDeadlineExceeded", err)
	}

	// Clearing deadline restores full functionality on the same connection.
	if err := c1.SetDeadline(time.Time{}); err != nil {
		t.Fatalf("clear deadline: %v", err)
	}
	if n, err := c1.Write(nil); n != 0 || err != nil {
		t.Fatalf("Write(nil) open = (%d, %v), want (0, nil)", n, err)
	}
	if n, err := c1.Read(nil); n != 0 || err != nil {
		t.Fatalf("Read(nil) open = (%d, %v), want (0, nil)", n, err)
	}

	msg := []byte("alive-after-timeout")
	if _, err := c1.Write(msg); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(c2, buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(buf, msg) {
		t.Fatalf("got %q, want %q", buf, msg)
	}
}

// TestSmallMaxOutboundBuffered verifies writeGate piece-halving avoids livelock
// when Events.MaxOutboundBuffered is much smaller than writeWindow/2.
func TestSmallMaxOutboundBuffered(t *testing.T) {
	accepted := make(chan *blockio.Conn, 1)
	ev := &uio.Events{
		MaxOutboundBuffered: 8 << 10, // 8 KiB << 256 KiB (writeWindow/2)
		Handler: &blockio.Handler{
			Accept: func(c *blockio.Conn) { accepted <- c },
		},
	}
	stopEv, err := startEvents(ev)
	if err != nil {
		t.Fatalf("startEvents: %v", err)
	}
	defer stopEv()

	ln, err := ev.Listen("tcp://127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	c1, err := blockio.Dial(context.Background(), ev, "tcp://"+ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c1.Close()
	c2 := <-accepted
	defer c2.Close()

	payload := bytes.Repeat([]byte("0123456789abcdef"), 32<<10) // 512 KiB
	readDone := make(chan error, 1)
	go func() {
		got := make([]byte, len(payload))
		_, err := io.ReadFull(c2, got)
		if err == nil && !bytes.Equal(got, payload) {
			err = errors.New("payload mismatch")
		}
		readDone <- err
	}()

	n, err := c1.Write(payload)
	if err != nil || n != len(payload) {
		t.Fatalf("Write = (%d, %v), want (%d, nil)", n, err, len(payload))
	}
	if err := <-readDone; err != nil {
		t.Fatalf("read: %v", err)
	}
}

// TestUMuxZeroWindowNoBusySpin verifies that writing to a umux.Stream whose
// peer send window is exhausted parks cleanly (respecting SetWriteDeadline)
// and resumes with full throughput once the peer drains.
func TestUMuxZeroWindowNoBusySpin(t *testing.T) {
	accepted := make(chan *blockio.Conn, 1)
	srv := umux.NewServer(umux.Config{
		WindowSize: 16 << 10,
		Handler:    &blockio.Handler{Accept: func(c *blockio.Conn) { accepted <- c }},
	})
	cli := umux.NewClient(umux.Config{
		WindowSize: 16 << 10,
		Handler:    &blockio.Handler{},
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
	c1, err := blockio.Wrap(st)
	if err != nil {
		t.Fatalf("wrap: %v", err)
	}
	defer c1.Close()
	c2 := <-accepted
	defer c2.Close()

	// Stall c2 and write until c1 blocks on umux zero send window and times out.
	_ = c1.SetWriteDeadline(time.Now().Add(80 * time.Millisecond))
	chunk := bytes.Repeat([]byte("A"), 8<<10)
	var wrote int
	for {
		n, err := c1.Write(chunk)
		wrote += n
		if err != nil {
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("expected deadline exceeded, got %v", err)
			}
			break
		}
	}

	// Clear deadline and drain from c2 while c1 writes another 256 KiB.
	_ = c1.SetWriteDeadline(time.Time{})
	extra := bytes.Repeat([]byte("B"), 256<<10)
	drainErr := make(chan error, 1)
	go func() {
		buf := make([]byte, wrote+len(extra))
		if _, err := io.ReadFull(c2, buf); err != nil {
			drainErr <- err
			return
		}
		if !bytes.Equal(buf[wrote:], extra) {
			drainErr <- errors.New("extra payload mismatch")
			return
		}
		drainErr <- nil
	}()
	if _, err := c1.Write(extra); err != nil {
		t.Fatalf("write after recovery: %v", err)
	}
	if err := <-drainErr; err != nil {
		t.Fatalf("drain: %v", err)
	}
}

// TestWriterCallbackReadBlockingWrite verifies Writer's callback-read +
// blocking-write model, write deadlines, and Release unblocking.
func TestWriterCallbackReadBlockingWrite(t *testing.T) {
	writerCh := make(chan *blockio.Writer, 1)
	reqCh := make(chan string, 1)

	ev := &uio.Events{
		Handler: uio.FuncHandler{
			Open: func(c uio.Conn) {
				w, err := blockio.NewWriter(c)
				if err != nil {
					t.Errorf("NewWriter: %v", err)
					return
				}
				c.SetUserdata(w)
				writerCh <- w
			},
			Read: func(c uio.Conn) error {
				b := make([]byte, c.InboundBuffered())
				n, _ := c.Read(b)
				if n > 0 {
					reqCh <- string(b[:n])
				}
				return nil
			},
			Close: func(c uio.Conn, err error) {
				if w, ok := c.Userdata().(*blockio.Writer); ok {
					w.Release(err)
				}
			},
		},
	}
	stopEv, err := startEvents(ev)
	if err != nil {
		t.Fatalf("startEvents: %v", err)
	}
	defer stopEv()

	ln, err := ev.Listen("tcp://127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	cli, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer cli.Close()
	w := <-writerCh

	_, _ = cli.Write([]byte("fetch"))
	if req := <-reqCh; req != "fetch" {
		t.Fatalf("req = %q, want fetch", req)
	}

	// Large blocking write (2 MiB) from a worker goroutine with concurrent client read.
	big := bytes.Repeat([]byte("reply-block-"), 180000) // ~2.16 MiB
	readDone := make(chan error, 1)
	go func() {
		got := make([]byte, len(big))
		_, err := io.ReadFull(cli, got)
		if err == nil && !bytes.Equal(got, big) {
			err = errors.New("reply mismatch")
		}
		readDone <- err
	}()
	if n, err := w.Write(big); err != nil || n != len(big) {
		t.Fatalf("Writer.Write = (%d, %v)", n, err)
	}
	if err := <-readDone; err != nil {
		t.Fatalf("client read: %v", err)
	}

	// Past write deadline returns ErrDeadlineExceeded without closing.
	_ = w.SetWriteDeadline(time.Now().Add(-time.Second))
	if _, err := w.Write([]byte("late")); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("past deadline Write = %v, want ErrDeadlineExceeded", err)
	}
	_ = w.SetWriteDeadline(time.Time{})

	// Closing client triggers OnClose -> Release, ending future writes.
	_ = cli.Close()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := w.Write([]byte("after-close")); err != nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("Writer.Write did not fail after peer close and Release")
}

// TestReadFromRegularFileAndFallbacks tests ReadFrom across plain TCP (whole
// file, LimitedReader, LimitedReader past EOF), layered TLS (> 4 MiB chunked
// fallback), and non-file readers.
func TestReadFromRegularFileAndFallbacks(t *testing.T) {
	dir := t.TempDir()
	makeFile := func(name string, size int, fill byte) string {
		p := filepath.Join(dir, name)
		data := bytes.Repeat([]byte{fill, fill ^ 0x55, fill ^ 0xaa, fill ^ 0xff}, size/4+1)[:size]
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatalf("write file: %v", err)
		}
		return p
	}

	t.Run("PlainTCPAndLimitedPastEOF", func(t *testing.T) {
		c1, c2, stop, err := makeTCPPipe(true, nil, nil)
		if err != nil {
			t.Fatalf("pipe: %v", err)
		}
		defer stop()
		bc1 := c1.(*blockio.Conn)

		path := makeFile("plain.bin", 1<<20+1234, 0x31)
		want, _ := os.ReadFile(path)

		// 1) Whole file via ReadFrom.
		f1, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f1.Close()

		gotCh := make(chan []byte, 1)
		errCh := make(chan error, 1)
		go func() {
			b, err := io.ReadAll(c2)
			gotCh <- b
			errCh <- err
		}()

		n1, err := bc1.ReadFrom(f1)
		if err != nil || n1 != int64(len(want)) {
			t.Fatalf("ReadFrom whole = (%d, %v), want (%d, nil)", n1, err, len(want))
		}

		// 2) LimitedReader whose N exceeds file remaining (must clamp, not ErrUnexpectedEOF).
		f2, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f2.Close()
		if _, err := f2.Seek(int64(len(want)-4096), io.SeekStart); err != nil {
			t.Fatal(err)
		}
		lr := &io.LimitedReader{R: f2, N: 1 << 30}
		n2, err := bc1.ReadFrom(lr)
		if err != nil || n2 != 4096 {
			t.Fatalf("ReadFrom LimitedReader past EOF = (%d, %v), want (4096, nil)", n2, err)
		}
		if lr.N != (1<<30)-4096 {
			t.Fatalf("limit.N = %d, want %d", lr.N, (1<<30)-4096)
		}

		// 3) Non-file reader via ReadFrom (writerOnly path).
		tail := []byte("non-file-tail")
		n3, err := bc1.ReadFrom(bytes.NewReader(tail))
		if err != nil || n3 != int64(len(tail)) {
			t.Fatalf("ReadFrom bytes.Reader = (%d, %v)", n3, err)
		}
		_ = bc1.CloseWrite()

		if err := <-errCh; err != nil {
			t.Fatalf("readall: %v", err)
		}
		got := <-gotCh
		expected := append(append(append([]byte(nil), want...), want[len(want)-4096:]...), tail...)
		if !bytes.Equal(got, expected) {
			t.Fatalf("received %d bytes, want %d bytes", len(got), len(expected))
		}
	})

	// 6 MiB > 4 MiB sendfileReadMax: call ReadFrom directly and via LimitedReader
	// so os.File.WriteTo does not bypass (*blockio.Conn).ReadFrom.
	t.Run("TLSLargeFileChunkedFallback", func(t *testing.T) {
		srvCfg, cliCfg := makeTestTLSConfigs(t)
		c1, c2, stop, err := makeTCPPipe(
			false,
			[]uio.Layer{utls.ServerLayer(utls.LayerOptions{TLSConfig: srvCfg})},
			[]uio.Layer{utls.ClientLayer(utls.LayerOptions{TLSConfig: cliCfg})},
		)
		if err != nil {
			t.Fatalf("tls pipe: %v", err)
		}
		defer stop()
		bc1 := c1.(*blockio.Conn)

		size := 6<<20 + 777
		path := makeFile("tls.bin", size, 0x7a)
		want, _ := os.ReadFile(path)
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()

		gotCh := make(chan []byte, 1)
		errCh := make(chan error, 1)
		go func() {
			b := make([]byte, size)
			_, err := io.ReadFull(c2, b)
			gotCh <- b
			errCh <- err
		}()

		lr := &io.LimitedReader{R: f, N: int64(size)}
		n, err := bc1.ReadFrom(lr)
		if err != nil || n != int64(size) {
			t.Fatalf("ReadFrom TLS file = (%d, %v), want (%d, nil)", n, err, size)
		}
		if lr.N != 0 {
			t.Fatalf("lr.N = %d, want 0", lr.N)
		}
		if err := <-errCh; err != nil {
			t.Fatalf("tls read: %v", err)
		}
		if !bytes.Equal(<-gotCh, want) {
			t.Fatal("TLS file content mismatch")
		}
	})

	t.Run("EdgeCasesAndErrors", func(t *testing.T) {
		c1, c2, stop, err := makeTCPPipe(false, nil, nil)
		if err != nil {
			t.Fatalf("pipe: %v", err)
		}
		defer stop()
		bc1 := c1.(*blockio.Conn)

		// Empty file -> (0, nil).
		emptyPath := makeFile("empty.bin", 0, 0)
		ef, err := os.Open(emptyPath)
		if err != nil {
			t.Fatal(err)
		}
		defer ef.Close()
		if n, err := bc1.ReadFrom(ef); n != 0 || err != nil {
			t.Fatalf("ReadFrom empty = (%d, %v)", n, err)
		}

		// LimitedReader with N == 0 and N < file size.
		smallPath := makeFile("small.bin", 8192, 0x42)
		sf, err := os.Open(smallPath)
		if err != nil {
			t.Fatal(err)
		}
		defer sf.Close()
		if n, err := bc1.ReadFrom(&io.LimitedReader{R: sf, N: 0}); n != 0 || err != nil {
			t.Fatalf("ReadFrom limit 0 = (%d, %v)", n, err)
		}
		readDone := make(chan []byte, 1)
		go func() {
			buf := make([]byte, 1024+5)
			_, _ = io.ReadFull(c2, buf)
			readDone <- buf
		}()
		if n, err := bc1.ReadFrom(&io.LimitedReader{R: sf, N: 1024}); n != 1024 || err != nil {
			t.Fatalf("ReadFrom limit < rem = (%d, %v)", n, err)
		}

		// Non-regular *os.File (pipe) falls back to io.Copy(writerOnly{c}, r).
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer pr.Close()
		go func() {
			_, _ = pw.Write([]byte("pipes"))
			_ = pw.Close()
		}()
		if n, err := bc1.ReadFrom(pr); n != 5 || err != nil {
			t.Fatalf("ReadFrom pipe = (%d, %v)", n, err)
		}
		got := <-readDone
		if !bytes.HasSuffix(got, []byte("pipes")) {
			t.Fatalf("pipe suffix mismatch: %q", got[1024:])
		}

		// Past write deadline fails ReadFrom before sending.
		_ = bc1.SetWriteDeadline(time.Now().Add(-time.Second))
		if _, err := sf.Seek(0, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		if _, err := bc1.ReadFrom(sf); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("ReadFrom past deadline = %v, want ErrDeadlineExceeded", err)
		}
		_ = bc1.SetWriteDeadline(time.Time{})

		// Fallback write error during chunked transfer on TLS when deadline expires.
		// Bound outbound and socket buffers so a stalled peer deterministically
		// triggers backpressure before the 60ms deadline fires even on fast hosts.
		srvCfg, cliCfg := makeTestTLSConfigs(t)
		tlsAccepted := make(chan *blockio.Conn, 1)
		tlsEv := &uio.Events{
			MaxOutboundBuffered: 128 << 10,
			Handler:             &blockio.Handler{Accept: func(c *blockio.Conn) { tlsAccepted <- c }},
		}
		stopTLSEv, err := startEvents(tlsEv)
		if err != nil {
			t.Fatal(err)
		}
		defer stopTLSEv()
		tlsLn, err := tlsEv.Listen("tcp://127.0.0.1:0", uio.WithLayers(utls.ServerLayer(utls.LayerOptions{TLSConfig: srvCfg})))
		if err != nil {
			t.Fatal(err)
		}
		defer tlsLn.Close()
		tc1, err := blockio.Dial(context.Background(), tlsEv, "tcp://"+tlsLn.Addr().String(), uio.WithLayers(utls.ClientLayer(utls.LayerOptions{TLSConfig: cliCfg})))
		if err != nil {
			t.Fatal(err)
		}
		defer tc1.Close()
		tc2 := <-tlsAccepted
		defer tc2.Close()
		if sc, ok := uio.SocketOf(tc1.Unwrap()); ok {
			_ = sc.SetWriteBuffer(32 << 10)
		}
		if sc, ok := uio.SocketOf(tc2.Unwrap()); ok {
			_ = sc.SetReadBuffer(32 << 10)
		}
		bigPath := makeFile("big_timeout.bin", 6<<20, 0x99)
		bf, err := os.Open(bigPath)
		if err != nil {
			t.Fatal(err)
		}
		defer bf.Close()
		_ = tc1.SetWriteDeadline(time.Now().Add(60 * time.Millisecond))
		if _, err := tc1.ReadFrom(bf); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("ReadFrom TLS stalled = %v, want ErrDeadlineExceeded", err)
		}
	})

	t.Run("SmallMaxOutboundBufferedRetry", func(t *testing.T) {
		accepted := make(chan *blockio.Conn, 1)
		ev := &uio.Events{
			MaxOutboundBuffered: 32 << 10,
			Handler:             &blockio.Handler{Accept: func(c *blockio.Conn) { accepted <- c }},
		}
		stopEv, err := startEvents(ev)
		if err != nil {
			t.Fatal(err)
		}
		defer stopEv()
		ln, err := ev.Listen("tcp://127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		c1, err := blockio.Dial(context.Background(), ev, "tcp://"+ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer c1.Close()
		c2 := <-accepted
		defer c2.Close()

		// Queue bytes so OutboundBuffered() > 0 before ReadFrom on a small limit.
		path := makeFile("small_limit.bin", 256<<10, 0x55)
		want, _ := os.ReadFile(path)
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()

		pre := bytes.Repeat([]byte("P"), 32<<10)
		gotCh := make(chan []byte, 1)
		errCh := make(chan error, 1)
		go func() {
			time.Sleep(15 * time.Millisecond)
			b := make([]byte, len(pre)+len(want))
			_, err := io.ReadFull(c2, b)
			gotCh <- b
			errCh <- err
		}()
		if _, err := c1.Write(pre); err != nil {
			t.Fatal(err)
		}
		n, err := c1.ReadFrom(f)
		if err != nil || n != int64(len(want)) {
			t.Fatalf("ReadFrom small limit = (%d, %v), want (%d, nil)", n, err, len(want))
		}
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}
		got := <-gotCh
		if !bytes.Equal(got[:len(pre)], pre) || !bytes.Equal(got[len(pre):], want) {
			t.Fatal("small-limit ReadFrom payload mismatch")
		}
	})
}

// TestWrapIdempotentAndNoGoroutineLeak verifies Wrap/Of idempotency and checks
// that creating, using, and closing many connections leaves no goroutines behind.
func TestWrapIdempotentAndNoGoroutineLeak(t *testing.T) {
	c1, c2, stop, err := makeTCPPipe(false, nil, nil)
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	bc1 := c1.(*blockio.Conn)
	if blockio.Of(bc1.Unwrap()) != bc1 {
		t.Fatal("Of(Unwrap) did not return Conn")
	}
	again, err := blockio.Wrap(bc1.Unwrap())
	if err != nil || again != bc1 {
		t.Fatalf("second Wrap = (%v, %v), want same Conn", again, err)
	}
	_ = c2.Close()
	stop()

	runtime.GC()
	time.Sleep(50 * time.Millisecond)
	base := runtime.NumGoroutine()

	accepted := make(chan *blockio.Conn, 64)
	ev := &uio.Events{
		Handler: &blockio.Handler{
			Accept: func(c *blockio.Conn) {
				accepted <- c
			},
		},
	}
	stopEv, err := startEvents(ev)
	if err != nil {
		t.Fatalf("startEvents: %v", err)
	}
	ln, err := ev.Listen("tcp://127.0.0.1:0")
	if err != nil {
		stopEv()
		t.Fatalf("listen: %v", err)
	}
	addr := "tcp://" + ln.Addr().String()

	var wg sync.WaitGroup
	for range 32 {
		c, err := blockio.Dial(context.Background(), ev, addr)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		s := <-accepted
		wg.Add(1)
		go func(c, s *blockio.Conn) {
			defer wg.Done()
			_ = c.SetReadDeadline(time.Now().Add(time.Second))
			_, _ = c.Write([]byte("ping"))
			buf := make([]byte, 4)
			_, _ = io.ReadFull(s, buf)
			_, _ = s.Write(buf)
			_, _ = io.ReadFull(c, buf)
			_ = c.Close()
			_ = s.Close()
		}(c, s)
	}
	wg.Wait()
	_ = ln.Close()
	stopEv()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= base+4 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("possible goroutine leak: baseline=%d, now=%d", base, runtime.NumGoroutine())
}

// TestLifecycleAndHandlerEdgeCases covers closed-conn Wrap/NewWriter/deadlines,
// Handler OnTimer / UDP Open / Dial errors, Write deadline reset while blocked,
// transport Abort error reporting, and Detach edge cases.
func TestLifecycleAndHandlerEdgeCases(t *testing.T) {
	t.Run("ClosedConnDeadlinesAndWrap", func(t *testing.T) {
		c1, c2, stop, err := makeTCPPipe(false, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
		bc1 := c1.(*blockio.Conn)
		raw1 := bc1.Unwrap()

		// Trigger OnTimer through Handler -> driver.
		_ = raw1.SetWakeDeadline(time.Now().Add(2 * time.Millisecond))
		time.Sleep(15 * time.Millisecond)

		// Empty Write/Set*Deadline after Close return net.ErrClosed.
		if err := bc1.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if _, err := bc1.Write(nil); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("Write(nil) after Close = %v", err)
		}
		if err := bc1.SetDeadline(time.Now().Add(time.Second)); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("SetDeadline after Close = %v", err)
		}
		if err := bc1.SetReadDeadline(time.Now().Add(time.Second)); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("SetReadDeadline after Close = %v", err)
		}
		if err := bc1.SetWriteDeadline(time.Now().Add(time.Second)); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("SetWriteDeadline after Close = %v", err)
		}
		if _, _, err := bc1.Detach(); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("Detach after Close = %v", err)
		}

		// Wait until raw2 closes, then Wrap and NewWriter on an already-closed conn.
		_ = c2.Close()
		raw2 := c2.(*blockio.Conn).Unwrap()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) && raw2.State()&uio.StateClosed == 0 {
			time.Sleep(2 * time.Millisecond)
		}
		raw2.SetUserdata(nil)
		wc, err := blockio.Wrap(raw2)
		if err != nil {
			t.Fatalf("Wrap closed = %v", err)
		}
		if _, err := wc.Write([]byte("x")); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("Write on closed Wrap = %v", err)
		}
		w, err := blockio.NewWriter(raw2)
		if err != nil {
			t.Fatalf("NewWriter closed = %v", err)
		}
		if err := w.SetWriteDeadline(time.Now().Add(time.Second)); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("SetWriteDeadline on closed Writer = %v", err)
		}
		w.Release(nil)
	})

	t.Run("HandlerUDPAndDialErrors", func(t *testing.T) {
		// Handler on UDP closes unsupported UDP connections cleanly in OnOpen.
		ev := &uio.Events{Handler: &blockio.Handler{}}
		stopEv, err := startEvents(ev)
		if err != nil {
			t.Fatal(err)
		}
		defer stopEv()

		ln, err := ev.Listen("udp://127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		// Dialing UDP via blockio.Dial returns uio.ErrUnsupported.
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, err := blockio.Dial(ctx, ev, "udp://"+ln.Addr().String()); !errors.Is(err, uio.ErrUnsupported) {
			t.Fatalf("Dial UDP = %v, want ErrUnsupported", err)
		}

		// Dialing an invalid/closed address propagates DialContext error.
		if _, err := blockio.Dial(ctx, ev, "tcp://127.0.0.1:1"); err == nil {
			t.Fatal("expected Dial error to port 1")
		}

		// Direct Handler callbacks with nil userdata are no-ops.
		h := &blockio.Handler{}
		c1, c2, stop, err := makeTCPPipe(false, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		raw := c1.(*blockio.Conn).Unwrap()
		prev := raw.Userdata()
		raw.SetUserdata(nil)
		_ = h.OnRead(raw)
		_ = h.OnTimer(raw)
		raw.SetUserdata(prev)
		_ = c2.Close()
		stop()
	})

	t.Run("WriteDeadlineResetWhileBlocked", func(t *testing.T) {
		c1, c2, stop, err := makeTCPPipe(false, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
		_ = c2 // stalled reader

		_ = c1.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
		done := make(chan error, 1)
		go func() {
			buf := bytes.Repeat([]byte("Z"), 64<<10)
			for {
				if _, err := c1.Write(buf); err != nil {
					done <- err
					return
				}
			}
		}()
		// Reset write deadline while Write is parked in waitRoom (exercises timer.Reset).
		time.Sleep(30 * time.Millisecond)
		_ = c1.SetWriteDeadline(time.Now().Add(30 * time.Millisecond))
		select {
		case err := <-done:
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("Write err = %v, want ErrDeadlineExceeded", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Write did not time out after deadline reset")
		}
	})

	t.Run("TransportAbortReadFailedAndDetachEmpty", func(t *testing.T) {
		c1, c2, stop, err := makeTCPPipe(false, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer stop()

		// Detach with armed read deadline timer and empty window returns nil buffered.
		bc1 := c1.(*blockio.Conn)
		_ = bc1.SetReadDeadline(time.Now().Add(time.Minute))
		raw1, buffered, err := bc1.Detach()
		if err != nil || raw1 == nil || len(buffered) != 0 {
			t.Fatalf("Detach empty = (%v, %d, %v)", raw1, len(buffered), err)
		}
		if _, _, err := bc1.Detach(); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("second Detach = %v, want net.ErrClosed", err)
		}

		// Abort raw2 with a custom cause -> Read reports that cause (readFailed).
		bc2 := c2.(*blockio.Conn)
		wantErr := errors.New("custom transport abort")
		_ = bc2.Unwrap().Abort(wantErr)
		if _, err := bc2.Read(make([]byte, 8)); !errors.Is(err, wantErr) {
			t.Fatalf("Read after Abort = %v, want %v", err, wantErr)
		}
		_ = raw1.Close()
	})
}
