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

package uhttp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urpc/uio"
)

// TestPostHandlerSlowTrickleUnreadBodyDoesNotPinWorker reproduces H8: when a
// handler responds immediately without reading a large/chunked request body and
// the client trickles 1 byte at a time (staying under BodyTimeout), finishRequest
// must bound post-handler body draining instead of pinning the executor worker
// and withholding the response indefinitely.
func TestPostHandlerSlowTrickleUnreadBodyDoesNotPinWorker(t *testing.T) {
	workerDone := make(chan struct{})
	h := HandlerFunc(func(w ResponseWriter, _ *Request) {
		w.WriteHeader(StatusUnauthorized)
		_, _ = w.WriteString("denied")
	})
	addr := startServer(t, h, Options{BodyTimeout: 5 * time.Second})

	cli, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	// Send chunked POST head + 1st small chunk without final 0\r\n\r\n, then trickle.
	_, err = fmt.Fprintf(cli, "POST /reject HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n1\r\na\r\n")
	if err != nil {
		t.Fatal(err)
	}
	stopTrickle := make(chan struct{})
	defer close(stopTrickle)
	go func() {
		t := time.NewTicker(30 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-stopTrickle:
				return
			case <-t.C:
				_, werr := cli.Write([]byte("1\r\na\r\n"))
				if werr != nil {
					return
				}
			}
		}
	}()

	go func() {
		defer close(workerDone)
		_ = cli.SetReadDeadline(time.Now().Add(2 * time.Second))
		resp, rerr := http.ReadResponse(bufio.NewReader(cli), nil)
		if rerr != nil {
			t.Errorf("ReadResponse failed: %v", rerr)
			return
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != StatusUnauthorized || string(body) != "denied" {
			t.Errorf("got %d %q, want 401 denied", resp.StatusCode, string(body))
		}
	}()

	select {
	case <-workerDone:
	case <-time.After(1 * time.Second):
		t.Fatal("post-handler unread body drain pinned worker and delayed response on trickle client")
	}
}

// TestHijackAfterDeferAndReadAheadUnpaused verifies:
// 1. After Defer(w), Hijack/SwitchProtocols does not auto-complete the deferred
//    request: ownership stays with the caller until d.Complete() runs, and
//    calling d.Complete() cleanly retires workerActive and allows Shutdown.
// 2. When trailing upgrade frames exceed MaxHeaderBytes (arming holdReadAhead),
//    SwitchProtocols/Hijack must immediately release hc.ahead so subsequent
//    upgraded frames flow even before ServeHTTP returns.
func TestHijackAfterDeferAndReadAheadUnpaused(t *testing.T) {
	t.Run("hijack_after_defer_requires_complete_and_retires_cleanly", func(t *testing.T) {
		serveReturned := make(chan struct{})
		hijacked := make(chan struct{})
		completeNow := make(chan struct{})
		completed := make(chan struct{})
		h := HandlerFunc(func(w ResponseWriter, _ *Request) {
			d, err := Defer(w)
			if err != nil {
				t.Errorf("Defer: %v", err)
				return
			}
			go func() {
				conn, err := w.Hijack()
				if err != nil {
					t.Errorf("Hijack: %v", err)
					d.Complete()
					close(completed)
					return
				}
				close(hijacked)
				// Wait until ServeHTTP has returned and the test releases us to
				// verify Hijack did not auto-complete before d.Complete().
				<-completeNow
				_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"))
				_ = conn.Close()
				d.Complete()
				close(completed)
			}()
			<-hijacked
			close(serveReturned)
		})
		srv, addr := startServerOf(t, h, Options{})
		respCh := make(chan error, 1)
		go func() {
			resp, err := http.Get("http://" + addr + "/")
			if err == nil {
				_ = resp.Body.Close()
			}
			respCh <- err
		}()
		<-serveReturned
		close(completeNow)
		if err := <-respCh; err != nil {
			t.Fatal(err)
		}
		<-completed
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Fatalf("Shutdown hung after Defer+Hijack+Complete: %v", err)
		}
	})

	t.Run("read_ahead_unpaused_on_switch_protocols", func(t *testing.T) {
		const maxHdr = 1024
		const frame1Size = 2048
		const frame2Size = 1024

		gotAll := make(chan int, 1)
		var totalRead atomic.Int32
		driver := uio.FuncHandler{
			Read: func(c uio.Conn) error {
				n := c.InboundBuffered()
				if n > 0 {
					_, _ = c.Discard(n)
					if totalRead.Add(int32(n)) >= frame1Size+frame2Size {
						select {
						case gotAll <- int(totalRead.Load()):
						default:
						}
					}
				}
				return nil
			},
		}

		holdHandler := make(chan struct{})
		switched := make(chan struct{})
		h := HandlerFunc(func(w ResponseWriter, _ *Request) {
			// Give onAsyncRead time to observe frame1 > MaxHeaderBytes and call holdReadAhead.
			time.Sleep(25 * time.Millisecond)
			raw, err := w.SwitchProtocols("raw")
			if err != nil {
				t.Errorf("SwitchProtocols: %v", err)
				return
			}
			raw.SetUserdata(driver)
			_ = raw.Wake()
			close(switched)
			// Stay inside ServeHTTP until frame2 arrives on the upgraded driver!
			<-holdHandler
		})
		defer func() {
			select {
			case <-holdHandler:
			default:
				close(holdHandler)
			}
		}()

		addr := startServer(t, h, Options{MaxHeaderBytes: maxHdr})
		cli, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer cli.Close()

		req := "GET /up HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: raw\r\n\r\n"
		if _, err := cli.Write(append([]byte(req), bytes.Repeat([]byte("1"), frame1Size)...)); err != nil {
			t.Fatal(err)
		}
		<-switched
		// Read 101 Switching Protocols response, then send frame2 while ServeHTTP is still blocked!
		br := bufio.NewReader(cli)
		resp, err := http.ReadResponse(br, nil)
		if err != nil || resp.StatusCode != StatusSwitchingProtocols {
			t.Fatalf("upgrade resp = %v, %v", resp, err)
		}
		if _, err := cli.Write(bytes.Repeat([]byte("2"), frame2Size)); err != nil {
			t.Fatal(err)
		}

		select {
		case <-gotAll:
		case <-time.After(800 * time.Millisecond):
			t.Fatalf("upgraded connection stuck read-paused in holdReadAhead (read=%d, want %d)",
				totalRead.Load(), frame1Size+frame2Size)
		}
	})
}

// TestAllowHalfOpenClientFINHandling reproduces H10: under AllowHalfOpen: true,
// client FIN on idle keep-alive must close promptly, and client FIN mid-header
// or mid-body must fail immediately instead of hanging until timeouts.
func TestAllowHalfOpenClientFINHandling(t *testing.T) {
	bodyErrCh := make(chan error, 1)
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		if string(r.URI.Path) == "/stream" {
			_, err := io.ReadAll(r.Body)
			bodyErrCh <- err
			w.WriteHeader(StatusBadRequest)
			return
		}
		_, _ = w.WriteString("ok")
	})
	addr := startServer(t, h, Options{
		AllowHalfOpen: true,
		IdleTimeout:   10 * time.Second,
		HeaderTimeout: 10 * time.Second,
		BodyTimeout:   10 * time.Second,
	})

	t.Run("idle_fin_closes_promptly", func(t *testing.T) {
		tc, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer tc.Close()
		_ = tc.(*net.TCPConn).CloseWrite()
		_ = tc.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		var b [16]byte
		_, rerr := tc.Read(b[:])
		if !errors.Is(rerr, io.EOF) {
			t.Fatalf("idle FIN did not close promptly under AllowHalfOpen: %v", rerr)
		}
	})

	t.Run("truncated_head_fin_replies_400", func(t *testing.T) {
		tc, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer tc.Close()
		_, _ = tc.Write([]byte("GET / HTTP/1.1\r\nHost: x"))
		_ = tc.(*net.TCPConn).CloseWrite()
		_ = tc.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		raw, _ := io.ReadAll(tc)
		if !bytes.Contains(raw, []byte("400 Bad Request")) {
			t.Fatalf("truncated head + FIN got %q, want 400 Bad Request", string(raw))
		}
	})

	t.Run("truncated_stream_body_fin_fails_reader", func(t *testing.T) {
		tc, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer tc.Close()
		_, _ = tc.Write([]byte("POST /stream HTTP/1.1\r\nHost: x\r\nContent-Length: 1048576\r\n\r\nhello"))
		_ = tc.(*net.TCPConn).CloseWrite()
		select {
		case berr := <-bodyErrCh:
			if berr == nil {
				t.Fatal("expected body read error on truncated body + FIN, got nil")
			}
		case <-time.After(600 * time.Millisecond):
			t.Fatal("handler r.Body.Read hung after client FIN on incomplete streaming body")
		}
	})

	t.Run("truncated_buffered_body_fin_replies_400", func(t *testing.T) {
		for i := range 60 {
			tc, err := net.DialTimeout("tcp", addr, 2*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = tc.Write([]byte("POST /half HTTP/1.1\r\nHost: x\r\nContent-Length: 1024\r\n\r\nshort"))
			_ = tc.(*net.TCPConn).CloseWrite()
			_ = tc.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
			raw, rerr := io.ReadAll(tc)
			_ = tc.Close()
			if rerr != nil || !bytes.Contains(raw, []byte("400 Bad Request")) {
				t.Fatalf("iter %d: truncated buffered body + FIN got %q, err=%v (want 400 Bad Request + EOF)", i, string(raw), rerr)
			}
		}
	})

	t.Run("layered_keepalive_and_fin_no_offturn_state_race", func(t *testing.T) {
		srv := NewServer(Options{
			AllowHalfOpen: true,
			Handler: HandlerFunc(func(w ResponseWriter, _ *Request) {
				_, _ = w.WriteString("layered-ok")
			}),
		})
		done := make(chan error, 1)
		go func() { done <- srv.Serve() }()
		t.Cleanup(func() {
			_ = srv.Close()
			<-done
		})
		var ln uio.Listener
		var lerr error
		for dl := time.Now().Add(2 * time.Second); ; {
			ln, lerr = srv.Listen("127.0.0.1:0", uio.WithLayers(uio.PassThroughLayer))
			if lerr == nil || time.Now().After(dl) {
				break
			}
			time.Sleep(time.Millisecond)
		}
		if lerr != nil {
			t.Fatal(lerr)
		}
		for i := range 40 {
			tc, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			_ = tc.SetDeadline(time.Now().Add(2 * time.Second))
			br := bufio.NewReader(tc)
			for range 3 {
				if _, err := tc.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
					t.Fatal(err)
				}
				resp, err := http.ReadResponse(br, nil)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = io.ReadAll(resp.Body)
				_ = resp.Body.Close()
			}
			// Send one final request immediately followed by FIN so stack.turn()
			// and async finishRequest() overlap concurrently on layered delivery state.
			_, _ = tc.Write([]byte("GET /last HTTP/1.1\r\nHost: x\r\n\r\n"))
			_ = tc.(*net.TCPConn).CloseWrite()
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				_ = tc.Close()
				t.Fatalf("iter %d: final response err=%v", i, err)
			}
			_, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			var eofBuf [8]byte
			if _, rerr := br.Read(eofBuf[:]); !errors.Is(rerr, io.EOF) {
				_ = tc.Close()
				t.Fatalf("iter %d: expected clean EOF after layered keep-alive + FIN, got %v", i, rerr)
			}
			_ = tc.Close()
		}
	})
}

// TestShutdownClosesPartialPipelinedAndCancelsConnectDial reproduces M5 and M7.
func TestShutdownClosesPartialPipelinedAndCancelsConnectDial(t *testing.T) {
	t.Run("partial_pipelined_head_does_not_stall_shutdown", func(t *testing.T) {
		srv, addr := startServerOf(t, HandlerFunc(func(w ResponseWriter, _ *Request) {
			_, _ = w.WriteString("ok")
		}), Options{HeaderTimeout: -1})

		cli, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer cli.Close()

		// Send 1 complete request + incomplete pipelined 2nd request head.
		_, err = cli.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\nGET /stalled "))
		if err != nil {
			t.Fatal(err)
		}
		br := bufio.NewReader(cli)
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Fatalf("Shutdown timed out on stalled partial pipelined head: %v", err)
		}
	})

	t.Run("close_cancels_inflight_connect_dial", func(t *testing.T) {
		dialEntered := make(chan struct{})
		dialCanceled := make(chan error, 1)
		srv, addr := startServerOf(t, nil, Options{
			ConnectDial: func(ctx context.Context, _ string) (net.Conn, error) {
				close(dialEntered)
				<-ctx.Done()
				dialCanceled <- ctx.Err()
				return nil, ctx.Err()
			},
		})

		cli, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer cli.Close()
		_, _ = cli.Write([]byte("CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n"))
		<-dialEntered
		_ = srv.Close()

		select {
		case <-dialCanceled:
		case <-time.After(500 * time.Millisecond):
			t.Fatal("Server.Close did not cancel in-flight ConnectDial context")
		}
	})
}

// TestStreamingFlushArmsWriteDeadlineOnFullSocket reproduces M6: when a
// streaming handler writes chunks smaller than MaxOutboundBuffered/window and
// calls Flush() onto a full socket (0 bytes sent, OutboundBuffered > 0) while
// staying alive inside ServeHTTP, Flush() must arm WriteTimeout.
func TestStreamingFlushArmsWriteDeadlineOnFullSocket(t *testing.T) {
	releaseHandler := make(chan struct{})
	defer close(releaseHandler)
	flushed := make(chan struct{}, 1)

	srv, addr := startServerOf(t, HandlerFunc(func(w ResponseWriter, r *Request) {
		chunk := bytes.Repeat([]byte("s"), 32<<10)
		// Write and Flush enough (3 MiB < 4 MiB async window) to overflow the OS
		// socket buffers into uio's OutboundBuffered > 0 without hitting waitForRoom.
		for range 96 {
			if _, err := w.Write(chunk); err != nil {
				return
			}
			if err := w.Flush(); err != nil {
				return
			}
		}
		select {
		case flushed <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-releaseHandler:
		}
	}), Options{
		WriteTimeout:        120 * time.Millisecond,
		MaxOutboundBuffered: 4 << 20,
	}, uio.WithListenControl(func(_, _ string, fd uintptr) error {
		return setSmallSendBuf(fd)
	}))

	cli, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	if tc, ok := cli.(*net.TCPConn); ok {
		_ = tc.SetReadBuffer(4096)
	}
	_, _ = cli.Write([]byte("GET /sse HTTP/1.1\r\nHost: x\r\n\r\n"))

	select {
	case <-flushed:
	case <-time.After(1 * time.Second):
	}

	// Wait for WriteTimeout to close the connection while handler is still open.
	deadline := time.Now().Add(900 * time.Millisecond)
	for time.Now().Before(deadline) {
		if srv.Events().Stats().ActiveConnections == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("streaming Flush on full socket did not arm WriteTimeout (active=%d)",
		srv.Events().Stats().ActiveConnections)
}

// TestSmallMaxBodyBytesDoesNotDeadlockLongChunkExtension reproduces L4: when
// MaxHeaderBytes + MaxBodyBytes < maxChunkLine + 2 (4098), a legal chunk size
// line with a 2000-byte chunk extension must not deadlock against MaxInboundBuffered.
func TestSmallMaxBodyBytesDoesNotDeadlockLongChunkExtension(t *testing.T) {
	addr := startServer(t, HandlerFunc(func(w ResponseWriter, r *Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(StatusBadRequest)
			return
		}
		_, _ = w.Write(b)
	}), Options{
		MaxHeaderBytes: 1024,
		MaxBodyBytes:   512,
		BodyTimeout:    2 * time.Second,
	})

	cli, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	part1 := "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n4;ext=" + strings.Repeat("a", 1600)
	part2 := strings.Repeat("b", 400) + "\r\nping\r\n0\r\n\r\n"
	if _, err := cli.Write([]byte(part1)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	if _, err := cli.Write([]byte(part2)); err != nil {
		t.Fatal(err)
	}

	_ = cli.SetReadDeadline(time.Now().Add(800 * time.Millisecond))
	resp, err := http.ReadResponse(bufio.NewReader(cli), nil)
	if err != nil {
		t.Fatalf("chunked request with legal 2000B extension deadlocked: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != StatusOK || string(body) != "ping" {
		t.Fatalf("got %d %q, want 200 ping", resp.StatusCode, string(body))
	}
}

// TestConnectIdleTimeoutExpiresAfterTraffic verifies that ConnectIdleTimeout
// still closes a CONNECT tunnel after initial traffic shifts connectDriver.last
// past the initial wake deadline (an empty timer/wake turn's follow-up OnRead
// must not refresh connectDriver.last and keep an idle tunnel open forever).
func TestConnectIdleTimeoutExpiresAfterTraffic(t *testing.T) {
	upLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upLn.Close()

	gotTraffic := make(chan struct{})
	done := make(chan struct{})
	defer close(done)
	go func() {
		upConn, aerr := upLn.Accept()
		if aerr != nil {
			return
		}
		defer upConn.Close()
		var buf [5]byte
		if _, rerr := io.ReadFull(upConn, buf[:]); rerr == nil {
			close(gotTraffic)
		}
		<-done
	}()

	addr := startServer(t, nil, Options{
		ConnectIdleTimeout: 90 * time.Millisecond,
		ConnectDial: func(ctx context.Context, target string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", target)
		},
	})

	cli, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	_ = cli.SetDeadline(time.Now().Add(2 * time.Second))
	br := bufio.NewReader(cli)
	target := upLn.Addr().String()
	_, err = cli.Write([]byte("CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("CONNECT", "http://"+target, nil)
	resp, err := http.ReadResponse(br, req)
	if err != nil || resp.StatusCode != StatusOK {
		t.Fatalf("CONNECT handshake = %v, %v", resp, err)
	}

	// Shift connectDriver.last ~30ms past initial SetWakeDeadline, then go silent.
	time.Sleep(30 * time.Millisecond)
	if _, err := cli.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	<-gotTraffic

	_ = cli.SetReadDeadline(time.Now().Add(650 * time.Millisecond))
	var eofBuf [8]byte
	_, rerr := br.Read(eofBuf[:])
	if !errors.Is(rerr, io.EOF) {
		t.Fatalf("idle CONNECT tunnel was not closed by ConnectIdleTimeout after traffic: %v", rerr)
	}
}

type doneNotifyExecutor struct {
	done chan struct{}
}

func (e doneNotifyExecutor) Submit(task uio.IOTask) bool {
	go func() {
		task.RunTask()
		close(e.done)
	}()
	return true
}

func (e doneNotifyExecutor) SubmitBatch(tasks []uio.IOTask) int {
	for _, task := range tasks {
		e.Submit(task)
	}
	return len(tasks)
}

// TestFailBodyHoldAfterHandlerReturnFinalizes reproduces the 48-core race where
// failBody wakes a handler blocked in r.Body.Read (via a.body.fail(ErrBodyTimeout))
// and the handler writes 408 + completes completeSlow (calling body.release())
// BEFORE the turn goroutine reaches a.body.holdFailed(). Previously holdFailed
// paused reads unconditionally after release(), leaving the connection
// permanently read-paused so finalizeAsync/beginLinger never sent FIN.
func TestFailBodyHoldAfterHandlerReturnFinalizes(t *testing.T) {
	exec := doneNotifyExecutor{done: make(chan struct{})}
	var once sync.Once
	hook := func() {
		once.Do(func() {
			<-exec.done
		})
	}
	testHookFailBodyHold.Store(&hook)
	t.Cleanup(func() { testHookFailBodyHold.Store(nil) })

	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		_, err := io.Copy(io.Discard, r.Body)
		if !errors.Is(err, ErrBodyTimeout) {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Connection", "close")
		w.WriteHeader(StatusRequestTimeout)
	})
	addr := startServer(t, h, Options{
		Executor:    exec,
		BodyTimeout: 60 * time.Millisecond,
	})

	cli, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	_ = cli.SetDeadline(time.Now().Add(2 * time.Second))

	// Content-Length > streamWindow (256 KiB) routes through streamBody; send
	// 8 KiB and stall without closing write half so BodyTimeout triggers failBody.
	if _, err := cli.Write([]byte("POST /slow HTTP/1.1\r\nHost: x\r\nContent-Length: 400000\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.Write(make([]byte, 8192)); err != nil {
		t.Fatal(err)
	}

	br := bufio.NewReader(cli)
	req, _ := http.NewRequest("POST", "http://x/slow", nil)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		t.Fatalf("ReadResponse: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != StatusRequestTimeout {
		t.Fatalf("status = %d, want 408", resp.StatusCode)
	}

	// finalizeAsync -> beginLinger(0) must have sent CloseWrite() (FIN) promptly;
	// if holdFailed left reads paused after release(), finalizeAsync never runs!
	_ = cli.SetReadDeadline(time.Now().Add(400 * time.Millisecond))
	if _, err := br.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("after 408 reply: got %v, want io.EOF (connection stuck read-paused without finalizeAsync)", err)
	}
}

type holdUntilClosingLayer struct {
	uio.PassThrough
	mu  sync.Mutex
	buf []byte
}

func (l *holdUntilClosingLayer) OnWrite(_ uio.LayerContext, p []byte) (int, error) {
	l.mu.Lock()
	l.buf = append(l.buf, p...)
	l.mu.Unlock()
	return len(p), nil
}

func (l *holdUntilClosingLayer) OutboundHeld(uio.LayerContext) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buf)
}

func (l *holdUntilClosingLayer) OnTurnEnd(ctx uio.LayerContext) {
	l.mu.Lock()
	out := l.buf
	l.buf = nil
	l.mu.Unlock()
	if len(out) > 0 {
		_, _ = ctx.Lower().Write(out)
	}
}

// TestArmIfQueuedFlushRaceDoesNotAbortGracefulCloseDrain deterministically pins
// the race between a turn entering armIfQueued (when output is queued and wdAt
// is still 0) and an off-turn handler completing a graceful Close (e.g.
// Connection: close or AllowHalfOpen peerEOF). Returning c.Flush()'s
// net.ErrClosed from Server.onRead/onTimer would escalate the graceful drain
// into an immediate abort and truncate the queued HTTP response.
func TestArmIfQueuedFlushRaceDoesNotAbortGracefulCloseDrain(t *testing.T) {
	exec := doneNotifyExecutor{done: make(chan struct{})}
	wroteCh := make(chan struct{})
	allowFinishCh := make(chan struct{})
	hookHit := make(chan struct{})

	var hookOnce sync.Once
	hook := func() {
		hookOnce.Do(func() {
			close(hookHit)
			close(allowFinishCh)
			<-exec.done
		})
	}
	testHookArmIfQueuedFlush.Store(&hook)
	t.Cleanup(func() { testHookArmIfQueuedFlush.Store(nil) })

	wantBody := bytes.Repeat([]byte("graceful-drain-"), 5000) // 75 KiB > 32 KiB asyncCoalesceCap -> sent directly to layer without arming wdAt
	srv := NewServer(Options{
		Executor:      exec,
		AllowHalfOpen: true,
		Handler: HandlerFunc(func(w ResponseWriter, _ *Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(wantBody)))
			w.Header().Set("Connection", "close")
			_, _ = w.Write(wantBody)
			close(wroteCh)
			<-allowFinishCh
		}),
	})
	done := make(chan error, 1)
	go func() { done <- srv.Serve() }()
	t.Cleanup(func() {
		_ = srv.Close()
		<-done
	})

	var (
		ln   uio.Listener
		lerr error
	)
	layer := uio.LayerFunc(func(uio.LayerContext) uio.LayerHandler {
		return &holdUntilClosingLayer{}
	})
	for dl := time.Now().Add(2 * time.Second); ; {
		ln, lerr = srv.Listen("127.0.0.1:0", uio.WithLayers(layer))
		if lerr == nil || time.Now().After(dl) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if lerr != nil {
		t.Fatal(lerr)
	}

	cli, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	_ = cli.SetDeadline(time.Now().Add(3 * time.Second))

	if _, err := cli.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-wroteCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for handler write")
	}

	// Send client FIN to trigger OnRead -> armIfQueued while OutboundBuffered > 0 and wdAt == 0.
	if err := cli.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-hookHit:
	case <-time.After(2 * time.Second):
		close(allowFinishCh)
		t.Fatal("timed out waiting for testHookArmIfQueuedFlush")
	}

	br := bufio.NewReader(cli)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("ReadResponse: %v (graceful close drain aborted by armIfQueued Flush!)", err)
	}
	got, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || !bytes.Equal(got, wantBody) {
		t.Fatalf("body len=%d err=%v, want %d bytes", len(got), err, len(wantBody))
	}
}

// TestOnTimerProcessesBufferedRequestBeforeExpiring reproduces the S05 soak
// race ("s05 legit read: unexpected EOF"): when a read turn receives a complete
// HTTP request into InboundBuffered() after HeaderTimeout/IdleTimeout elapsed
// while the turn was queued, uio runs OnTimer before OnRead. onTimer must parse
// unpaused buffered bytes first rather than closing the connection or replying
// 408 over an already-received complete request.
func TestOnTimerProcessesBufferedRequestBeforeExpiring(t *testing.T) {
	srv := NewServer(Options{
		HeaderTimeout: 30 * time.Millisecond,
		IdleTimeout:   40 * time.Millisecond,
		Handler: HandlerFunc(func(w ResponseWriter, r *Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(StatusBadRequest)
				return
			}
			_, _ = w.WriteString("ok:")
			_, _ = w.Write(body)
		}),
	})
	ev := srv.Events()
	prevObs := ev.Observer
	var delayNextRead atomic.Bool
	delayNextRead.Store(true)
	ev.Observer = uio.FuncHandler{
		BytesRead: func(c uio.Conn, n int) {
			if prevObs != nil {
				prevObs.OnBytesRead(c, n)
			}
			if delayNextRead.CompareAndSwap(true, false) {
				// Simulate turn scheduling delay after socket.Recv / conn.Read
				// already placed the full request into InboundBuffered() right
				// before fireWakeTimer runs OnTimer.
				time.Sleep(45 * time.Millisecond)
			}
		},
		BytesWritten: func(c uio.Conn, n int) {
			if prevObs != nil {
				prevObs.OnBytesWritten(c, n)
			}
		},
	}
	started := make(chan string, 1)
	prevHooks := ev.Hooks
	ev.Hooks = uio.FuncHandler{
		Start: func(e *uio.Events) {
			if prevHooks != nil {
				prevHooks.OnStart(e)
			}
			ln, err := srv.Listen("tcp://127.0.0.1:0")
			if err != nil {
				t.Error(err)
				return
			}
			started <- ln.Addr().String()
		},
		Stop: func(e *uio.Events) {
			if prevHooks != nil {
				prevHooks.OnStop(e)
			}
		},
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve() }()
	t.Cleanup(func() {
		_ = srv.Close()
		<-serveDone
	})
	addr := <-started

	cli, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	_ = cli.SetDeadline(time.Now().Add(2 * time.Second))
	br := bufio.NewReader(cli)

	// 1. First request (races against HeaderTimeout = 30ms with bytes buffered).
	if _, err := cli.Write([]byte("POST /ok HTTP/1.1\r\nHost: localhost\r\nContent-Length: 5\r\n\r\nhello")); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("first request ReadResponse: %v", err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != StatusOK || string(got) != "ok:hello" {
		t.Fatalf("first response = %d %q, want 200 ok:hello", resp.StatusCode, got)
	}

	// 2. Keep-alive second request (races against IdleTimeout = 40ms with bytes buffered).
	delayNextRead.Store(true)
	if _, err := cli.Write([]byte("POST /ok HTTP/1.1\r\nHost: localhost\r\nContent-Length: 5\r\n\r\nworld")); err != nil {
		t.Fatal(err)
	}
	resp2, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("second request ReadResponse: %v", err)
	}
	got2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != StatusOK || string(got2) != "ok:world" {
		t.Fatalf("second response = %d %q, want 200 ok:world", resp2.StatusCode, got2)
	}
}



