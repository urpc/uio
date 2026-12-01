package uws

import (
	"bytes"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/urpc/uio/uws/internal/compress"
)

func assertPreparedPanics(t *testing.T, name string, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatalf("%s did not panic", name)
		}
	}()
	fn()
}

type broadcastHubHandler struct {
	mu    sync.Mutex
	conns []*Conn
	ready chan struct{}
	want  int
	onMsg func(*Conn, Message)
}

func (h *broadcastHubHandler) OnOpen(c *Conn) {
	h.mu.Lock()
	h.conns = append(h.conns, c)
	if h.want > 0 && len(h.conns) == h.want {
		select {
		case <-h.ready:
		default:
			close(h.ready)
		}
	}
	h.mu.Unlock()
}

func (h *broadcastHubHandler) OnMessage(c *Conn, m Message) {
	if h.onMsg != nil {
		h.onMsg(c, m)
	}
}

func (h *broadcastHubHandler) OnClose(*Conn, CloseEvent) {}

func startPreparedTestServer(t *testing.T, opts Options) (*Server, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	srv := NewServer(opts)
	done := make(chan error, 1)
	go func() { done <- srv.Serve(addr) }()
	t.Cleanup(func() {
		_ = srv.Close(nil)
		<-done
	})
	select {
	case <-srv.Ready():
	case <-time.After(3 * time.Second):
		t.Fatal("server not ready")
	}
	return srv, addr
}



func TestSendPreparedZeroAllocOnServerConn(t *testing.T) {
	pm, err := NewPreparedMessage(BinaryMessage, bytes.Repeat([]byte("broadcast-payload-"), 128))
	if err != nil {
		t.Fatal(err)
	}
	defer pm.Release()

	opts, _ := (Options{}).resolve()
	plainConn := &Conn{
		raw:    &echoPathConn{},
		config: newServerConnConfig(opts, nil, nil),
	}
	plainConn.state.Or(stateOpened)
	if err := plainConn.SendPrepared(pm); err != nil {
		t.Fatal(err)
	}
	if allocs := testing.AllocsPerRun(500, func() {
		if serr := plainConn.SendPrepared(pm); serr != nil {
			t.Fatal(serr)
		}
	}); allocs != 0 {
		t.Fatalf("plain Conn.SendPrepared allocs = %v, want 0", allocs)
	}

	compOpts, _ := (Options{EnableCompression: true}).resolve()
	compCfg := newServerConnConfig(compOpts, nil, nil)
	compConn := &Conn{
		raw:    &echoPathConn{},
		config: compCfg,
		compression: &compressionState{
			encoder: compress.NewEncoder(compCfg.compressionLevel, true),
			decoder: compress.NewDecoder(true),
		},
	}
	compConn.state.Or(stateOpened)
	// First call triggers lazy compression once; subsequent sends must be 0 allocs!
	if err := compConn.SendPrepared(pm); err != nil {
		t.Fatal(err)
	}
	if allocs := testing.AllocsPerRun(500, func() {
		if serr := compConn.SendPrepared(pm); serr != nil {
			t.Fatal(serr)
		}
	}); allocs != 0 {
		t.Fatalf("stateless-compressed Conn.SendPrepared allocs = %v, want 0", allocs)
	}
}

func BenchmarkBroadcastPreparedVsSendBinary(b *testing.B) {
	const connsCount = 256
	for _, tc := range []struct {
		name     string
		size     int
		compress bool
	}{
		{name: "Plain_2KiB", size: 2 << 10, compress: false},
		{name: "Plain_16KiB", size: 16 << 10, compress: false},
		{name: "Compress_4KiB", size: 4 << 10, compress: true},
	} {
		payload := bytes.Repeat([]byte(`{"type":"BroadcastNotify","zone":1,"data":"reward-event"}`), tc.size/57+1)[:tc.size]
		opts, _ := (Options{EnableCompression: tc.compress}).resolve()
		cfg := newServerConnConfig(opts, nil, nil)
		conns := make([]*Conn, connsCount)
		for i := range conns {
			c := &Conn{raw: &echoPathConn{}, config: cfg}
			if tc.compress {
				c.compression = &compressionState{
					encoder: compress.NewEncoder(cfg.compressionLevel, true),
					decoder: compress.NewDecoder(true),
				}
			}
			c.state.Or(stateOpened)
			conns[i] = c
		}

		b.Run(fmt.Sprintf("SendBinary_%s_%dConns", tc.name, connsCount), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(tc.size * connsCount))
			b.ResetTimer()
			for range b.N {
				for _, c := range conns {
					_ = c.SendBinary(payload)
				}
			}
		})

		b.Run(fmt.Sprintf("SendPrepared_%s_%dConns", tc.name, connsCount), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(tc.size * connsCount))
			b.ResetTimer()
			for range b.N {
				pm, _ := NewPreparedMessage(BinaryMessage, payload)
				for _, c := range conns {
					_ = c.SendPrepared(pm)
				}
				pm.Release()
			}
		})
	}
}
