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
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/uhttp"
	"github.com/urpc/uio/utls"
)

// TestFixedLengthPostAcrossStagingBoundAndMaxInboundBuffered verifies that
// fixed-length POST bodies spanning every boundary around utls StagingBound
// (default 64 KiB and tight 8 KiB), MaxInboundBuffered (32 KiB), and uhttp's
// 256 KiB streamWindow never deadlock in stateBody.
func TestFixedLengthPostAcrossStagingBoundAndMaxInboundBuffered(t *testing.T) {
	tlsCfg := selfSignedTLSConfig(t)
	handler := uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		h := sha256.New()
		n, err := io.Copy(h, r.Body)
		if err != nil {
			w.WriteHeader(uhttp.StatusBadRequest)
			return
		}
		_, _ = fmt.Fprintf(w, "%d:%s", n, hex.EncodeToString(h.Sum(nil)))
	})

	boundarySizes := []int{
		0, 1, 1024,
		8191, 8192, 8193,
		32767, 32768, 32769,
		65535, 65536, 65537,
		98304, 131072, 196608,
		262143, 262144, 262145,
		393216,
	}

	profiles := []struct {
		name               string
		useTLS             bool
		multiLayer         bool
		stagingBound       int
		maxInboundBuffered int
		zeroMaxInbound     bool
	}{
		{name: "utls_default_64k", useTLS: true, stagingBound: 0},
		{name: "utls_tight_8k", useTLS: true, stagingBound: 8 << 10},
		{name: "utls_tight_8k_inbound_16k", useTLS: true, stagingBound: 8 << 10, maxInboundBuffered: 16 << 10},
		{name: "utls_tight_8k_zero_max_inbound", useTLS: true, stagingBound: 8 << 10, zeroMaxInbound: true},
		{name: "multilayer_passthrough_utls_8k_zero_inbound", useTLS: true, multiLayer: true, stagingBound: 8 << 10, zeroMaxInbound: true},
		{name: "plain_tight_max_inbound_32k", useTLS: false, maxInboundBuffered: 32 << 10},
	}

	for _, prof := range profiles {
		t.Run(prof.name, func(t *testing.T) {
			srv := uhttp.NewServer(uhttp.Options{
				Handler:     handler,
				BodyTimeout: 5 * time.Second,
			})
			if prof.zeroMaxInbound {
				srv.Events().MaxInboundBuffered = 0
			} else if prof.maxInboundBuffered > 0 {
				srv.Events().MaxInboundBuffered = prof.maxInboundBuffered
			}
			serveDone := make(chan error, 1)
			go func() { serveDone <- srv.Serve() }()
			t.Cleanup(func() {
				_ = srv.Close()
				<-serveDone
			})

			var lopts []uio.ListenOption
			if prof.useTLS {
				tlsLayer := utls.ServerLayer(utls.LayerOptions{
					TLSConfig:    tlsCfg,
					StagingBound: prof.stagingBound,
				})
				if prof.multiLayer {
					lopts = append(lopts, uio.WithLayers(uio.PassThroughLayer, tlsLayer))
				} else {
					lopts = append(lopts, uio.WithLayers(tlsLayer))
				}
			}
			var addr string
			dl := time.Now().Add(5 * time.Second)
			for {
				ln, err := srv.Listen("127.0.0.1:0", lopts...)
				if err == nil {
					addr = ln.Addr().String()
					break
				}
				if time.Now().After(dl) {
					t.Fatalf("Listen: %v", err)
				}
				time.Sleep(time.Millisecond)
			}

			dialConn := func() net.Conn {
				if prof.useTLS {
					c, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", addr, &tls.Config{InsecureSkipVerify: true})
					if err != nil {
						t.Fatalf("tls.Dial: %v", err)
					}
					return c
				}
				c, err := net.DialTimeout("tcp", addr, 2*time.Second)
				if err != nil {
					t.Fatalf("net.Dial: %v", err)
				}
				return c
			}

			// 1. Sweep all boundary sizes sequentially on one keep-alive connection.
			c := dialConn()
			t.Cleanup(func() { _ = c.Close() })
			br := bufio.NewReader(c)

			for _, sz := range boundarySizes {
				payload := bytes.Repeat([]byte{byte(sz%251 + 1)}, sz)
				sum := sha256.Sum256(payload)
				want := fmt.Sprintf("%d:%s", sz, hex.EncodeToString(sum[:]))

				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				if _, err := fmt.Fprintf(c, "POST /hash HTTP/1.1\r\nHost: localhost\r\nContent-Length: %d\r\n\r\n", sz); err != nil {
					t.Fatalf("sz=%d write head: %v", sz, err)
				}
				if sz > 0 {
					if _, err := c.Write(payload); err != nil {
						t.Fatalf("sz=%d write body: %v", sz, err)
					}
				}
				resp := readResp(t, br, "POST")
				got, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Fatalf("sz=%d read body: %v", sz, err)
				}
				if resp.StatusCode != 200 || string(got) != want {
					t.Fatalf("sz=%d got (%d, %q), want (200, %q)", sz, resp.StatusCode, got, want)
				}
			}

			// 1b. Pipelined back-to-back fixed-length POSTs coalesced on one write.
			const pipeSz = 20 << 10
			p1 := bytes.Repeat([]byte{0x31}, pipeSz)
			p2 := bytes.Repeat([]byte{0x32}, pipeSz)
			var pipeWire bytes.Buffer
			fmt.Fprintf(&pipeWire, "POST /hash HTTP/1.1\r\nHost: localhost\r\nContent-Length: %d\r\n\r\n", pipeSz)
			pipeWire.Write(p1)
			fmt.Fprintf(&pipeWire, "POST /hash HTTP/1.1\r\nHost: localhost\r\nContent-Length: %d\r\n\r\n", pipeSz)
			pipeWire.Write(p2)
			_ = c.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err := c.Write(pipeWire.Bytes()); err != nil {
				t.Fatalf("pipeline write: %v", err)
			}
			for idx, pay := range [][]byte{p1, p2} {
				sum := sha256.Sum256(pay)
				want := fmt.Sprintf("%d:%s", len(pay), hex.EncodeToString(sum[:]))
				resp := readResp(t, br, "POST")
				got, err := io.ReadAll(resp.Body)
				if err != nil || string(got) != want {
					t.Fatalf("pipeline[%d]: got (%q, %v), want %q", idx, got, err, want)
				}
			}

			// 2. Concurrent workers hammering the exact (StagingBound, 256 KiB] zone.
			var wg sync.WaitGroup
			for w := range 8 {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					wc := dialConn()
					defer wc.Close()
					wbr := bufio.NewReader(wc)
					for _, sz := range []int{98304, 131072, 196608, 262144} {
						payload := bytes.Repeat([]byte{byte((id*31 + sz) % 251)}, sz)
						sum := sha256.Sum256(payload)
						want := fmt.Sprintf("%d:%s", sz, hex.EncodeToString(sum[:]))

						_ = wc.SetDeadline(time.Now().Add(5 * time.Second))
						if _, err := fmt.Fprintf(wc, "POST /hash HTTP/1.1\r\nHost: localhost\r\nContent-Length: %d\r\n\r\n", sz); err != nil {
							t.Errorf("worker %d sz=%d write head: %v", id, sz, err)
							return
						}
						if _, err := wc.Write(payload); err != nil {
							t.Errorf("worker %d sz=%d write body: %v", id, sz, err)
							return
						}
						resp := readResp(t, wbr, "POST")
						got, err := io.ReadAll(resp.Body)
						if err != nil || resp.StatusCode != 200 || string(got) != want {
							t.Errorf("worker %d sz=%d got (%d, %q, %v), want (200, %q)", id, sz, resp.StatusCode, got, err, want)
							return
						}
					}
				}(w)
			}
			wg.Wait()
		})
	}
}

// TestLayeredSplitFixedBodyBuffersBeforeDispatch verifies that a fixed-length
// body <= 256 KiB arriving across multiple TLS records and tight StagingBound
// / MaxInboundBuffered limits is drained on turns in stateBody without pinning
// an executor worker before the body finishes arriving.
func TestLayeredSplitFixedBodyBuffersBeforeDispatch(t *testing.T) {
	tlsCfg := selfSignedTLSConfig(t)
	entered := make(chan struct{}, 1)
	handler := uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		h := sha256.New()
		n, err := io.Copy(h, r.Body)
		if err != nil {
			w.WriteHeader(uhttp.StatusBadRequest)
			return
		}
		_, _ = fmt.Fprintf(w, "%d:%s", n, hex.EncodeToString(h.Sum(nil)))
	})

	srv := uhttp.NewServer(uhttp.Options{
		Handler:     handler,
		BodyTimeout: 5 * time.Second,
	})
	srv.Events().MaxInboundBuffered = 16 << 10
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve() }()
	t.Cleanup(func() {
		_ = srv.Close()
		<-serveDone
	})

	var addr string
	dl := time.Now().Add(5 * time.Second)
	for {
		ln, err := srv.Listen("127.0.0.1:0", uio.WithLayers(utls.ServerLayer(utls.LayerOptions{
			TLSConfig:    tlsCfg,
			StagingBound: 8 << 10,
		})))
		if err == nil {
			addr = ln.Addr().String()
			break
		}
		if time.Now().After(dl) {
			t.Fatalf("Listen: %v", err)
		}
		time.Sleep(time.Millisecond)
	}

	c, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", addr, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatalf("tls.Dial: %v", err)
	}
	defer c.Close()

	const sz = 96 << 10
	payload := bytes.Repeat([]byte{0x5a}, sz)
	sum := sha256.Sum256(payload)
	want := fmt.Sprintf("%d:%s", sz, hex.EncodeToString(sum[:]))

	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprintf(c, "POST /hash HTTP/1.1\r\nHost: localhost\r\nContent-Length: %d\r\n\r\n", sz); err != nil {
		t.Fatalf("write head: %v", err)
	}
	// Send first 40 KiB across five 8 KiB TLS records (exceeding both 8 KiB
	// StagingBound and 16 KiB MaxInboundBuffered) while leaving 56 KiB unsent.
	for off := 0; off < 40<<10; off += 8 << 10 {
		if _, err := c.Write(payload[off : off+8<<10]); err != nil {
			t.Fatalf("write partial body at %d: %v", off, err)
		}
	}
	select {
	case <-entered:
		t.Fatal("handler dispatched before <=256KiB fixed-length TLS body arrived whole")
	case <-time.After(30 * time.Millisecond):
	}

	// Send the remaining 56 KiB across 7 KiB TLS records and verify full reply.
	for off := 40 << 10; off < sz; off += 7 << 10 {
		end := min(off+7<<10, sz)
		if _, err := c.Write(payload[off:end]); err != nil {
			t.Fatalf("write remaining body at %d: %v", off, err)
		}
	}
	br := bufio.NewReader(c)
	resp := readResp(t, br, "POST")
	got, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != 200 || string(got) != want {
		t.Fatalf("got (%d, %q, %v), want (200, %q)", resp.StatusCode, got, err, want)
	}
}
