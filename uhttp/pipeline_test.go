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
	"bytes"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urpc/uio"
)

func TestPipelineBatchDeepAndMixed(t *testing.T) {
	mux := NewServeMux()
	mux.HandleFunc("GET /item/{id}", func(w ResponseWriter, r *Request) {
		id := r.PathValue("id")
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.WriteString("get:" + id)
	})
	mux.HandleFunc("POST /echo", func(w ResponseWriter, r *Request) {
		body, _ := io.ReadAll(r.Body)
		_, _ = w.Write(body)
	})
	mux.HandleFunc("GET /big/{id}", func(w ResponseWriter, r *Request) {
		id := r.PathValue("id")
		payload := bytes.Repeat([]byte(id[:1]), 24<<10)
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(payload)
	})
	mux.HandleFunc("GET /flush/{id}", func(w ResponseWriter, r *Request) {
		id := r.PathValue("id")
		_, _ = w.WriteString("a:")
		_ = w.Flush()
		_, _ = w.WriteString(id)
	})

	_, addr := startServerOf(t, mux, Options{})

	// 1. 64 pipelined GETs in one write (exceeds both 4 KiB single-pass chunk
	//    and maxPipelineBatch=32), followed by a 65th request on the same conn.
	c, br := dial(t, addr)
	var wire bytes.Buffer
	for i := 0; i < 64; i++ {
		fmt.Fprintf(&wire, "GET /item/%d HTTP/1.1\r\nHost: example.com\r\nX-Seq: %d\r\n\r\n", i, i)
	}
	if _, err := c.Write(wire.Bytes()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 64; i++ {
		resp := readResp(t, br, "GET")
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("req %d read body: %v", i, err)
		}
		want := fmt.Sprintf("get:%d", i)
		if resp.StatusCode != 200 || string(body) != want {
			t.Fatalf("req %d: got %d %q, want 200 %q", i, resp.StatusCode, body, want)
		}
	}
	// Connection stays alive after the batch.
	fmt.Fprintf(c, "GET /item/after HTTP/1.1\r\nHost: example.com\r\n\r\n")
	resp := readResp(t, br, "GET")
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "get:after" {
		t.Fatalf("after batch: got %q, want get:after", body)
	}

	// 2. Mixed GET + large (>16 KiB) + Flush + POST with body + GET in one write.
	c2, br2 := dial(t, addr)
	wire.Reset()
	wire.WriteString("GET /item/1 HTTP/1.1\r\nHost: x\r\n\r\n")
	wire.WriteString("GET /big/Z HTTP/1.1\r\nHost: x\r\n\r\n")
	wire.WriteString("GET /flush/3 HTTP/1.1\r\nHost: x\r\n\r\n")
	wire.WriteString("POST /echo HTTP/1.1\r\nHost: x\r\nContent-Length: 5\r\n\r\nhello")
	wire.WriteString("GET /item/5 HTTP/1.1\r\nHost: x\r\n\r\n")
	if _, err := c2.Write(wire.Bytes()); err != nil {
		t.Fatal(err)
	}
	r1 := readResp(t, br2, "GET")
	b1, _ := io.ReadAll(r1.Body)
	_ = r1.Body.Close()
	if string(b1) != "get:1" {
		t.Fatalf("r1 = %q", b1)
	}
	r2 := readResp(t, br2, "GET")
	b2, _ := io.ReadAll(r2.Body)
	_ = r2.Body.Close()
	if len(b2) != 24<<10 || b2[0] != 'Z' || b2[len(b2)-1] != 'Z' {
		t.Fatalf("r2 len=%d", len(b2))
	}
	r3 := readResp(t, br2, "GET")
	b3, _ := io.ReadAll(r3.Body)
	_ = r3.Body.Close()
	if string(b3) != "a:3" {
		t.Fatalf("r3 = %q", b3)
	}
	r4 := readResp(t, br2, "POST")
	b4, _ := io.ReadAll(r4.Body)
	_ = r4.Body.Close()
	if string(b4) != "hello" {
		t.Fatalf("r4 = %q", b4)
	}
	r5 := readResp(t, br2, "GET")
	b5, _ := io.ReadAll(r5.Body)
	_ = r5.Body.Close()
	if string(b5) != "get:5" {
		t.Fatalf("r5 = %q", b5)
	}
}

func TestPipelineBatchClosePanicMalformedAndHijack(t *testing.T) {
	origLog := log.Writer()
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(origLog) })

	var trailingRan atomic.Int32
	mux := NewServeMux()
	mux.HandleFunc("GET /ok/{id}", func(w ResponseWriter, r *Request) {
		_, _ = w.WriteString("ok:" + r.PathValue("id"))
	})
	mux.HandleFunc("GET /close", func(w ResponseWriter, r *Request) {
		w.Header().Set("Connection", "close")
		_, _ = w.WriteString("bye")
	})
	mux.HandleFunc("GET /panic", func(w ResponseWriter, r *Request) {
		panic("pipeline-boom")
	})
	mux.HandleFunc("GET /never", func(w ResponseWriter, r *Request) {
		trailingRan.Add(1)
		_, _ = w.WriteString("nope")
	})
	mux.HandleFunc("GET /hijack", func(w ResponseWriter, r *Request) {
		conn, err := w.Hijack()
		if err != nil {
			t.Errorf("Hijack: %v", err)
			return
		}
		_, _ = conn.Write([]byte("RAW-HIJACK\n"))
		_ = conn.Close()
	})

	_, addr := startServerOf(t, mux, Options{})

	// 1. Handler sets Connection: close mid-batch -> earlier + close responses
	//    arrive, connection closes, trailing pipelined requests do not run.
	c1, br1 := dial(t, addr)
	_, _ = c1.Write([]byte(
		"GET /ok/1 HTTP/1.1\r\nHost: x\r\n\r\n" +
			"GET /close HTTP/1.1\r\nHost: x\r\n\r\n" +
			"GET /never HTTP/1.1\r\nHost: x\r\n\r\n"))
	r1 := readResp(t, br1, "GET")
	b1, _ := io.ReadAll(r1.Body)
	_ = r1.Body.Close()
	if string(b1) != "ok:1" {
		t.Fatalf("close case r1 = %q", b1)
	}
	r2 := readResp(t, br1, "GET")
	b2, _ := io.ReadAll(r2.Body)
	_ = r2.Body.Close()
	if string(b2) != "bye" || !r2.Close {
		t.Fatalf("close case r2 = %q close=%v", b2, r2.Close)
	}
	_ = c1.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := br1.ReadByte(); err != io.EOF {
		t.Fatalf("close case expected EOF, got %v", err)
	}

	// 2. Panic mid-batch flushes already-completed prior responses and closes.
	c2, br2 := dial(t, addr)
	_, _ = c2.Write([]byte(
		"GET /ok/p1 HTTP/1.1\r\nHost: x\r\n\r\n" +
			"GET /ok/p2 HTTP/1.1\r\nHost: x\r\n\r\n" +
			"GET /panic HTTP/1.1\r\nHost: x\r\n\r\n" +
			"GET /never HTTP/1.1\r\nHost: x\r\n\r\n"))
	for _, want := range []string{"ok:p1", "ok:p2"} {
		rp := readResp(t, br2, "GET")
		bp, _ := io.ReadAll(rp.Body)
		_ = rp.Body.Close()
		if string(bp) != want {
			t.Fatalf("panic case got %q, want %q", bp, want)
		}
	}
	_ = c2.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := br2.ReadByte(); err != io.EOF {
		t.Fatalf("panic case expected EOF after prior responses, got %v", err)
	}
	if trailingRan.Load() != 0 {
		t.Fatalf("trailing pipelined requests ran %d times after close/panic", trailingRan.Load())
	}

	// 3. Valid GETs followed by malformed request: valid responses arrive, then 400.
	c3, br3 := dial(t, addr)
	_, _ = c3.Write([]byte(
		"GET /ok/m1 HTTP/1.1\r\nHost: x\r\n\r\n" +
			"GET /ok/m2 HTTP/1.1\r\nHost: x\r\n\r\n" +
			"BAD REQUEST LINE\r\n\r\n"))
	for _, want := range []string{"ok:m1", "ok:m2"} {
		rm := readResp(t, br3, "GET")
		bm, _ := io.ReadAll(rm.Body)
		_ = rm.Body.Close()
		if string(bm) != want {
			t.Fatalf("malformed case got %q, want %q", bm, want)
		}
	}
	rm3 := readResp(t, br3, "GET")
	_, _ = io.ReadAll(rm3.Body)
	_ = rm3.Body.Close()
	if rm3.StatusCode != StatusBadRequest {
		t.Fatalf("malformed case status = %d, want 400", rm3.StatusCode)
	}

	// 4. Hijack on second pipelined request flushes first response before raw bytes.
	c4, br4 := dial(t, addr)
	_, _ = c4.Write([]byte(
		"GET /ok/h1 HTTP/1.1\r\nHost: x\r\n\r\n" +
			"GET /hijack HTTP/1.1\r\nHost: x\r\n\r\n"))
	rh := readResp(t, br4, "GET")
	bh, _ := io.ReadAll(rh.Body)
	_ = rh.Body.Close()
	if string(bh) != "ok:h1" {
		t.Fatalf("hijack case r1 = %q", bh)
	}
	line, err := br4.ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "RAW-HIJACK" {
		t.Fatalf("hijack raw = %q err=%v", line, err)
	}
}

// Regression tests for pipeline batching edge cases:
// - C1: writeGated head+piece > window must flush headers to wire before body
// - C2: writeChunk head+piece+chunkFraming > window must not overflow MaxOutboundBuffered
// - C3: Hijack() on non-last batched request preserves trailing bytes
// - H2: ResponseController.SetWriteDeadline mid-batch flushes prior responses and applies before clear
// - H3: Short Content-Length write on req 1 still delivers completed req 0
// - M2: TotalRequests / TotalResponses reflect exact executed requests on early close and panic
func TestPipelineBatchEdgeCases(t *testing.T) {
	// C1 + C2: tight MaxOutboundBuffered = 8192 (window=8192, writePiece=4096).
	t.Run("TightWindowWriteGatedAndChunked", func(t *testing.T) {
		partA := bytes.Repeat([]byte("A"), 4000)
		partB := bytes.Repeat([]byte("B"), 4192)
		mux := NewServeMux()
		mux.HandleFunc("GET /ok", func(w ResponseWriter, r *Request) {
			w.Header().Set("Content-Length", "2")
			_, _ = w.WriteString("ok")
		})
		mux.HandleFunc("GET /cl", func(w ResponseWriter, r *Request) {
			w.Header().Set("Content-Length", "8192")
			if _, err := w.Write(partA); err != nil {
				t.Errorf("cl partA: %v", err)
				return
			}
			if _, err := w.Write(partB); err != nil {
				t.Errorf("cl partB: %v", err)
			}
		})
		mux.HandleFunc("GET /chunk", func(w ResponseWriter, r *Request) {
			w.Header().Set("Transfer-Encoding", "chunked")
			if _, err := w.Write(partA); err != nil {
				t.Errorf("chunk partA: %v", err)
				return
			}
			if _, err := w.Write(partB); err != nil {
				t.Errorf("chunk partB: %v", err)
			}
		})
		_, addr := startServerOf(t, mux, Options{MaxOutboundBuffered: 8192})

		// C1: pipelined /ok + /cl (head+partA coalesced ~4150B, then partB 4096B -> 4150+4096 > 8192)
		c1, br1 := dial(t, addr)
		_, _ = c1.Write([]byte(
			"GET /ok HTTP/1.1\r\nHost: x\r\n\r\n" +
				"GET /cl HTTP/1.1\r\nHost: x\r\n\r\n"))
		r0 := readResp(t, br1, "GET")
		b0, _ := io.ReadAll(r0.Body)
		_ = r0.Body.Close()
		if string(b0) != "ok" {
			t.Fatalf("C1 req0 = %q, want ok", b0)
		}
		r1 := readResp(t, br1, "GET")
		b1, err := io.ReadAll(r1.Body)
		_ = r1.Body.Close()
		if err != nil || len(b1) != 8192 || !bytes.Equal(b1[:4000], partA) || !bytes.Equal(b1[4000:], partB) {
			t.Fatalf("C1 req1 len=%d err=%v", len(b1), err)
		}

		// C2: pipelined /ok + /chunk (head+partA coalesced, then partB overflows window without flushHeadWire)
		c2, br2 := dial(t, addr)
		_, _ = c2.Write([]byte(
			"GET /ok HTTP/1.1\r\nHost: x\r\n\r\n" +
				"GET /chunk HTTP/1.1\r\nHost: x\r\n\r\n"))
		rc0 := readResp(t, br2, "GET")
		bc0, _ := io.ReadAll(rc0.Body)
		_ = rc0.Body.Close()
		if string(bc0) != "ok" {
			t.Fatalf("C2 req0 = %q, want ok", bc0)
		}
		rc1 := readResp(t, br2, "GET")
		bc1, err := io.ReadAll(rc1.Body)
		_ = rc1.Body.Close()
		if err != nil || len(bc1) != 8192 || !bytes.Equal(bc1[:4000], partA) || !bytes.Equal(bc1[4000:], partB) {
			t.Fatalf("C2 req1 len=%d err=%v", len(bc1), err)
		}
	})

	// C3: Hijack() on request 0 of 2 pipelined requests preserves trailing request bytes.
	t.Run("MidBatchHijackPreservesTrailing", func(t *testing.T) {
		gotTrailing := make(chan string, 1)
		mux := NewServeMux()
		mux.HandleFunc("GET /hijack", func(w ResponseWriter, r *Request) {
			conn, err := w.Hijack()
			if err != nil {
				gotTrailing <- "ERR:" + err.Error()
				return
			}
			buf := make([]byte, 128)
			n, _ := conn.Read(buf)
			gotTrailing <- string(buf[:n])
			_, _ = conn.Write([]byte("HIJACKED\n"))
			_ = conn.Close()
		})
		_, addr := startServerOf(t, mux, Options{})
		c, br := dial(t, addr)
		second := "GET /after HTTP/1.1\r\nHost: x\r\n\r\n"
		_, _ = c.Write([]byte("GET /hijack HTTP/1.1\r\nHost: x\r\n\r\n" + second))
		line, err := br.ReadString('\n')
		if err != nil || strings.TrimSpace(line) != "HIJACKED" {
			t.Fatalf("hijack reply = %q err=%v", line, err)
		}
		select {
		case tr := <-gotTrailing:
			if tr != second {
				t.Fatalf("mid-batch hijack trailing = %q, want %q", tr, second)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for hijacked trailing bytes")
		}
	})

	// H2: ResponseController.SetWriteDeadline mid-batch flushes req 0 before applying custom deadline on req 1.
	t.Run("MidBatchCustomWriteDeadline", func(t *testing.T) {
		mux := NewServeMux()
		mux.HandleFunc("GET /ok", func(w ResponseWriter, r *Request) {
			_, _ = w.WriteString("first")
		})
		mux.HandleFunc("GET /dl", AdaptHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rc := http.NewResponseController(w)
			_ = rc.SetWriteDeadline(time.Now().Add(time.Second))
			_, _ = w.Write([]byte("second"))
		})).ServeHTTP)
		_, addr := startServerOf(t, mux, Options{})
		c, br := dial(t, addr)
		_, _ = c.Write([]byte(
			"GET /ok HTTP/1.1\r\nHost: x\r\n\r\n" +
				"GET /dl HTTP/1.1\r\nHost: x\r\n\r\n" +
				"GET /ok HTTP/1.1\r\nHost: x\r\n\r\n"))
		for i, want := range []string{"first", "second", "first"} {
			rp := readResp(t, br, "GET")
			bp, err := io.ReadAll(rp.Body)
			_ = rp.Body.Close()
			if err != nil || string(bp) != want {
				t.Fatalf("H2 req %d = %q err=%v, want %q", i, bp, err, want)
			}
		}
	})

	// H3 + M2: Short Content-Length on req 1 still delivers completed req 0,
	// and TotalRequests/TotalResponses count only executed requests (not skipped req 2).
	t.Run("ShortCLPreservesPriorAndAccurateStats", func(t *testing.T) {
		mux := NewServeMux()
		mux.HandleFunc("GET /ok", func(w ResponseWriter, r *Request) {
			_, _ = w.WriteString("good")
		})
		mux.HandleFunc("GET /short", func(w ResponseWriter, r *Request) {
			w.Header().Set("Content-Length", "100")
			_, _ = w.WriteString("abc")
		})
		srv, addr := startServerOf(t, mux, Options{})
		c, br := dial(t, addr)
		_, _ = c.Write([]byte(
			"GET /ok HTTP/1.1\r\nHost: x\r\n\r\n" +
				"GET /short HTTP/1.1\r\nHost: x\r\n\r\n" +
				"GET /ok HTTP/1.1\r\nHost: x\r\n\r\n"))
		r0 := readResp(t, br, "GET")
		b0, err := io.ReadAll(r0.Body)
		_ = r0.Body.Close()
		if err != nil || string(b0) != "good" {
			t.Fatalf("H3 req0 = %q err=%v, want good", b0, err)
		}
		// Req 1 was truncated; wait for connection teardown.
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, _ = io.Copy(io.Discard, br)
		deadline := time.Now().Add(2 * time.Second)
		for srv.Stats().ActiveConns > 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		st := srv.Stats()
		if st.TotalRequests != 2 || st.TotalResponses != 2 {
			t.Fatalf("M2 stats: reqs=%d resps=%d, want 2/2 (req 2 was never executed)", st.TotalRequests, st.TotalResponses)
		}
	})
}

type shortWriter struct {
	limit int
	buf   bytes.Buffer
}

func (s *shortWriter) Write(p []byte) (int, error) {
	if len(p) > s.limit {
		s.buf.Write(p[:s.limit])
		return s.limit, nil
	}
	s.buf.Write(p)
	return len(p), nil
}

type hijackContractDriver struct {
	hijacked uio.Conn
	done     chan error
	once     atomic.Bool
}

func (d *hijackContractDriver) OnOpen(uio.Conn) {}
func (d *hijackContractDriver) OnRead(uio.Conn) error {
	if !d.once.CompareAndSwap(false, true) {
		return nil
	}
	conn := d.hijacked
	defer conn.Close()
	// StateReadEnded must be masked while prefix bytes remain unread.
	if conn.State()&uio.StateReadEnded != 0 {
		d.done <- fmt.Errorf("StateReadEnded set while prefix still buffered")
		return nil
	}
	if err := conn.ReserveInbound(10); err != nil {
		d.done <- fmt.Errorf("ReserveInbound: %w", err)
		return nil
	}
	// Short WriteTo must return io.ErrShortWrite and preserve remaining prefix bytes.
	sw := &shortWriter{limit: 4}
	n, err := conn.WriteTo(sw)
	if n != 4 || err != io.ErrShortWrite || sw.buf.String() != "GET " {
		d.done <- fmt.Errorf("short WriteTo = (%d, %v, %q), want (4, ErrShortWrite, \"GET \")", n, err, sw.buf.String())
		return nil
	}
	if got := string(conn.PeekChunk()[:6]); got != "/next " {
		d.done <- fmt.Errorf("remaining prefix after short WriteTo = %q, want \"/next \"", got)
		return nil
	}
	// Discard(-1) must drain all buffered prefix bytes and underlying inbound.
	if disc, derr := conn.Discard(-1); derr != nil || disc < 10 {
		d.done <- fmt.Errorf("Discard(-1) = (%d, %v)", disc, derr)
		return nil
	}
	if rem := conn.InboundBuffered(); rem != 0 {
		d.done <- fmt.Errorf("InboundBuffered after Discard(-1) = %d, want 0", rem)
		return nil
	}
	d.done <- nil
	return nil
}
func (d *hijackContractDriver) OnClose(uio.Conn, error) {}
func (d *hijackContractDriver) OnTimer(uio.Conn) error  { return nil }

func TestPipelineMidBatchHijackPrefixConnContract(t *testing.T) {
	done := make(chan error, 1)
	mux := NewServeMux()
	mux.HandleFunc("GET /h", func(w ResponseWriter, r *Request) {
		conn, err := w.Hijack()
		if err != nil {
			done <- fmt.Errorf("Hijack: %w", err)
			return
		}
		drv := &hijackContractDriver{hijacked: conn, done: done}
		conn.SetUserdata(drv)
		_ = conn.Wake()
	})
	_, addr := startServerOf(t, mux, Options{AllowHalfOpen: true})
	c, _ := dial(t, addr)
	_, _ = c.Write([]byte("GET /h HTTP/1.1\r\nHost: x\r\n\r\nGET /next HTTP/1.1\r\nHost: x\r\n\r\n"))
	if tc, ok := c.(interface{ CloseWrite() error }); ok {
		_ = tc.CloseWrite()
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for mid-batch hijack contract test")
	}
}
