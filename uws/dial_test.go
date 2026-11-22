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

package uws

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"io"
	"net"
	"net/url"
	"sync"
	"testing"
	"time"
)

type closeWatcher struct {
	open   chan struct{}
	closed chan CloseEvent
}

func newCloseWatcher() *closeWatcher {
	return &closeWatcher{open: make(chan struct{}, 1), closed: make(chan CloseEvent, 1)}
}

func (h *closeWatcher) OnOpen(*Conn) {
	select {
	case h.open <- struct{}{}:
	default:
	}
}

func (h *closeWatcher) OnMessage(*Conn, Message) {
}

func (h *closeWatcher) OnClose(_ *Conn, event CloseEvent) {
	select {
	case h.closed <- event:
	default:
	}
}

func testAcceptKey(key string) string {
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	return base64.StdEncoding.EncodeToString(sum[:])
}

type closeCountingHandler struct {
	mu     sync.Mutex
	closed map[*int]int
}

func (*closeCountingHandler) OnOpen(*Conn) {
}

func (*closeCountingHandler) OnMessage(*Conn, Message) {
}

func (h *closeCountingHandler) OnClose(c *Conn, _ CloseEvent) {
	h.mu.Lock()
	h.closed[c.Userdata().(*int)]++
	h.mu.Unlock()
}

func TestDialRacingDialerCloseReportsEveryConnectionClosed(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _ = io.Copy(io.Discard, c)
				_ = c.Close()
			}()
		}
	}()
	addr := "ws://" + ln.Addr().String() + "/"
	rounds := 100
	if testing.Short() {
		rounds = 20
	}
	for round := range rounds {
		handler := &closeCountingHandler{closed: map[*int]int{}}
		dialer := NewDialer(Options{Handler: handler})
		var mu sync.Mutex
		var dialed, refused []*int
		dial := func() {
			token := new(int)
			err := dialer.Dial(context.Background(), addr, token)
			mu.Lock()
			if err == nil {
				dialed = append(dialed, token)
			} else {
				refused = append(refused, token)
			}
			mu.Unlock()
		}
		dial()
		if len(dialed) != 1 {
			t.Fatal("the first Dial failed")
		}
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				dial()
			}()
		}
		time.Sleep(time.Duration(round%7) * 50 * time.Microsecond)
		_ = dialer.Close(nil)
		wg.Wait()
		for deadline := time.Now().Add(testIOTimeout()); ; time.Sleep(time.Millisecond) {
			handler.mu.Lock()
			missing, twice, stray := 0, 0, 0
			for _, token := range dialed {
				switch handler.closed[token] {
				case 0:
					missing++
				case 1:
				default:
					twice++
				}
			}
			for _, token := range refused {
				stray += handler.closed[token]
			}
			handler.mu.Unlock()
			if twice > 0 || stray > 0 {
				t.Fatalf("round %d: %d connections got OnClose more than once, %d failed dials got one", round, twice, stray)
			}
			if missing == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("round %d: %d of %d dialed connections never got OnClose", round, missing, len(dialed))
			}
		}
	}
}

func TestDialHostDefaultsThePort(t *testing.T) {
	for _, tc := range []struct{ url, host string }{{"ws://example.test/chat", "example.test:80"}, {"wss://example.test/chat", "example.test:443"}, {"ws://example.test:8080/chat", "example.test:8080"}, {"wss://[::1]/chat", "[::1]:443"}, {"ws://[::1]:9/chat", "[::1]:9"}} {
		target, err := url.Parse(tc.url)
		if err != nil {
			t.Fatal(err)
		}
		if got := dialHost(target); got != tc.host {
			t.Fatalf("dialHost(%s) = %q, want %q", tc.url, got, tc.host)
		}
	}
}
