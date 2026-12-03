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
	"strings"
	"testing"
	"time"
)

// deferServer serves every request through a deferred response completed by a
// timer, like a delay route: the turn ends at Defer, and the timer goroutine
// writes and resumes.
func deferServer(t *testing.T, body string) string {
	t.Helper()
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		resume := w.Defer()
		if resume == nil {
			w.WriteHeader(StatusInternalError)
			return
		}
		time.AfterFunc(30*time.Millisecond, func() {
			w.Header().Set("Content-Length", fmt.Sprint(len(body)))
			_, _ = w.WriteString(body)
			resume()
		})
	})
	return startServer(t, h, Options{})
}

func TestDeferredResponseKeepAlive(t *testing.T) {
	srv, addr := startServerOf(t, HandlerFunc(func(w ResponseWriter, r *Request) {
		resume := w.Defer()
		if resume == nil {
			w.WriteHeader(StatusInternalError)
			return
		}
		time.AfterFunc(20*time.Millisecond, func() {
			w.Header().Set("Content-Length", "5")
			_, _ = w.WriteString("later")
			resume()
		})
	}), Options{})
	c, br := dial(t, addr)
	defer c.Close()
	for i := 0; i < 3; i++ {
		fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		resp := readResp(t, br, "GET")
		b, _ := io.ReadAll(resp.Body)
		if string(b) != "later" {
			t.Fatalf("request %d body = %q", i, b)
		}
		if resp.Header.Get("Content-Length") != "5" {
			t.Fatalf("content length = %q", resp.Header.Get("Content-Length"))
		}
	}
	deadline := time.Now().Add(time.Second)
	for srv.Stats().TotalResponses < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := srv.Stats().TotalResponses; got != 3 {
		t.Fatalf("deferred TotalResponses = %d, want 3", got)
	}
}

func TestDeferredResponsePipelinedOrder(t *testing.T) {
	addr := deferServer(t, "p")
	c, br := dial(t, addr)
	defer c.Close()
	// Two requests in one write: the second parses only after the parked
	// first finalizes, so the responses stay in order.
	fmt.Fprintf(c, "GET /a HTTP/1.1\r\nHost: x\r\n\r\nGET /b HTTP/1.1\r\nHost: x\r\n\r\n")
	for _, want := range []string{"/a", "/b"} {
		resp := readResp(t, br, "GET")
		b, _ := io.ReadAll(resp.Body)
		if string(b) != "p" {
			t.Fatalf("%s body = %q", want, b)
		}
	}
}

func TestDeferredResponseCloseWhileParked(t *testing.T) {
	addr := deferServer(t, "x")
	c, _ := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	// Hang up before the 30ms completion: the resume must be harmless.
	c.Close()
	time.Sleep(80 * time.Millisecond)
	// The server keeps serving new connections.
	c2, br := dial(t, addr)
	defer c2.Close()
	fmt.Fprintf(c2, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := readResp(t, br, "GET")
	b, _ := io.ReadAll(resp.Body)
	if string(b) != "x" {
		t.Fatalf("body after peer hangup = %q", b)
	}
}

func TestDeferRefused(t *testing.T) {
	cases := []struct {
		name string
		h    Handler
	}{
		{"after write", HandlerFunc(func(w ResponseWriter, r *Request) {
			w.WriteString("x")
			if w.Defer() != nil {
				t.Error("Defer after a write returned non-nil")
			}
		})},
		{"chunked request", HandlerFunc(func(w ResponseWriter, r *Request) {
			if r.Chunked {
				if w.Defer() != nil {
					t.Error("Defer on chunked returned non-nil")
				}
				return
			}
			w.WriteHeader(StatusBadRequest)
		})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			addr := startServer(t, tc.h, Options{})
			c, br := dial(t, addr)
			defer c.Close()
			if tc.name == "chunked request" {
				fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n")
			} else {
				fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
			}
			readResp(t, br, "GET")
		})
	}
}

// TestDeferredDelayServesConcurrent schedules overlapping deferred delays and
// checks the wall time: parked requests hold no turn, so many at once cost
// only their timers.
func TestDeferredDelayServesConcurrent(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		resume := w.Defer()
		if resume == nil {
			w.WriteHeader(StatusInternalError)
			return
		}
		time.AfterFunc(50*time.Millisecond, func() {
			w.Header().Set("Content-Length", "2")
			_, _ = w.WriteString("ok")
			resume()
		})
	})
	addr := startServer(t, h, Options{})
	conns := make([]net.Conn, 24)
	readers := make([]*bufio.Reader, len(conns))
	for i := range conns {
		c, br := dial(t, addr)
		conns[i], readers[i] = c, br
		fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	}
	start := time.Now()
	for i, br := range readers {
		resp := readResp(t, br, "GET")
		b, _ := io.ReadAll(resp.Body)
		if !strings.Contains(string(b), "ok") {
			t.Fatalf("conn %d body = %q", i, b)
		}
	}
	if wall := time.Since(start); wall > 2*time.Second {
		t.Fatalf("24 overlapping deferred responses took %v", wall)
	}
	for _, c := range conns {
		c.Close()
	}
}
