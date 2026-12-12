package uhttp_test

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/uhttp"
	"github.com/urpc/uio/uhttp/middleware"
)

func startTestServer(t *testing.T, h uhttp.Handler, opts uhttp.Options) string {
	t.Helper()
	opts.Handler = h
	srv := uhttp.NewServer(opts)
	started := make(chan struct{})
	prev := srv.Events().Hooks
	srv.Events().Hooks = uio.FuncHandler{
		Start: func(ev *uio.Events) {
			if prev != nil {
				prev.OnStart(ev)
			}
			close(started)
		},
		Stop: func(ev *uio.Events) {
			if prev != nil {
				prev.OnStop(ev)
			}
		},
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve() }()
	<-started
	ln, err := srv.Listen("tcp4://127.0.0.1:0")
	if err != nil {
		_ = srv.Close()
		<-errCh
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		<-errCh
	})
	return ln.Addr().String()
}

func TestChunkExtensionSmugglingAndLeadingOWSRejected(t *testing.T) {
	bodyErrCh := make(chan error, 8)
	addr := startTestServer(t, uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		_, err := io.ReadAll(r.Body)
		bodyErrCh <- err
		if err != nil {
			w.WriteHeader(uhttp.StatusBadRequest)
			return
		}
		_, _ = w.WriteString("ok")
	}), uhttp.Options{})

	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "bare_lf_in_chunk_ext",
			raw:  "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n5;ext=\n0\r\n\r\nhello\r\n0\r\n\r\n",
		},
		{
			name: "bare_cr_in_chunk_ext",
			raw:  "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n5;a\rb\r\nhello\r\n0\r\n\r\n",
		},
		{
			name: "leading_ows_before_chunk_size",
			raw:  "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n 5\r\nhello\r\n0\r\n\r\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := net.DialTimeout("tcp", addr, 2*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(2 * time.Second))
			if _, err := io.WriteString(c, tc.raw); err != nil {
				t.Fatal(err)
			}
			rawResp, _ := io.ReadAll(c)
			if strings.HasPrefix(string(rawResp), "HTTP/1.1 200") {
				t.Fatalf("%s: expected rejection, got %q", tc.name, rawResp)
			}
			select {
			case berr := <-bodyErrCh:
				if !errors.Is(berr, uhttp.ErrChunked) {
					t.Fatalf("%s: body err = %v, want ErrChunked", tc.name, berr)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("%s: timed out waiting for handler body error", tc.name)
			}
		})
	}
}

func TestHandlerConnectionCloseAndNoDuplicate(t *testing.T) {
	mux := uhttp.NewServeMux()
	mux.HandleFunc("GET /auto", func(w uhttp.ResponseWriter, _ *uhttp.Request) {
		w.Header().Set("Connection", "close")
		_, _ = w.WriteString("bye")
	})
	mux.HandleFunc("GET /explicit", func(w uhttp.ResponseWriter, _ *uhttp.Request) {
		w.Header().Set("Connection", "close")
		w.Header().Set("Content-Length", "3")
		_, _ = w.WriteString("bye")
	})
	addr := startTestServer(t, mux, uhttp.Options{})

	for _, path := range []string{"/auto", "/explicit"} {
		t.Run(path, func(t *testing.T) {
			c, err := net.DialTimeout("tcp", addr, 2*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(2 * time.Second))
			_, _ = fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: x\r\n\r\n", path)
			// Server must close the connection after replying, so ReadAll returns cleanly.
			rawResp, err := io.ReadAll(c)
			if err != nil {
				t.Fatalf("ReadAll (expected server close): %v", err)
			}
			head, body, ok := strings.Cut(string(rawResp), "\r\n\r\n")
			if !ok {
				t.Fatalf("malformed response: %q", rawResp)
			}
			if body != "bye" {
				t.Fatalf("body = %q, want bye", body)
			}
			if n := strings.Count(strings.ToLower(head+"\r\n"), "\r\nconnection: close\r\n"); n != 1 {
				t.Fatalf("Connection: close count = %d, want 1 in head:\n%s", n, head)
			}
		})
	}
}

func TestTrailerOmittedOnHTTP10AndBodyless(t *testing.T) {
	mux := uhttp.NewServeMux()
	mux.HandleFunc("/t", func(w uhttp.ResponseWriter, _ *uhttp.Request) {
		w.Header().Set("Trailer", "X-End")
		w.Header().Set(uhttp.TrailerPrefix+"X-Dyn", "1")
		_, _ = w.WriteString("body")
		w.Header().Set("X-End", "done")
	})
	mux.HandleFunc("/empty", func(w uhttp.ResponseWriter, _ *uhttp.Request) {
		w.Header().Set("Trailer", "X-End")
		w.Header().Set(uhttp.TrailerPrefix+"X-Dyn", "1")
		w.WriteHeader(uhttp.StatusNoContent)
	})
	addr := startTestServer(t, mux, uhttp.Options{})

	check := func(name, rawReq, method string) {
		t.Helper()
		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = io.WriteString(c, rawReq)
		req, _ := http.NewRequest(method, "http://x/", nil)
		resp, err := http.ReadResponse(bufio.NewReader(c), req)
		if err != nil {
			t.Fatalf("%s: ReadResponse: %v", name, err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if got := resp.Header.Get("Trailer"); got != "" {
			t.Fatalf("%s: unexpected Trailer header %q", name, got)
		}
		for k := range resp.Header {
			if strings.HasPrefix(k, uhttp.TrailerPrefix) {
				t.Fatalf("%s: leaked TrailerPrefix header %q", name, k)
			}
		}
	}
	check("http10", "GET /t HTTP/1.0\r\nHost: x\r\n\r\n", "GET")
	check("head", "HEAD /t HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n", "HEAD")
	check("204", "GET /empty HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n", "GET")
}

func TestSendFileAndWriteSharedContentLengthAndEdgeCases(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "sf-*")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString("0123456789abcdef"); err != nil {
		t.Fatal(err)
	}

	errCh := make(chan error, 4)
	mux := uhttp.NewServeMux()
	mux.HandleFunc("GET /sf-overflow", func(w uhttp.ResponseWriter, _ *uhttp.Request) {
		w.Header().Set("Content-Length", "4")
		_, err := w.SendFile(f, 0, 8)
		errCh <- err
		_, _ = w.WriteString("1234")
	})
	mux.HandleFunc("HEAD /sf-head", func(w uhttp.ResponseWriter, _ *uhttp.Request) {
		w.Header().Set("Content-Length", "16")
		n, err := w.SendFile(f, 0, -1)
		if err != nil || n < 0 {
			errCh <- fmt.Errorf("HEAD SendFile(-1) = (%d, %v)", n, err)
		} else {
			errCh <- nil
		}
	})
	mux.HandleFunc("GET /ws-edge", func(w uhttp.ResponseWriter, _ *uhttp.Request) {
		w.Header().Set("Content-Length", "4")
		if n, err := w.WriteShared(nil); n != 0 || err != nil {
			errCh <- fmt.Errorf("WriteShared(nil) = (%d, %v)", n, err)
			return
		}
		sb := uio.NewSharedBuffer([]byte("12345678"))
		defer sb.Release()
		_, err := w.WriteShared(sb)
		errCh <- err
		_, _ = w.WriteString("1234")
	})
	addr := startTestServer(t, mux, uhttp.Options{})

	client := &http.Client{Timeout: 2 * time.Second}
	defer client.CloseIdleConnections()

	resp, err := client.Get("http://" + addr + "/sf-overflow")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if got := <-errCh; !errors.Is(got, uhttp.ErrContentLength) {
		t.Fatalf("SendFile overflow err = %v, want ErrContentLength", got)
	}

	resp, err = client.Head("http://" + addr + "/sf-head")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := <-errCh; got != nil {
		t.Fatal(got)
	}

	resp, err = client.Get("http://" + addr + "/ws-edge")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if got := <-errCh; !errors.Is(got, uhttp.ErrContentLength) {
		t.Fatalf("WriteShared overflow err = %v, want ErrContentLength", got)
	}
}

func TestMiddlewareCompressStatusAndSendFileAndAdapterUnwrap(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "gzsf-*")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	content := bytes.Repeat([]byte("hello-gzip-sendfile-"), 200)
	if _, err := f.Write(content); err != nil {
		t.Fatal(err)
	}

	mux := uhttp.NewServeMux()
	// Small buffered body under Compress + Timeout must keep 200 OK (not 504).
	mux.Handle("GET /small-timeout", middleware.Chain(
		uhttp.HandlerFunc(func(w uhttp.ResponseWriter, _ *uhttp.Request) {
			_, _ = w.WriteString("tiny")
		}),
		middleware.Compress(),
		middleware.Timeout(2*time.Second),
	))
	// Compress + SendFile with offset < 0 (reads from current pos) and offset >= 0, count < 0 (preserves seek pos).
	mux.Handle("GET /gz-sf-cur", middleware.Chain(
		uhttp.HandlerFunc(func(w uhttp.ResponseWriter, _ *uhttp.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = f.Seek(10, io.SeekStart)
			if _, err := w.SendFile(f, -1, -1); err != nil {
				t.Errorf("SendFile(-1, -1): %v", err)
			}
		}),
		middleware.Compress(),
	))
	mux.Handle("GET /gz-sf-off", middleware.Chain(
		uhttp.HandlerFunc(func(w uhttp.ResponseWriter, _ *uhttp.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = f.Seek(0, io.SeekStart)
			if _, err := w.SendFile(f, 20, -1); err != nil {
				t.Errorf("SendFile(20, -1): %v", err)
			}
			pos, _ := f.Seek(0, io.SeekCurrent)
			if pos != 0 {
				t.Errorf("SendFile(20, -1) mutated seek pos to %d, want 0", pos)
			}
		}),
		middleware.Compress(),
	))
	// AdaptHandler wrapped in middleware.Logger must still support ResponseController deadlines.
	dlErrCh := make(chan error, 1)
	mux.Handle("GET /adapt-mw", middleware.Chain(
		uhttp.AdaptHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			rc := http.NewResponseController(w)
			err1 := rc.SetWriteDeadline(time.Now().Add(2 * time.Second))
			err2 := rc.SetReadDeadline(time.Now().Add(2 * time.Second))
			if err1 != nil {
				dlErrCh <- err1
			} else {
				dlErrCh <- err2
			}
			_, _ = w.Write([]byte("ok"))
		})),
		middleware.Logger(func(middleware.LogEntry) {}),
	))

	addr := startTestServer(t, mux, uhttp.Options{})
	tr := &http.Transport{DisableCompression: true}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 2 * time.Second}

	// 1. Small body + Compress + Timeout.
	req, _ := http.NewRequest("GET", "http://"+addr+"/small-timeout", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(b) != "tiny" {
		t.Fatalf("/small-timeout = (%d, %q), want (200, tiny)", resp.StatusCode, b)
	}

	// 2. Compress SendFile offset < 0.
	for _, tc := range []struct {
		path string
		want []byte
	}{
		{"/gz-sf-cur", content[10:]},
		{"/gz-sf-off", content[20:]},
	} {
		req, _ := http.NewRequest("GET", "http://"+addr+tc.path, nil)
		req.Header.Set("Accept-Encoding", "gzip")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.Header.Get("Content-Encoding") != "gzip" {
			t.Fatalf("%s: Content-Encoding = %q, want gzip", tc.path, resp.Header.Get("Content-Encoding"))
		}
		gr, err := gzip.NewReader(resp.Body)
		if err != nil {
			t.Fatalf("%s: gzip.NewReader: %v", tc.path, err)
		}
		got, err := io.ReadAll(gr)
		_ = gr.Close()
		resp.Body.Close()
		if err != nil || !bytes.Equal(got, tc.want) {
			t.Fatalf("%s: len(got)=%d want=%d err=%v", tc.path, len(got), len(tc.want), err)
		}
	}

	// 3. AdaptHandler wrapped in middleware.Logger supports ResponseController deadlines.
	resp, err = client.Get("http://" + addr + "/adapt-mw")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if err := <-dlErrCh; err != nil {
		t.Fatalf("ResponseController deadline through middleware failed: %v", err)
	}
}

func TestTinyChunkBatchingAndFramingOverheadCap(t *testing.T) {
	mux := uhttp.NewServeMux()
	mux.HandleFunc("POST /echo", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = r.SpliceTo(w)
	})
	mux.HandleFunc("POST /sink", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			return // leave response uncommitted so Server maps the stream fault
		}
		_, _ = w.WriteString("ok")
	})
	addr := startTestServer(t, mux, uhttp.Options{MaxBodyBytes: 256 << 10})

	// 1. Valid multi-thousand 1-byte chunked echo (5,000 * 5B overhead = 25 KiB
	// overhead <= max(256KiB/16, 32KiB) = 32 KiB, crossing multiple 8 KiB
	// stage flushes).
	t.Run("batched_1byte_chunks_valid", func(t *testing.T) {
		const count = 5000
		var req bytes.Buffer
		req.Grow(64 + count*6)
		req.WriteString("POST /echo HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
		for range count {
			req.WriteString("1\r\nA\r\n")
		}
		req.WriteString("0\r\n\r\n")

		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		go func() {
			_, _ = c.Write(req.Bytes())
		}()
		hreq, _ := http.NewRequest("POST", "http://x/echo", nil)
		resp, err := http.ReadResponse(bufio.NewReader(c), hreq)
		if err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("ReadAll echoed body: %v", err)
		}
		if resp.StatusCode != 200 || len(body) != count || !bytes.Equal(body, bytes.Repeat([]byte("A"), count)) {
			t.Fatalf("status=%d len=%d, want 200 len=%d", resp.StatusCode, len(body), count)
		}
	})

	// 2. Uncommitted handler returning on chunk-framing overhead overflow answers
	// 413 Content Too Large with Connection: close (never a silent 200 OK).
	t.Run("framing_overhead_uncommitted_413", func(t *testing.T) {
		const count = 20000 // 20,000 * 5B = 100 KiB overhead > 32 KiB cap, 20 KiB payload < 256 KiB
		var req bytes.Buffer
		req.Grow(64 + count*6)
		req.WriteString("POST /sink HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
		for range count {
			req.WriteString("1\r\nA\r\n")
		}
		req.WriteString("0\r\n\r\n")

		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		go func() {
			_, _ = c.Write(req.Bytes())
		}()
		hreq, _ := http.NewRequest("POST", "http://x/sink", nil)
		resp, err := http.ReadResponse(bufio.NewReader(c), hreq)
		if err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != uhttp.StatusContentTooLarge {
			t.Fatalf("status = %d, want 413", resp.StatusCode)
		}
		if !resp.Close {
			t.Fatalf("expected Connection: close on 413 rejection")
		}
	})

	// 3. Mid-stream chunked echo where response headers were already flushed
	// (because > autoCLMax of decoded payload streamed out before the request
	// body faulted) must abort without appending 0\r\n\r\n, so an HTTP/1.1
	// client sees io.ErrUnexpectedEOF rather than a complete 200.
	t.Run("mid_stream_chunked_fault_no_valid_eof", func(t *testing.T) {
		var req bytes.Buffer
		req.WriteString("POST /echo HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
		// First send > 4 KiB autoCLMax (5 * 16 KiB = 80 KiB) so echo transitions
		// from autoCL to streaming chunked and flushes 200 OK headers.
		bigChunk := bytes.Repeat([]byte("B"), 16<<10)
		for range 5 {
			fmt.Fprintf(&req, "%x\r\n", len(bigChunk))
			req.Write(bigChunk)
			req.WriteString("\r\n")
		}
		initialEnd := req.Len()
		// Then append 30,000 1-byte chunks (150 KiB framing overhead > 32 KiB cap).
		for range 30000 {
			req.WriteString("1\r\nA\r\n")
		}
		req.WriteString("0\r\n\r\n")

		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		raw := req.Bytes()
		if _, err := c.Write(raw[:initialEnd]); err != nil {
			t.Fatal(err)
		}
		br := bufio.NewReader(c)
		hreq, _ := http.NewRequest("POST", "http://x/echo", nil)
		resp, err := http.ReadResponse(br, hreq)
		if err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		if resp.StatusCode != 200 {
			t.Fatalf("initial streaming status = %d, want 200", resp.StatusCode)
		}
		go func() {
			_, _ = c.Write(raw[initialEnd:])
		}()
		_, err = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err == nil {
			t.Fatalf("expected truncated chunked stream error on mid-stream body fault, got clean 200 EOF")
		}
	})
}

func TestUnidledPipelineCapClosesUnpacedStreamButKeepsDrainedBurstsOpen(t *testing.T) {
	mux := uhttp.NewServeMux()
	mux.HandleFunc("GET /ok", func(w uhttp.ResponseWriter, _ *uhttp.Request) {
		w.Header().Set("Content-Length", "2")
		_, _ = w.WriteString("ok")
	})
	srv := uhttp.NewServer(uhttp.Options{Handler: mux})
	started := make(chan struct{})
	prev := srv.Events().Hooks
	srv.Events().Hooks = uio.FuncHandler{
		Start: func(ev *uio.Events) {
			if prev != nil {
				prev.OnStart(ev)
			}
			close(started)
		},
		Stop: func(ev *uio.Events) {
			if prev != nil {
				prev.OnStop(ev)
			}
		},
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve() }()
	<-started
	ln, err := srv.Listen("tcp4://127.0.0.1:0")
	if err != nil {
		_ = srv.Close()
		<-errCh
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		<-errCh
	})
	addr := ln.Addr().String()
	oneReq := []byte("GET /ok HTTP/1.1\r\nHost: x\r\n\r\n")

	t.Run("drained-bursts-stay-alive-past-cap", func(t *testing.T) {
		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		br := bufio.NewReader(c)
		hreq, _ := http.NewRequest("GET", "http://x/ok", nil)

		const burst = 64
		const bursts = 40 // 2,560 total requests on one connection (> 1,024 cap)
		batch := bytes.Repeat(oneReq, burst)
		for b := range bursts {
			if _, err := c.Write(batch); err != nil {
				t.Fatalf("burst %d write: %v", b, err)
			}
			for i := range burst {
				resp, err := http.ReadResponse(br, hreq)
				if err != nil {
					t.Fatalf("burst %d resp %d: %v", b, i, err)
				}
				body, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != 200 || string(body) != "ok" || resp.Close {
					t.Fatalf("burst %d resp %d: status=%d body=%q close=%v", b, i, resp.StatusCode, body, resp.Close)
				}
			}
		}
	})

	t.Run("sliding-window-16-stays-alive-past-cap", func(t *testing.T) {
		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		br := bufio.NewReader(c)
		hreq, _ := http.NewRequest("GET", "http://x/ok", nil)

		const total = 4000
		const window = 16
		const refill = 5
		if _, err := c.Write(bytes.Repeat(oneReq, window)); err != nil {
			t.Fatal(err)
		}
		sent := window
		recvd := 0
		pendingRefill := 0
		for recvd < total {
			resp, err := http.ReadResponse(br, hreq)
			if err != nil {
				t.Fatalf("resp %d: %v", recvd, err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != 200 || string(body) != "ok" || resp.Close {
				t.Fatalf("resp %d: status=%d body=%q close=%v", recvd, resp.StatusCode, body, resp.Close)
			}
			recvd++
			pendingRefill++
			if sent < total && (pendingRefill >= refill || sent-recvd == 0) {
				n := min(pendingRefill, total-sent)
				if _, err := c.Write(bytes.Repeat(oneReq, n)); err != nil {
					t.Fatalf("refill at %d: %v", sent, err)
				}
				sent += n
				pendingRefill = 0
			}
		}
	})

	t.Run("undrained-pipeline-closes-cleanly-at-cap", func(t *testing.T) {
		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))

		const floodReqs = 2500
		go func() {
			_, _ = c.Write(bytes.Repeat(oneReq, floodReqs))
		}()

		br := bufio.NewReader(c)
		hreq, _ := http.NewRequest("GET", "http://x/ok", nil)
		served := 0
		sawClose := false
		for {
			resp, err := http.ReadResponse(br, hreq)
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				break
			}
			if err != nil {
				t.Fatalf("after %d responses: %v", served, err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != 200 || string(body) != "ok" {
				t.Fatalf("resp %d: status=%d body=%q", served, resp.StatusCode, body)
			}
			served++
			if resp.Close {
				sawClose = true
				break
			}
		}
		if !sawClose || served < 256 || served >= floodReqs {
			t.Fatalf("served=%d sawClose=%v, want graceful Connection: close around cap (< %d)", served, sawClose, floodReqs)
		}
		deadline := time.Now().Add(2 * time.Second)
		for srv.Stats().ActiveConns > 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if got := srv.Stats().ActiveConns; got != 0 {
			t.Fatalf("ActiveConns = %d after unidled pipeline cap close, want 0", got)
		}
	})
}
