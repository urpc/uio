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
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func newBufio(c net.Conn) *bufio.Reader { return bufio.NewReader(c) }

func TestHTTPHandlerGet(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/hello", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Path", r.URL.Path)
		fmt.Fprintf(w, "hi %s", r.URL.Query().Get("name"))
	})
	addr := startServer(t, AdaptHandler(mux), Options{})
	resp, err := http.Get("http://" + addr + "/hello?name=bob")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "hi bob" || resp.Header.Get("X-Path") != "/hello" {
		t.Fatalf("body=%q path=%q", body, resp.Header.Get("X-Path"))
	}
}

func TestHTTPHandlerPostBody(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
		w.Write(body)
	})
	addr := startServer(t, AdaptHandler(h), Options{})
	resp, err := http.Post("http://"+addr+"/", "text/plain", strings.NewReader("payload-123"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "payload-123" {
		t.Fatalf("echo = %q", body)
	}
}

func TestHTTPHandlerChunked(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Write(body)
	})
	addr := startServer(t, AdaptHandler(h), Options{})
	// Send a chunked request via raw TCP.
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
	fmt.Fprintf(c, "4\r\nwiki\r\n5\r\npedia\r\n0\r\n\r\n")
	br := newBufio(c)
	req, _ := http.NewRequest("POST", "http://x/", nil)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "wikipedia" {
		t.Fatalf("chunked echo = %q", body)
	}
}

func TestShutdownGraceful(t *testing.T) {
	release := make(chan struct{})
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		<-release // hold the response until released
		w.Write([]byte("done"))
	})
	srv := NewServer(Options{Handler: h})
	go srv.Serve()
	defer srv.Close()
	var addr string
	deadline := time.Now().Add(5 * time.Second)
	for {
		ln, err := srv.Listen("tcp://127.0.0.1:0")
		if err == nil {
			addr = ln.Addr().String()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	// Start an in-flight request.
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	// Wait for the handler to be in flight.
	time.Sleep(50 * time.Millisecond)
	// Shutdown should wait for the in-flight request.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- srv.Shutdown(ctx) }()
	select {
	case <-shutdownDone:
		t.Fatal("Shutdown returned before the in-flight request finished")
	case <-time.After(100 * time.Millisecond):
	}
	close(release) // let the handler finish
	select {
	case err := <-shutdownDone:
		if err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Shutdown did not return after the request finished")
	}
	// The in-flight response should have been delivered.
	br := newBufio(c)
	req, _ := http.NewRequest("GET", "http://x/", nil)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		t.Fatalf("read in-flight response: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "done" {
		t.Fatalf("in-flight body = %q", body)
	}
}

// net/http handler Flush and absolute-form request URI.
func TestHTTPHandlerFlushAndAbsoluteURI(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Host", r.URL.Host)
		w.Header().Set("X-Scheme", r.URL.Scheme)
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		fmt.Fprintf(w, "path=%s", r.URL.Path)
	})
	addr := startServer(t, AdaptHandler(h), Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET http://example.com/abs HTTP/1.1\r\nHost: example.com\r\n\r\n")
	resp := readResp(t, br, "GET")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "path=/abs" || resp.Header.Get("X-Host") != "example.com" || resp.Header.Get("X-Scheme") != "http" {
		t.Fatalf("body=%q host=%q scheme=%q", body, resp.Header.Get("X-Host"), resp.Header.Get("X-Scheme"))
	}
}

// net/http handler double WriteHeader is ignored.
func TestHTTPHandlerDoubleWriteHeader(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(201)
		w.WriteHeader(500)
		w.Write([]byte("ok"))
	})
	addr := startServer(t, AdaptHandler(h), Options{})
	resp, err := http.Get("http://" + addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 201 || string(body) != "ok" {
		t.Fatalf("status=%d body=%q", resp.StatusCode, body)
	}
}

// net/http handler Flush before WriteHeader auto-sends 200.
func TestHTTPHandlerFlushFirst(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		w.Write([]byte("flushed"))
	})
	addr := startServer(t, AdaptHandler(h), Options{})
	resp, err := http.Get("http://" + addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != "flushed" {
		t.Fatalf("status=%d body=%q", resp.StatusCode, body)
	}
}

// absolute-form request without a Host header (HTTP/1.0, where Host is
// optional): URL.Host fills Request.Host.
func TestHTTPHandlerAbsoluteNoHost(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "host=%s", r.Host)
	})
	addr := startServer(t, AdaptHandler(h), Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET http://nohost.example/p HTTP/1.0\r\n\r\n")
	resp := readResp(t, br, "GET")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "host=nohost.example" {
		t.Fatalf("body = %q", body)
	}
}

// A net/http handler's interim 103 Early Hints does not poison the final 200.
func TestAdapterInterim1xx(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", "</s.css>; rel=preload")
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Del("Link")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "final")
	})
	addr := startServer(t, AdaptHandler(h), Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	interim := readResp(t, br, "GET")
	if interim.StatusCode != 103 {
		t.Fatalf("interim status = %d, want 103", interim.StatusCode)
	}
	final := readResp(t, br, "GET")
	body, _ := io.ReadAll(final.Body)
	if final.StatusCode != 200 || string(body) != "final" {
		t.Fatalf("final status=%d body=%q, want 200 final", final.StatusCode, body)
	}
	if final.Header.Get("Link") != "" {
		t.Fatalf("final response leaked the interim Link header")
	}
}

// For absolute-form, the target-URI authority wins over the Host field.
func TestAdapterAbsoluteFormHost(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Got-Host", r.Host)
		fmt.Fprint(w, "ok")
	})
	addr := startServer(t, AdaptHandler(h), Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "GET http://real.example/path HTTP/1.1\r\nHost: evil.example\r\n\r\n")
	resp := readResp(t, br, "GET")
	io.ReadAll(resp.Body)
	if resp.Header.Get("X-Got-Host") != "real.example" {
		t.Fatalf("Host=%q, want real.example (absolute-form authority wins)", resp.Header.Get("X-Got-Host"))
	}
}
