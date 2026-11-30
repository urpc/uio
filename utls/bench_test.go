package utls

import (
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"runtime"
	"testing"

	"github.com/urpc/uio"
)

func BenchmarkTLSEcho(b *testing.B) {
	srvCfg, cliCfg := testConfigs(b)
	for _, size := range []int{64, 16 << 10} {
		b.Run(fmt.Sprintf("bytes=%d", size), func(b *testing.B) {
			started := make(chan struct{})
			ev := &uio.Events{
				Pollers:        1,
				ReadBufferSize: 16 << 10,
				Handler: uio.FuncHandler{
					Read: func(c uio.Conn) error {
						chunk := c.PeekChunk()
						if len(chunk) == 0 {
							return nil
						}
						_, err := c.Write(chunk)
						_, _ = c.Discard(len(chunk))
						return err
					},
				},
				Hooks: uio.FuncHandler{Start: func(*uio.Events) { close(started) }},
			}
			done := make(chan error, 1)
			go func() { done <- ev.Serve() }()
			defer func() {
				_ = ev.Close(nil)
				<-done
			}()
			<-started
			ln, err := ev.Listen("tcp://127.0.0.1:0", uio.WithLayers(ServerLayer(LayerOptions{TLSConfig: srvCfg})))
			if err != nil {
				b.Fatal(err)
			}
			defer ln.Close()

			raw, err := net.Dial("tcp", ln.Addr().String())
			if err != nil {
				b.Fatal(err)
			}
			if tcp, ok := raw.(*net.TCPConn); ok {
				_ = tcp.SetNoDelay(true)
			}
			peer := tls.Client(raw, cliCfg)
			defer peer.Close()
			if err := peer.Handshake(); err != nil {
				b.Fatal(err)
			}

			out := make([]byte, size)
			for i := range out {
				out[i] = byte(i)
			}
			in := make([]byte, size)
			if _, err := peer.Write(out); err != nil {
				b.Fatal(err)
			}
			if _, err := io.ReadFull(peer, in); err != nil {
				b.Fatal(err)
			}

			b.SetBytes(int64(size))
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if _, err := peer.Write(out); err != nil {
					b.Fatal(err)
				}
				if _, err := io.ReadFull(peer, in); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkTLSIdleMemory(b *testing.B) {
	srvCfg, cliCfg := testConfigs(b)
	const conns = 256
	b.ReportAllocs()
	for b.Loop() {
		started := make(chan struct{})
		ev := &uio.Events{
			Pollers:        1,
			ReadBufferSize: 16 << 10,
			Handler: uio.FuncHandler{
				Read: func(c uio.Conn) error {
					chunk := c.PeekChunk()
					if len(chunk) == 0 {
						return nil
					}
					_, err := c.Write(chunk)
					_, _ = c.Discard(len(chunk))
					return err
				},
			},
			Hooks: uio.FuncHandler{Start: func(*uio.Events) { close(started) }},
		}
		done := make(chan error, 1)
		go func() { done <- ev.Serve() }()
		<-started
		ln, err := ev.Listen("tcp://127.0.0.1:0", uio.WithLayers(ServerLayer(LayerOptions{TLSConfig: srvCfg})))
		if err != nil {
			b.Fatal(err)
		}
		peers := make([]*tls.Conn, 0, conns)
		msg := []byte("hello-tls")
		reply := make([]byte, len(msg))
		runtime.GC()
		runtime.GC()
		var before runtime.MemStats
		runtime.ReadMemStats(&before)
		for range conns {
			raw, err := net.Dial("tcp", ln.Addr().String())
			if err != nil {
				b.Fatal(err)
			}
			c := tls.Client(raw, cliCfg)
			if err := c.Handshake(); err != nil {
				b.Fatal(err)
			}
			if _, err := c.Write(msg); err != nil {
				b.Fatal(err)
			}
			if _, err := io.ReadFull(c, reply); err != nil {
				b.Fatal(err)
			}
			peers = append(peers, c)
		}
		runtime.GC()
		runtime.GC()
		var after runtime.MemStats
		runtime.ReadMemStats(&after)
		var delta float64
		if after.HeapAlloc > before.HeapAlloc {
			delta = float64(after.HeapAlloc-before.HeapAlloc) / float64(conns)
		}
		b.ReportMetric(delta, "heap-B/conn")
		for _, p := range peers {
			_ = p.Close()
		}
		_ = ln.Close()
		_ = ev.Close(nil)
		<-done
	}
}
