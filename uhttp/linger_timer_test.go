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

package uhttp_test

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

	"github.com/urpc/uio/uhttp"
)

// TestOversizeHeadLingerTimerClosesConnection reproduces C3:
// When accumulateHead rejects an oversized request head (> MaxHeaderBytes but
// < maxErrorLingerBytes) with 431 and enters lingering (arming the 2s linger
// timer), onReadLoop must NOT call scheduleWake() afterward — scheduleWake()
// sees hc.lingering==true (due==0) and cancels the just-armed linger timer,
// permanently leaking the connection (and hanging Shutdown on pipelined heads).
func TestOversizeHeadLingerTimerClosesConnection(t *testing.T) {
	srv := uhttp.NewServer(uhttp.Options{
		Handler: uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
			_, _ = w.WriteString("ok")
		}),
		MaxHeaderBytes: 8 << 10, // 8 KiB head cap; 16 KiB head triggers accumulateHead -> 431 -> linger
		IdleTimeout:    30 * time.Second,
		HeaderTimeout:  30 * time.Second,
	})
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve() }()
	t.Cleanup(func() {
		_ = srv.Close()
		<-serveDone
	})

	var addr string
	dl := time.Now().Add(5 * time.Second)
	for {
		ln, err := srv.Listen("127.0.0.1:0")
		if err == nil {
			addr = ln.Addr().String()
			break
		}
		if time.Now().After(dl) {
			t.Fatalf("Listen: %v", err)
		}
		time.Sleep(time.Millisecond)
	}

	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(6 * time.Second))
	br := bufio.NewReader(c)

	// Send >8 KiB header (split across >4 KiB so it enters accumulateHead) and
	// intentionally keep the TCP connection open without sending FIN.
	bigHead := "GET / HTTP/1.1\r\nHost: x\r\nX-Big: " + strings.Repeat("A", 12<<10) + "\r\n\r\n"
	if _, err := io.WriteString(c, bigHead); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("GET", "http://x/", nil)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		t.Fatalf("ReadResponse: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != uhttp.StatusHeaderTooLarge {
		t.Fatalf("status = %d, want 431", resp.StatusCode)
	}

	// The 2s linger timer must close the connection well within 4s even though
	// the peer never sends FIN.
	waitDeadline := time.Now().Add(4 * time.Second)
	for srv.Stats().ActiveConns > 0 {
		if time.Now().After(waitDeadline) {
			t.Fatalf("ActiveConns = %d after 4s; oversize-head linger timer was cancelled (C3)", srv.Stats().ActiveConns)
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Verify Shutdown finishes immediately once lingering settles.
	sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	_ = fmt.Sprintf("") // keep fmt available if needed
}
