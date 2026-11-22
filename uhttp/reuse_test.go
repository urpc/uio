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
	"fmt"
	"io"
	"net"
	"strconv"
	"testing"
	"time"
)

// startStatsServer is startServer that also returns the server, for tests
// that wait on its connection count.
func startStatsServer(t *testing.T, h Handler) (*Server, string) {
	t.Helper()
	srv := NewServer(Options{Handler: h})
	go srv.Serve()
	t.Cleanup(func() { _ = srv.Close(); _ = srv.Wait() })
	deadline := time.Now().Add(5 * time.Second)
	for {
		ln, err := srv.Listen("tcp://127.0.0.1:0")
		if err == nil {
			return srv, ln.Addr().String()
		}
		if time.Now().After(deadline) {
			t.Fatalf("listen: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
}

func waitNoConns(t *testing.T, srv *Server) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for srv.Stats().ActiveConns != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("connections still open: %d", srv.Stats().ActiveConns)
		}
		time.Sleep(time.Millisecond)
	}
}

// A closed connection's state serves the next connection: nothing of the old
// request — its headers, its response headers, its peer — may show through.
func TestClosedConnectionStateDoesNotLeakIntoTheNext(t *testing.T) {
	srv, addr := startStatsServer(t, HandlerFunc(func(w ResponseWriter, r *Request) {
		if mark, ok := r.Header.Lookup("X-Mark"); ok {
			w.Header().Set("X-Marked", string(mark))
		}
		_, leaked := w.Header().Lookup("X-Marked")
		_, _ = fmt.Fprintf(w, "%d %v %s", r.Header.Len(), leaked, r.RemoteAddr)
	}))
	for i := range 20 {
		c, br := dial(t, addr)
		if i%2 == 0 {
			fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\nX-Mark: %d\r\nX-Pad: %d\r\n\r\n", i, i)
		} else {
			fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		}
		resp := readResp(t, br, "GET")
		body, _ := io.ReadAll(resp.Body)
		local := c.LocalAddr().String()
		if i%2 == 0 {
			if got := resp.Header.Get("X-Marked"); got != strconv.Itoa(i) {
				t.Fatalf("connection %d: X-Marked = %q", i, got)
			}
			if want := fmt.Sprintf("3 true %s", local); string(body) != want {
				t.Fatalf("connection %d: body %q, want %q", i, body, want)
			}
		} else {
			if got := resp.Header.Get("X-Marked"); got != "" {
				t.Fatalf("connection %d: a closed connection's header leaked: X-Marked = %q", i, got)
			}
			if want := fmt.Sprintf("1 false %s", local); string(body) != want {
				t.Fatalf("connection %d: body %q, want %q", i, body, want)
			}
		}
		_ = c.Close()
		waitNoConns(t, srv)
	}
}

// A Defer resume func outlives its connection: a stale one, called after its
// client left, must not finish a later connection's parked response.
func TestStaleDeferResumeLeavesLaterConnectionsAlone(t *testing.T) {
	type parked struct {
		w      ResponseWriter
		resume func()
	}
	parks := make(chan parked, 1)
	srv, addr := startStatsServer(t, HandlerFunc(func(w ResponseWriter, r *Request) {
		if resume := w.Defer(); resume != nil {
			parks <- parked{w, resume}
			return
		}
		_, _ = w.WriteString("unparked")
	}))
	park := func() (net.Conn, *bufio.Reader, parked) {
		c, br := dial(t, addr)
		fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		select {
		case p := <-parks:
			return c, br, p
		case <-time.After(5 * time.Second):
			t.Fatal("the request was never parked")
		}
		return nil, nil, parked{}
	}
	for round := range 10 {
		stale, _, ps := park()
		_ = stale.Close()
		waitNoConns(t, srv)
		c, br, p := park()
		ps.resume()
		_ = c.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
		if _, err := br.Peek(1); err == nil {
			t.Fatalf("round %d: a stale resume finished another connection's response", round)
		}
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _ = p.w.WriteString("late")
		p.resume()
		resp := readResp(t, br, "GET")
		body, _ := io.ReadAll(resp.Body)
		if string(body) != "late" {
			t.Fatalf("round %d: body %q", round, body)
		}
		_ = c.Close()
		waitNoConns(t, srv)
	}
}

func TestAvailableBufferFormatsTheBody(t *testing.T) {
	addr := startServer(t, HandlerFunc(func(w ResponseWriter, r *Request) {
		_, _ = w.Write(strconv.AppendInt(w.AvailableBuffer(), 1234567890, 10))
	}), Options{})
	c, br := dial(t, addr)
	for range 3 {
		fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		resp := readResp(t, br, "GET")
		body, _ := io.ReadAll(resp.Body)
		if string(body) != "1234567890" {
			t.Fatalf("body %q", body)
		}
	}
}

// The hijacked connection's state stays with its new driver: closing the
// server's other connections around it must not hand it to anyone else.
func TestHijackedConnectionKeepsItsState(t *testing.T) {
	srv, addr := startStatsServer(t, HandlerFunc(func(w ResponseWriter, r *Request) {
		if string(r.URI.Path) == "/hijack" {
			conn, err := w.Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			_, _ = conn.Write([]byte("raw"))
			_ = conn.Close()
			return
		}
		_, _ = w.WriteString("ok")
	}))
	c, _ := dial(t, addr)
	fmt.Fprintf(c, "GET /hijack HTTP/1.1\r\nHost: x\r\n\r\n")
	buf := make([]byte, 3)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "raw" {
		t.Fatalf("hijacked read %q: %v", buf, err)
	}
	waitNoConns(t, srv)
	for i := range 5 {
		c, br := dial(t, addr)
		fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		resp := readResp(t, br, "GET")
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 || string(body) != "ok" {
			t.Fatalf("connection %d: status %d body %q", i, resp.StatusCode, body)
		}
		_ = c.Close()
		waitNoConns(t, srv)
	}
}
