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

package uws_test

import (
	"bufio"
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urpc/uio/uws"
)

type resilienceWSHandler struct {
	onOpen    func(*uws.Conn)
	onMessage func(*uws.Conn, uws.Message)
	onClose   func(*uws.Conn, uws.CloseEvent)
}

func (h resilienceWSHandler) OnOpen(c *uws.Conn) {
	if h.onOpen != nil {
		h.onOpen(c)
	}
}

func (h resilienceWSHandler) OnMessage(c *uws.Conn, m uws.Message) {
	if h.onMessage != nil {
		h.onMessage(c, m)
	}
}

func (h resilienceWSHandler) OnClose(c *uws.Conn, ev uws.CloseEvent) {
	if h.onClose != nil {
		h.onClose(c, ev)
	}
}

func startResilienceWSServer(t *testing.T, opts uws.Options) (*uws.Server, string) {
	t.Helper()
	if opts.HandshakeTimeout == 0 {
		opts.HandshakeTimeout = 3 * time.Second
	}
	if opts.CloseTimeout == 0 {
		opts.CloseTimeout = 1 * time.Second
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	srv := uws.NewServer(opts)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve("tcp://" + addr)
	}()
	select {
	case <-srv.Ready():
	case <-time.After(5 * time.Second):
		_ = srv.Close(nil)
		<-done
		t.Fatal("uws server Ready timed out")
	}
	t.Cleanup(func() {
		_ = srv.Close(nil)
		<-done
	})
	return srv, addr
}

func dialRawUpgradedWS(t *testing.T, addr string, deflate bool) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))

	ext := ""
	if deflate {
		ext = "Sec-WebSocket-Extensions: permessage-deflate; client_no_context_takeover; server_no_context_takeover\r\n"
	}
	reqStr := "GET / HTTP/1.1\r\n" +
		"Host: " + addr + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		ext + "\r\n"
	if _, err := io.WriteString(c, reqStr); err != nil {
		t.Fatalf("write upgrade: %v", err)
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: "GET"})
	if err != nil {
		t.Fatalf("read upgrade response: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade status = %d, want 101", resp.StatusCode)
	}
	if deflate && !strings.Contains(strings.ToLower(resp.Header.Get("Sec-WebSocket-Extensions")), "permessage-deflate") {
		t.Fatalf("expected permessage-deflate negotiation, got %q", resp.Header.Get("Sec-WebSocket-Extensions"))
	}
	return c, br
}

// appendMaskedFrameHeader appends an RFC 6455 client->server masked frame header.
func appendMaskedFrameHeader(dst []byte, firstByte byte, payloadLen uint64, mask [4]byte) []byte {
	dst = append(dst, firstByte)
	switch {
	case payloadLen <= 125:
		dst = append(dst, 0x80|byte(payloadLen))
	case payloadLen <= 0xffff:
		dst = append(dst, 0x80|126, byte(payloadLen>>8), byte(payloadLen))
	default:
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], payloadLen)
		dst = append(dst, 0x80|127)
		dst = append(dst, ext[:]...)
	}
	return append(dst, mask[:]...)
}

func buildMaskedFrame(firstByte byte, payload []byte) []byte {
	mask := [4]byte{0x37, 0xfa, 0x21, 0x3d}
	out := make([]byte, 0, 14+len(payload))
	out = appendMaskedFrameHeader(out, firstByte, uint64(len(payload)), mask)
	base := len(out)
	out = append(out, payload...)
	for i := range payload {
		out[base+i] ^= mask[i&3]
	}
	return out
}

// readServerFrame reads one unmasked server->client RFC 6455 frame.
func readServerFrame(r io.Reader) (opcode byte, fin bool, payload []byte, err error) {
	var hdr [2]byte
	if _, err = io.ReadFull(r, hdr[:]); err != nil {
		return 0, false, nil, err
	}
	fin = hdr[0]&0x80 != 0
	opcode = hdr[0] & 0x0f
	if hdr[1]&0x80 != 0 {
		return 0, false, nil, fmt.Errorf("unexpected masked server frame")
	}
	n := uint64(hdr[1] & 0x7f)
	switch n {
	case 126:
		var ext [2]byte
		if _, err = io.ReadFull(r, ext[:]); err != nil {
			return 0, false, nil, err
		}
		n = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err = io.ReadFull(r, ext[:]); err != nil {
			return 0, false, nil, err
		}
		n = binary.BigEndian.Uint64(ext[:])
	}
	payload = make([]byte, n)
	if _, err = io.ReadFull(r, payload); err != nil {
		return 0, false, nil, err
	}
	return opcode, fin, payload, nil
}

func readUntilCloseCode(r io.Reader) (uint16, int, error) {
	pongs := 0
	for {
		op, _, payload, err := readServerFrame(r)
		if err != nil {
			return 0, pongs, err
		}
		switch op {
		case 0x0a: // Pong
			pongs++
		case 0x08: // Close
			if len(payload) < 2 {
				return 0, pongs, fmt.Errorf("close frame without status code (len=%d)", len(payload))
			}
			return binary.BigEndian.Uint16(payload[:2]), pongs, nil
		}
	}
}

// TestResilienceOversizeFragmentHeaderImmediate1009 verifies that when an
// incremental multi-fragment message spans multiple ReadBufferSize socket reads
// and a Continuation frame header pushes total assembled message length past
// MaxMessageSize, uws rejects immediately with Close 1009 upon parsing the
// 8-byte Continuation header — without waiting for the peer to transmit the
// remaining frame payload bytes.
func TestResilienceOversizeFragmentHeaderImmediate1009(t *testing.T) {
	var delivered atomic.Int32
	_, addr := startResilienceWSServer(t, uws.Options{
		ReadBufferSize:  4096,
		MaxFramePayload: 64 << 10,
		MaxMessageSize:  16 << 10, // 16,384 bytes
		Handler: resilienceWSHandler{
			onMessage: func(c *uws.Conn, m uws.Message) {
				delivered.Add(1)
				_ = c.Send(m.Type(), m.Bytes())
			},
		},
	})

	c, br := dialRawUpgradedWS(t, addr, false)

	// Send 4 complete 4,096-byte fragments (4 * 4096 = 16,384 == MaxMessageSize).
	chunk := bytes.Repeat([]byte("a"), 4096)
	var wire bytes.Buffer
	wire.Write(buildMaskedFrame(0x01, chunk)) // FIN=0, Text (4 KiB)
	for range 3 {
		wire.Write(buildMaskedFrame(0x00, chunk)) // FIN=0, Continuation (4 KiB)
	}
	// Fragment #5 declares 4,096 bytes (pushing total to 20,480 > 16,384),
	// but the client sends ONLY the 8-byte header + 16 payload bytes and withholds
	// the remaining 4,080 bytes!
	mask := [4]byte{1, 2, 3, 4}
	hdr5 := appendMaskedFrameHeader(nil, 0x00, 4096, mask)
	wire.Write(hdr5)
	wire.Write(bytes.Repeat([]byte{0x61 ^ 1}, 16))

	if _, err := c.Write(wire.Bytes()); err != nil {
		t.Fatalf("write fragments: %v", err)
	}

	// Server must immediately emit Close 1009 without waiting for the withheld 4,080 bytes.
	_ = c.SetReadDeadline(time.Now().Add(600 * time.Millisecond))
	code, _, err := readUntilCloseCode(br)
	if err != nil {
		t.Fatalf("expected immediate Close 1009 on oversize Continuation header, got error: %v", err)
	}
	if code != 1009 {
		t.Fatalf("close code = %d, want 1009 (Message Too Big)", code)
	}
	if delivered.Load() != 0 {
		t.Fatalf("OnMessage invoked %d times on rejected oversize fragmented stream", delivered.Load())
	}
}

// TestResilienceControlPingFloodAndPongBackpressure verifies:
//  1. Sustained data-free multi-Ping bursts exceeding maxControlPingBurst are
//     terminated with RFC 6455 Close 1008 Policy Violation rather than echoing
//     unbounded Pong frames forever.
//  2. Connections that interleave application data messages with Ping frames
//     reset their control-burst counter and stay healthy across >1,000 Pings.
//  3. Under tight MaxOutboundBuffered, auto-Pong backpressure pauses inbound
//     reads without dropping the connection violently, and resumes once drained.
func TestResilienceControlPingFloodAndPongBackpressure(t *testing.T) {
	t.Run("data_free_ping_flood_closes_1008", func(t *testing.T) {
		_, addr := startResilienceWSServer(t, uws.Options{
			ReadBufferSize: 16 << 10,
			Handler: resilienceWSHandler{
				onMessage: func(c *uws.Conn, m uws.Message) {
					_ = c.Send(m.Type(), m.Bytes())
				},
			},
		})
		c, br := dialRawUpgradedWS(t, addr, false)

		// Blast 750 masked empty Ping frames (750 * 6 = 4,500 bytes, zero data frames).
		ping := buildMaskedFrame(0x89, nil)
		flood := bytes.Repeat(ping, 750)
		if _, err := c.Write(flood); err != nil {
			t.Fatalf("write ping flood: %v", err)
		}

		_ = c.SetReadDeadline(time.Now().Add(1 * time.Second))
		code, pongs, err := readUntilCloseCode(br)
		if err != nil {
			t.Fatalf("expected Close 1008 on sustained data-free Ping flood (read %d pongs): %v", pongs, err)
		}
		if code != 1008 {
			t.Fatalf("close code = %d, want 1008 (Policy Violation)", code)
		}
	})

	t.Run("interleaved_data_resets_ping_burst", func(t *testing.T) {
		_, addr := startResilienceWSServer(t, uws.Options{
			ReadBufferSize: 16 << 10,
			Handler: resilienceWSHandler{
				onMessage: func(c *uws.Conn, m uws.Message) {
					_ = c.Send(m.Type(), m.Bytes())
				},
			},
		})
		c, br := dialRawUpgradedWS(t, addr, false)
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))

		ping := buildMaskedFrame(0x89, nil)
		text := buildMaskedFrame(0x81, []byte("ok"))
		var batch bytes.Buffer
		for range 40 {
			batch.Write(ping)
		}
		batch.Write(text)

		// 30 batches * 40 Pings = 1,200 Pings (> 512 cap), each reset by 1 Text frame.
		for round := range 30 {
			if _, err := c.Write(batch.Bytes()); err != nil {
				t.Fatalf("round %d write: %v", round, err)
			}
			gotText := false
			gotPongs := 0
			for !gotText || gotPongs < 40 {
				op, _, payload, err := readServerFrame(br)
				if err != nil {
					t.Fatalf("round %d read frame: %v", round, err)
				}
				switch op {
				case 0x0a:
					gotPongs++
				case 0x01:
					if string(payload) != "ok" {
						t.Fatalf("round %d text=%q, want ok", round, payload)
					}
					gotText = true
				case 0x08:
					code := uint16(0)
					if len(payload) >= 2 {
						code = binary.BigEndian.Uint16(payload[:2])
					}
					t.Fatalf("round %d unexpected Close(%d) on interleaved data+ping stream", round, code)
				}
			}
		}
	})

	t.Run("pong_backpressure_pauses_and_recovers", func(t *testing.T) {
		_, addr := startResilienceWSServer(t, uws.Options{
			ReadBufferSize:      4096,
			MaxOutboundBuffered: 512,
			Handler: resilienceWSHandler{
				onMessage: func(c *uws.Conn, m uws.Message) {
					_ = c.Send(m.Type(), m.Bytes())
				},
			},
		})
		c, br := dialRawUpgradedWS(t, addr, false)
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))

		// 1. Blast 28 masked 100-byte Pings (<= 31 so below control-burst threshold,
		// while 28 * 102B = 2,856B >> 512B MaxOutboundBuffered triggers Pong drops
		// and statePongPaused read backpressure).
		ping100 := buildMaskedFrame(0x89, bytes.Repeat([]byte("p"), 100))
		var wire bytes.Buffer
		for range 28 {
			wire.Write(ping100)
		}
		if _, err := c.Write(wire.Bytes()); err != nil {
			t.Fatalf("write pings: %v", err)
		}

		// 2. Wait for at least one Pong so Wave 1 has started draining, then
		// drain remaining Pongs and probe with "recovered" until any resumed
		// Wave 2 Pong batch has cleared the 512 B outbound window and the server
		// echoes "recovered". If statePongPaused were ever left stuck, inbound
		// reads would remain paused and the 3s deadline would fail deterministically.
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		firstOp, _, _, err := readServerFrame(br)
		if err != nil {
			t.Fatalf("read first pong: %v", err)
		}
		if firstOp == 0x08 {
			t.Fatal("unexpected Close frame while draining Pongs under backpressure")
		}

		recoverFrame := buildMaskedFrame(0x81, []byte("recovered"))
		overallDeadline := time.Now().Add(3 * time.Second)
		recovered := false
		for !recovered && time.Now().Before(overallDeadline) {
			// Drain any immediately queued Pongs before sending/re-sending the probe.
			for {
				_ = c.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
				op, _, payload, rerr := readServerFrame(br)
				if rerr != nil {
					if ne, ok := rerr.(net.Error); ok && ne.Timeout() {
						break
					}
					t.Fatalf("drain pongs: %v", rerr)
				}
				if op == 0x08 {
					t.Fatal("unexpected Close frame while draining Pongs under backpressure")
				}
				if op == 0x01 && string(payload) == "recovered" {
					recovered = true
					break
				}
			}
			if recovered {
				break
			}
			_ = c.SetWriteDeadline(overallDeadline)
			if _, werr := c.Write(recoverFrame); werr != nil {
				t.Fatalf("write recovered text: %v", werr)
			}
			waitUntil := time.Now().Add(100 * time.Millisecond)
			if waitUntil.After(overallDeadline) {
				waitUntil = overallDeadline
			}
			for {
				_ = c.SetReadDeadline(waitUntil)
				op, _, payload, rerr := readServerFrame(br)
				if rerr != nil {
					if ne, ok := rerr.(net.Error); ok && ne.Timeout() && time.Now().Before(overallDeadline) {
						break // Wave 2 Pongs may have filled 510/512 B during OnMessage; retry probe
					}
					t.Fatalf("read after draining pongs: %v", rerr)
				}
				if op == 0x01 {
					if string(payload) != "recovered" {
						t.Fatalf("echo = %q, want recovered", payload)
					}
					recovered = true
					break
				}
				if op == 0x08 {
					t.Fatal("unexpected Close frame while recovering from Pong backpressure")
				}
			}
		}
		if !recovered {
			t.Fatal("timed out waiting for connection to recover from Pong backpressure")
		}
	})
}

// TestResilienceGiantFrameAndDeflateBombClose1009 verifies:
//  1. A 63-bit giant frame header (0x7fffffffffffffff) with zero payload bytes
//     is immediately rejected with Close 1009 without pre-allocation.
//  2. A tiny permessage-deflate compressed frame (< 512 wire bytes) that
//     inflates past MaxMessageSize is terminated with Close 1009 without OOM.
func TestResilienceGiantFrameAndDeflateBombClose1009(t *testing.T) {
	t.Run("giant_63bit_frame_header_immediate_1009", func(t *testing.T) {
		_, addr := startResilienceWSServer(t, uws.Options{
			MaxFramePayload: 64 << 10,
			MaxMessageSize:  64 << 10,
		})
		c, br := dialRawUpgradedWS(t, addr, false)

		hdr := appendMaskedFrameHeader(nil, 0x82, 0x7fffffffffffffff, [4]byte{9, 8, 7, 6})
		if _, err := c.Write(hdr); err != nil {
			t.Fatalf("write giant header: %v", err)
		}
		_ = c.SetReadDeadline(time.Now().Add(600 * time.Millisecond))
		code, _, err := readUntilCloseCode(br)
		if err != nil {
			t.Fatalf("read close: %v", err)
		}
		if code != 1009 {
			t.Fatalf("close code = %d, want 1009", code)
		}
	})

	t.Run("permessage_deflate_zip_bomb_immediate_1009", func(t *testing.T) {
		var delivered atomic.Int32
		_, addr := startResilienceWSServer(t, uws.Options{
			EnableCompression: true,
			MaxFramePayload:   64 << 10,
			MaxMessageSize:    16 << 10, // 16 KiB inflated limit
			Handler: resilienceWSHandler{
				onMessage: func(*uws.Conn, uws.Message) {
					delivered.Add(1)
				},
			},
		})
		c, br := dialRawUpgradedWS(t, addr, true)

		// Compress 128 KiB of 'A' with raw DEFLATE (~150 bytes on wire >> 16 KiB inflated).
		var comp bytes.Buffer
		fw, err := flate.NewWriter(&comp, flate.BestCompression)
		if err != nil {
			t.Fatalf("flate.NewWriter: %v", err)
		}
		_, _ = fw.Write(bytes.Repeat([]byte("A"), 128<<10))
		_ = fw.Flush()
		_ = fw.Close()
		raw := comp.Bytes()
		// RFC 7692 §7.2.1: strip trailing 0x00 0x00 0xff 0xff sync flush marker if present.
		if bytes.HasSuffix(raw, []byte{0x00, 0x00, 0xff, 0xff}) {
			raw = raw[:len(raw)-4]
		}

		// FIN=1 | RSV1=1 (0x40) | Binary (0x02) => 0xc2.
		frame := buildMaskedFrame(0xc2, raw)
		if _, err := c.Write(frame); err != nil {
			t.Fatalf("write compressed bomb: %v", err)
		}
		_ = c.SetReadDeadline(time.Now().Add(1 * time.Second))
		code, _, err := readUntilCloseCode(br)
		if err != nil {
			t.Fatalf("read close: %v", err)
		}
		if code != 1009 {
			t.Fatalf("close code = %d, want 1009", code)
		}
		if delivered.Load() != 0 {
			t.Fatalf("OnMessage invoked %d times on deflate bomb", delivered.Load())
		}
	})
}

// TestResilienceFastSendMaxOutboundBackpressureAndRecovery verifies that a
// standalone server with MaxOutboundBuffered set (taking the fast-send
// turn-borrowed batch path) still enforces the outbound cap strictly under
// pipelined slow-reader load: Send returns ErrBackpressure without exceeding
// MaxOutboundBuffered or aborting the connection, and normal echoing resumes
// once the peer drains the socket.
func TestResilienceFastSendMaxOutboundBackpressureAndRecovery(t *testing.T) {
	const maxOutbound = 16 << 10
	var (
		backpressured atomic.Int64
		unexpectedErr atomic.Value
		maxObserved   atomic.Int64
		closed        atomic.Bool
	)
	floodReply := bytes.Repeat([]byte("x"), 120)
	_, addr := startResilienceWSServer(t, uws.Options{
		ReadBufferSize:      4 << 10,
		MaxFramePayload:     64 << 10,
		MaxMessageSize:      64 << 10,
		MaxOutboundBuffered: maxOutbound,
		Handler: resilienceWSHandler{
			onMessage: func(c *uws.Conn, m uws.Message) {
				if string(m.Bytes()) == "flood" {
					// Emit 8 short (<=125B) fast-send frames per trigger so
					// server->client saturates even large Linux loopback TCP
					// buffers without stalling the client->server write direction.
					for range 8 {
						err := c.Send(uws.TextMessage, floodReply)
						if buf := int64(c.OutboundBuffered()); buf > maxObserved.Load() {
							maxObserved.Store(buf)
						}
						if err != nil {
							if errors.Is(err, uws.ErrBackpressure) {
								backpressured.Add(1)
							} else {
								unexpectedErr.CompareAndSwap(nil, err)
							}
						}
					}
					return
				}
				err := c.Send(m.Type(), m.Bytes())
				if buf := int64(c.OutboundBuffered()); buf > maxObserved.Load() {
					maxObserved.Store(buf)
				}
				if err != nil {
					if errors.Is(err, uws.ErrBackpressure) {
						backpressured.Add(1)
					} else {
						unexpectedErr.CompareAndSwap(nil, err)
					}
				}
			},
			onClose: func(*uws.Conn, uws.CloseEvent) {
				closed.Store(true)
			},
		},
	})

	c, br := dialRawUpgradedWS(t, addr, false)
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))

	// Phase 1: 32 pipelined short frames fit cleanly and echo in order.
	var batch bytes.Buffer
	for i := range 32 {
		batch.Write(buildMaskedFrame(0x81, []byte(fmt.Sprintf("pipe-%02d", i))))
	}
	if _, err := c.Write(batch.Bytes()); err != nil {
		t.Fatalf("write pipelined batch: %v", err)
	}
	for i := range 32 {
		op, fin, payload, err := readServerFrame(br)
		if err != nil {
			t.Fatalf("read pipelined echo %d: %v", i, err)
		}
		want := fmt.Sprintf("pipe-%02d", i)
		if !fin || op != 0x01 || string(payload) != want {
			t.Fatalf("pipelined echo %d: fin=%v op=0x%x payload=%q, want %q", i, fin, op, payload, want)
		}
	}

	// Phase 2: send pipelined "flood" triggers while withholding reads so the
	// server's 8x 120-byte short-frame replies saturate loopback + MaxOutboundBuffered
	// and return ErrBackpressure, then drain cleanly and verify recovery.
	flood := bytes.Repeat(buildMaskedFrame(0x81, []byte("flood")), 64)
	var stopFlood atomic.Bool
	floodDone := make(chan error, 1)
	go func() {
		for range 1024 {
			if stopFlood.Load() || backpressured.Load() >= 16 {
				break
			}
			if _, werr := c.Write(flood); werr != nil {
				floodDone <- werr
				return
			}
		}
		floodDone <- nil
	}()

	// Wait until the server observes ErrBackpressure while the peer withholds
	// reads. Do not break early just because the client finished writing into
	// the kernel C->S buffer: the server is still reading those triggers and
	// filling S->C.
	waitBP := time.Now().Add(3 * time.Second)
	for backpressured.Load() == 0 && time.Now().Before(waitBP) {
		if floodDone != nil {
			select {
			case werr := <-floodDone:
				if werr != nil {
					t.Fatalf("flood write error: %v", werr)
				}
				floodDone = nil
			default:
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	stopFlood.Store(true)

	// Drain full frames until the flood writer finishes (avoiding any short read
	// timeout that could split a frame mid-header/payload and desync the stream).
	for floodDone != nil {
		select {
		case werr := <-floodDone:
			if werr != nil {
				t.Fatalf("flood write error: %v", werr)
			}
			floodDone = nil
		default:
			_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
			op, fin, _, rerr := readServerFrame(br)
			if rerr != nil {
				t.Fatalf("read while draining flood: %v", rerr)
			}
			if !fin || op != 0x01 {
				t.Fatalf("unexpected frame during flood drain: fin=%v op=0x%x", fin, op)
			}
		}
	}

	if err := unexpectedErr.Load(); err != nil {
		t.Fatalf("unexpected Send error under MaxOutboundBuffered: %v", err)
	}
	if got := maxObserved.Load(); got > maxOutbound {
		t.Fatalf("OutboundBuffered reached %d, exceeds MaxOutboundBuffered %d", got, maxOutbound)
	}
	if closed.Load() {
		t.Fatal("server closed connection on ErrBackpressure")
	}

	// Phase 3: read full frames while sending recovery sentinel probes until
	// one echoes back (if an early sentinel arrives while the server's outbound
	// queue is still full with prior flood replies, its Send may legitimately
	// return ErrBackpressure, so retrying once drained proves recovery).
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	const sentinel = "recovered-after-bp"
	sentinelFrame := buildMaskedFrame(0x81, []byte(sentinel))
	recovered := make(chan error, 1)
	go func() {
		for {
			op, fin, payload, err := readServerFrame(br)
			if err != nil {
				recovered <- err
				return
			}
			if !fin || op != 0x01 {
				recovered <- fmt.Errorf("unexpected frame waiting for recovery probe: fin=%v op=0x%x", fin, op)
				return
			}
			if string(payload) == sentinel {
				recovered <- nil
				return
			}
		}
	}()
	if _, err := c.Write(sentinelFrame); err != nil {
		t.Fatalf("write recovery probe: %v", err)
	}
	retry := time.NewTicker(50 * time.Millisecond)
	defer retry.Stop()
	for {
		select {
		case err := <-recovered:
			if err != nil {
				t.Fatalf("read recovery probe: %v", err)
			}
			goto done
		case <-retry.C:
			if _, err := c.Write(sentinelFrame); err != nil {
				t.Fatalf("retry recovery probe: %v", err)
			}
		}
	}
done:
	if backpressured.Load() == 0 {
		t.Fatalf("expected ErrBackpressure under slow-reader flood (maxObserved=%d)", maxObserved.Load())
	}
}
