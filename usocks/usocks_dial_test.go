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

package usocks

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

// A front proxy dials its target through an upstream SOCKS5 proxy (a two-level
// chain): client -> front -> upstream -> target, and the echo returns.
func TestProxyChain(t *testing.T) {
	target := startEcho(t)
	upstream := startSocks(t) // direct-dial upstream proxy
	front := startSocksOpts(t, Options{
		Dial: func(ctx context.Context, target string) (net.Conn, error) {
			return DialSOCKS5(ctx, upstream, target, nil)
		},
	})
	host, port := splitAddr(t, target)
	c := socksConnect(t, front, host, port, AtypIPv4)
	msg := []byte("through two chained proxies")
	if _, err := c.Write(msg); err != nil {
		t.Fatal(err)
	}
	if got := readN(t, c, len(msg)); !bytes.Equal(got, msg) {
		t.Fatalf("echo = %q, want %q", got, msg)
	}
}

// The chain works when the upstream proxy requires username/password auth.
func TestProxyChainAuth(t *testing.T) {
	target := startEcho(t)
	upstream := startSocksOpts(t, Options{Authenticator: &fakeAuth{}})
	front := startSocksOpts(t, Options{
		Dial: func(ctx context.Context, target string) (net.Conn, error) {
			return DialSOCKS5(ctx, upstream, target, &SOCKS5Auth{Username: "u", Password: "p"})
		},
	})
	host, port := splitAddr(t, target)
	c := socksConnect(t, front, host, port, AtypIPv4)
	msg := []byte("authenticated chain")
	if _, err := c.Write(msg); err != nil {
		t.Fatal(err)
	}
	if got := readN(t, c, len(msg)); !bytes.Equal(got, msg) {
		t.Fatalf("echo = %q, want %q", got, msg)
	}
}

// A larger payload crosses the chain intact (both relay hops).
func TestProxyChainLargeRelay(t *testing.T) {
	target := startEcho(t)
	upstream := startSocks(t)
	front := startSocksOpts(t, Options{
		Dial: func(ctx context.Context, target string) (net.Conn, error) {
			return DialSOCKS5(ctx, upstream, target, nil)
		},
	})
	host, port := splitAddr(t, target)
	c := socksConnect(t, front, host, port, AtypIPv4)
	payload := make([]byte, 256<<10)
	for i := range payload {
		payload[i] = byte(i*7 + i/251)
	}
	go func() {
		for off := 0; off < len(payload); off += 4096 {
			end := off + 4096
			if end > len(payload) {
				end = len(payload)
			}
			if _, err := c.Write(payload[off:end]); err != nil {
				return
			}
		}
	}()
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatalf("read echo: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("chain relay corrupted the payload")
	}
}

// DialSOCKS5 against an upstream that refuses the target reports the failure.
func TestDialSOCKS5UpstreamRefused(t *testing.T) {
	upstream := startSocksOpts(t, Options{Policy: &fakePolicy{err: errors.New("denied")}})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := DialSOCKS5(ctx, upstream, "127.0.0.1:9", nil)
	if err == nil {
		t.Fatal("DialSOCKS5 succeeded though the upstream denied the target")
	}
}

// The chain carries a domain-name target (the client handshake encodes ATYP
// domain, the upstream resolves it).
func TestProxyChainDomainTarget(t *testing.T) {
	target := startEcho(t)
	upstream := startSocks(t)
	front := startSocksOpts(t, Options{
		Dial: func(ctx context.Context, target string) (net.Conn, error) {
			return DialSOCKS5(ctx, upstream, target, nil)
		},
	})
	_, port := splitAddr(t, target)
	c := socksConnect(t, front, "localhost", port, AtypDomain)
	msg := []byte("domain target through the chain")
	if _, err := c.Write(msg); err != nil {
		t.Fatal(err)
	}
	if got := readN(t, c, len(msg)); !bytes.Equal(got, msg) {
		t.Fatalf("echo = %q, want %q", got, msg)
	}
}

// DialSOCKS5 surfaces an upstream authentication failure.
func TestDialSOCKS5AuthFailure(t *testing.T) {
	upstream := startSocksOpts(t, Options{Authenticator: &fakeAuth{err: errors.New("bad credentials")}})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := DialSOCKS5(ctx, upstream, "127.0.0.1:9", &SOCKS5Auth{Username: "u", Password: "wrong"})
	if err == nil {
		t.Fatal("DialSOCKS5 succeeded though upstream auth failed")
	}
}

// laggingDeadlineCtx exposes an earlier Deadline() than its Done()/Err() channel,
// deterministically reproducing the GOMAXPROCS=1 race where netpoll's socket
// deadline fires os.ErrDeadlineExceeded before timerCtx's timer updates ctx.Err().
type laggingDeadlineCtx struct {
	context.Context
	deadline time.Time
	done     chan struct{}
}

func (c *laggingDeadlineCtx) Deadline() (time.Time, bool) { return c.deadline, true }
func (c *laggingDeadlineCtx) Done() <-chan struct{}       { return c.done }
func (c *laggingDeadlineCtx) Err() error                  { return nil }

func startSilentTCPPeer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var held []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range held {
			_ = c.Close()
		}
		mu.Unlock()
	})
	return ln.Addr().String()
}

// DialSOCKS5 consistently reports context.DeadlineExceeded when the upstream
// handshake exceeds ctx's deadline (even when netpoll's socket deadline fires
// before timerCtx flips ctx.Err()), and a chained Server translates that
// timeout into SOCKS5 RepTTLExpired rather than RepGeneralFailure.
func TestDialSOCKS5DeadlineExceededAndChainedTTLExpired(t *testing.T) {
	silentUpstream := startSilentTCPPeer(t)

	// 1. Standard context.WithTimeout expiration during upstream handshake.
	tctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if _, err := DialSOCKS5(tctx, silentUpstream, "127.0.0.1:80", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WithTimeout DialSOCKS5 error = %v, want context.DeadlineExceeded", err)
	}

	// 2. Deterministic netpoll-before-timerCtx race reproduction.
	lagCtx := &laggingDeadlineCtx{
		Context:  context.Background(),
		deadline: time.Now().Add(30 * time.Millisecond),
		done:     make(chan struct{}),
	}
	if _, err := DialSOCKS5(lagCtx, silentUpstream, "127.0.0.1:80", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("laggingDeadlineCtx DialSOCKS5 error = %v, want context.DeadlineExceeded", err)
	}

	// 3. Proxy-chained Server maps upstream DialSOCKS5 timeout to RepTTLExpired.
	front := startSocksOpts(t, Options{
		DialTimeout: 50 * time.Millisecond,
		Dial: func(ctx context.Context, target string) (net.Conn, error) {
			return DialSOCKS5(ctx, silentUpstream, target, nil)
		},
	})
	_, rep := socksRequest(t, front, "127.0.0.1", 80, AtypIPv4, CmdConnect)
	if rep != RepTTLExpired {
		t.Fatalf("chained CONNECT timeout reply = 0x%02x, want RepTTLExpired (0x%02x)", rep, RepTTLExpired)
	}
}
