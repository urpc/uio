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

package ubridge

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/urpc/uio"
)

// benchBridge starts an echo upstream and a Bridge relaying to it, returning
// the bridge's client-facing address and a cleanup.
func benchBridge(b *testing.B) (string, func()) {
	b.Helper()
	echoEv := &uio.Events{Handler: bridgeEchoHandler, AllowHalfOpen: true}
	echoReady := make(chan struct{})
	echoEv.Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(echoReady) }}
	go func() { _ = echoEv.Serve() }()
	<-echoReady
	echoLn, err := echoEv.Listen("tcp://127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}

	bridge := &Bridge{Upstream: echoLn.Addr().String()}
	bEv := bridge.Events()
	go func() { _ = bEv.Serve() }()
	var addr string
	deadline := time.Now().Add(5 * time.Second)
	for {
		ln, err := bEv.Listen("tcp://127.0.0.1:0")
		if err == nil {
			addr = ln.Addr().String()
			break
		}
		if time.Now().After(deadline) {
			b.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	return addr, func() { _ = bEv.Close(nil); _ = echoEv.Close(nil) }
}

// BenchmarkBridgeRelay measures round-trip throughput through the relay: a
// client writes a payload, the bridge forwards it to the echo upstream and
// back. Native splice carries the bulk where the platform allows.
func BenchmarkBridgeRelay(b *testing.B) {
	for _, size := range []int{128, 1024, 65536} {
		b.Run(payloadName(size), func(b *testing.B) {
			addr, cleanup := benchBridge(b)
			defer cleanup()
			conn, err := net.Dial("tcp", addr)
			if err != nil {
				b.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
			payload := make([]byte, size)
			echo := make([]byte, size)
			// Warm the pair (the bridge dials the upstream on the first byte).
			if _, err := conn.Write(payload); err != nil {
				b.Fatal(err)
			}
			if _, err := io.ReadFull(conn, echo); err != nil {
				b.Fatal(err)
			}
			b.SetBytes(int64(size))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := conn.Write(payload); err != nil {
					b.Fatal(err)
				}
				if _, err := io.ReadFull(conn, echo); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkBridgeRelayParallel measures concurrent multi-connection throughput
// through one Bridge, exposing lock/observer contention on wide hosts.
func BenchmarkBridgeRelayParallel(b *testing.B) {
	for _, size := range []int{128, 1024, 65536} {
		b.Run(payloadName(size), func(b *testing.B) {
			addr, cleanup := benchBridge(b)
			defer cleanup()
			b.SetBytes(int64(size))
			b.SetParallelism(8)
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				conn, err := net.Dial("tcp", addr)
				if err != nil {
					b.Error(err)
					return
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(60 * time.Second))
				payload := make([]byte, size)
				echo := make([]byte, size)
				for pb.Next() {
					if _, err := conn.Write(payload); err != nil {
						b.Error(err)
						return
					}
					if _, err := io.ReadFull(conn, echo); err != nil {
						b.Error(err)
						return
					}
				}
			})
		})
	}
}

func payloadName(size int) string {
	switch {
	case size >= 1<<20:
		return itoa(size>>20) + "MiB"
	case size >= 1<<10:
		return itoa(size>>10) + "KiB"
	default:
		return itoa(size) + "B"
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
