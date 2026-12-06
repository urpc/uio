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
	"net/http"
	"testing"
	"time"
)

func BenchmarkParseHeadGet(b *testing.B) {
	head := []byte("GET /path?q=1 HTTP/1.1\r\nHost: example.com\r\nUser-Agent: bench\r\nAccept: */*\r\n\r\n")
	lim := defaultLimits()
	var req Request
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req.Header.reset()
		if err := parseHead(head, &req, lim); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParseHeadPost(b *testing.B) {
	head := []byte("POST /upload HTTP/1.1\r\nHost: example.com\r\nContent-Length: 1024\r\nContent-Type: application/octet-stream\r\n\r\n")
	lim := defaultLimits()
	var req Request
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req.Header.reset()
		if err := parseHead(head, &req, lim); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkHeaderSetGet(b *testing.B) {
	var h Header
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		h.reset()
		h.Set("Content-Type", "application/json")
		h.Set("Content-Length", "1234")
		h.Set("X-Request-Id", "abc-def-123")
		_ = h.Get("Content-Type")
		_ = h.Get("X-Request-Id")
	}
}

func BenchmarkResponseSerialize(b *testing.B) {
	w := &responseWriter{req: &Request{ProtoMinor: 1}}
	w.buf = make([]byte, 0, 512)
	w.header.Set("Content-Type", "application/json")
	w.header.Set("Content-Length", "1234")
	w.status = 200
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w.buf = w.buf[:0]
		w.serializeHead(false, false, false, false, false)
	}
}

func benchServer(b *testing.B, h Handler, opts Options) string {
	b.Helper()
	opts.Handler = h
	srv := NewServer(opts)
	go srv.Serve()
	b.Cleanup(func() { _ = srv.Close(); _ = srv.Wait() })
	var addr string
	deadline := time.Now().Add(5 * time.Second)
	for {
		ln, err := srv.Listen("tcp://127.0.0.1:0")
		if err == nil {
			addr = ln.Addr().String()
			break
		}
		if time.Now().After(deadline) {
			b.Fatal("listen failed:", err)
		}
		time.Sleep(time.Millisecond)
	}
	return addr
}

// End-to-end keep-alive GET (small content-length body).
func BenchmarkHTTPGet(b *testing.B) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Content-Length", "5")
		w.WriteString("hello")
	})
	addr := benchServer(b, h, Options{})
	c, err := net.Dial("tcp", addr)
	if err != nil {
		b.Fatal(err)
	}
	defer c.Close()
	br := bufio.NewReader(c)
	req, _ := http.NewRequest("GET", "http://x/", nil)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		resp, err := http.ReadResponse(br, req)
		if err != nil {
			b.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
}

// End-to-end keep-alive GET with a chunked response body.
func BenchmarkHTTPChunked(b *testing.B) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.WriteString("chunked-payload")
	})
	addr := benchServer(b, h, Options{})
	c, err := net.Dial("tcp", addr)
	if err != nil {
		b.Fatal(err)
	}
	defer c.Close()
	br := bufio.NewReader(c)
	req, _ := http.NewRequest("GET", "http://x/", nil)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		resp, err := http.ReadResponse(br, req)
		if err != nil {
			b.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
}

// End-to-end parallel pipelined keep-alive GET across many connections, using a
// minimal raw client so server-side counter/observer contention dominates.
func BenchmarkHTTPGetParallel(b *testing.B) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("Content-Length", "5")
		w.WriteString("hello")
	})
	addr := benchServer(b, h, Options{})
	const batch = 16
	oneReq := []byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	batchReq := make([]byte, 0, len(oneReq)*batch)
	for range batch {
		batchReq = append(batchReq, oneReq...)
	}
	// Probe one response length so the parallel loop reads raw bytes without
	// client-side net/http allocation overhead.
	probe, err := net.Dial("tcp", addr)
	if err != nil {
		b.Fatal(err)
	}
	if _, err := probe.Write(oneReq); err != nil {
		b.Fatal(err)
	}
	tmp := make([]byte, 256)
	respLen, err := probe.Read(tmp)
	_ = probe.Close()
	if err != nil || respLen <= 0 {
		b.Fatalf("probe read: %d, %v", respLen, err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			b.Error(err)
			return
		}
		defer c.Close()
		buf := make([]byte, respLen*batch)
		for pb.Next() {
			if _, err := c.Write(batchReq); err != nil {
				b.Error(err)
				return
			}
			if _, err := io.ReadFull(c, buf); err != nil {
				b.Error(err)
				return
			}
		}
	})
}
