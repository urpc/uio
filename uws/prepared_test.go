package uws

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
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

type compressObserverClient struct {
	opened    chan *Conn
	msgs      chan []byte
	wireBytes atomic.Int64
}

func (c *compressObserverClient) OnOpen(conn *Conn) { c.opened <- conn }
func (c *compressObserverClient) OnMessage(_ *Conn, m Message) {
	c.msgs <- bytes.Clone(m.Bytes())
}
func (c *compressObserverClient) OnClose(*Conn, CloseEvent)      {}
func (c *compressObserverClient) OnBytesRead(_ *Conn, n int)     { c.wireBytes.Add(int64(n)) }
func (c *compressObserverClient) OnBytesWritten(_ *Conn, _ int)  {}

// TestStatelessCompressionDoesNotBlockSendPreparedOrPong verifies that a large
// stateless (no_context_takeover) DEFLATE compression in Conn.Send runs outside
// c.writes.mu so concurrent SendPrepared broadcasts and Ping->Pong replies on
// the same connection complete immediately without head-of-line lock stalls.
func TestStatelessCompressionDoesNotBlockSendPreparedOrPong(t *testing.T) {
	inCompress := make(chan struct{})
	releaseCompress := make(chan struct{})
	var once sync.Once
	hook := func(_ *Conn, size int) {
		if size >= 64<<10 {
			once.Do(func() {
				close(inCompress)
				<-releaseCompress
			})
		}
	}
	testHookCompressEncode.Store(&hook)
	t.Cleanup(func() { testHookCompressEncode.Store(nil) })

	srvHub := &broadcastHubHandler{ready: make(chan struct{}), want: 1}
	_, addr := startPreparedTestServer(t, Options{
		Handler:            srvHub,
		EnableCompression:  true,
		CompressionLevel:   1,
		CompressionMinSize: 1024,
	})

	cliH := &compressObserverClient{
		opened: make(chan *Conn, 1),
		msgs:   make(chan []byte, 4),
	}
	dialer := NewDialer(Options{
		Handler:           cliH,
		EnableCompression: true,
	})
	defer func() { _ = dialer.Close(nil) }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := dialer.Dial(ctx, "ws://"+addr+"/", nil); err != nil {
		t.Fatal(err)
	}
	cliConn := <-cliH.opened
	<-srvHub.ready
	srvHub.mu.Lock()
	srvConn := srvHub.conns[0]
	srvHub.mu.Unlock()

	bigPayload := bytes.Repeat([]byte("stateless-deflate-payload-"), 4096) // ~106 KiB
	sendErrCh := make(chan error, 1)
	go func() {
		sendErrCh <- srvConn.Send(BinaryMessage, bigPayload)
	}()

	select {
	case <-inCompress:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for big Send to enter compression")
	}

	// While bigPayload is actively parked inside DEFLATE on srvConn:
	// 1) SendPrepared broadcast on the SAME srvConn must return immediately!
	pushBytes := []byte(`{"push":"fast-broadcast-under-minsize"}`)
	pm, err := NewPreparedMessage(TextMessage, pushBytes)
	if err != nil {
		close(releaseCompress)
		t.Fatal(err)
	}
	defer pm.Release()

	prepDone := make(chan error, 1)
	go func() {
		prepDone <- srvConn.SendPrepared(pm)
	}()
	select {
	case perr := <-prepDone:
		if perr != nil {
			close(releaseCompress)
			t.Fatalf("SendPrepared failed: %v", perr)
		}
	case <-time.After(250 * time.Millisecond):
		close(releaseCompress)
		t.Fatal("SendPrepared blocked on c.writes.mu while stateless compression was running")
	}

	select {
	case got := <-cliH.msgs:
		if !bytes.Equal(got, pushBytes) {
			close(releaseCompress)
			t.Fatalf("broadcast msg = %q, want %q", got, pushBytes)
		}
	case <-time.After(500 * time.Millisecond):
		close(releaseCompress)
		t.Fatal("client did not receive SendPrepared broadcast while big Send was compressing")
	}

	// 2) Client Ping must also be answered with Pong by srvConn's turn without blocking!
	cliH.wireBytes.Store(0)
	if err := cliConn.Ping([]byte("ping-probe")); err != nil {
		close(releaseCompress)
		t.Fatalf("cliConn.Ping: %v", err)
	}
	pongDeadline := time.Now().Add(500 * time.Millisecond)
	for cliH.wireBytes.Load() < 12 {
		if time.Now().After(pongDeadline) {
			close(releaseCompress)
			t.Fatalf("Pong did not arrive while stateless compression was parked (wireBytes=%d)", cliH.wireBytes.Load())
		}
		time.Sleep(2 * time.Millisecond)
	}

	// Now release bigPayload compression and verify it arrives intact too.
	close(releaseCompress)
	if serr := <-sendErrCh; serr != nil {
		t.Fatalf("big Send failed: %v", serr)
	}
	select {
	case got := <-cliH.msgs:
		if !bytes.Equal(got, bigPayload) {
			t.Fatalf("big payload mismatch: got %d bytes, want %d", len(got), len(bigPayload))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for compressed big payload")
	}
}

// TestCompressionMinSize verifies that outgoing messages smaller than
// CompressionMinSize bypass permessage-deflate (for both Send and SendPrepared,
// and under both stateless and KeepCompressionContext modes), while messages at
// or above CompressionMinSize are compressed normally.
func TestCompressionMinSize(t *testing.T) {
	// Validation checks.
	if _, err := (Options{EnableCompression: true, CompressionMinSize: -1}).resolve(); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("negative CompressionMinSize err = %v, want ErrInvalidOptions", err)
	}
	if _, err := (Options{EnableCompression: false, CompressionMinSize: 512}).resolve(); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("CompressionMinSize without EnableCompression err = %v, want ErrInvalidOptions", err)
	}

	for _, keepCtx := range []bool{false, true} {
		name := "stateless"
		if keepCtx {
			name = "keep_context"
		}
		t.Run(name, func(t *testing.T) {
			srvHub := &broadcastHubHandler{ready: make(chan struct{}), want: 1}
			_, addr := startPreparedTestServer(t, Options{
				Handler:                srvHub,
				EnableCompression:      true,
				CompressionLevel:       1,
				CompressionMinSize:     1024,
				KeepCompressionContext: keepCtx,
			})

			cliH := &compressObserverClient{
				opened: make(chan *Conn, 1),
				msgs:   make(chan []byte, 4),
			}
			dialer := NewDialer(Options{
				Handler:                cliH,
				EnableCompression:      true,
				CompressionMinSize:     1024,
				KeepCompressionContext: keepCtx,
			})
			defer func() { _ = dialer.Close(nil) }()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := dialer.Dial(ctx, "ws://"+addr+"/", nil); err != nil {
				t.Fatal(err)
			}
			<-cliH.opened
			<-srvHub.ready
			srvHub.mu.Lock()
			srvConn := srvHub.conns[0]
			srvHub.mu.Unlock()

			// Highly compressible 600B payload (< 1024B threshold): if compressed,
			// wire frame would be < 30 bytes; uncompressed wire frame is 604 bytes!
			small := bytes.Repeat([]byte("A"), 600)
			cliH.wireBytes.Store(0)
			if err := srvConn.Send(BinaryMessage, small); err != nil {
				t.Fatal(err)
			}
			gotSmall := <-cliH.msgs
			if !bytes.Equal(gotSmall, small) {
				t.Fatal("small payload mismatch")
			}
			if wb := cliH.wireBytes.Load(); wb < 600 {
				t.Fatalf("600B payload (< CompressionMinSize=1024) was compressed: wireBytes=%d, want >= 604", wb)
			}

			// PreparedMessage of 500B (< 1024B threshold) must also stay uncompressed!
			pmSmall, err := NewPreparedMessage(BinaryMessage, bytes.Repeat([]byte("B"), 500))
			if err != nil {
				t.Fatal(err)
			}
			defer pmSmall.Release()
			cliH.wireBytes.Store(0)
			if err := srvConn.SendPrepared(pmSmall); err != nil {
				t.Fatal(err)
			}
			if got := <-cliH.msgs; !bytes.Equal(got, bytes.Repeat([]byte("B"), 500)) {
				t.Fatal("prepared small payload mismatch")
			}
			if wb := cliH.wireBytes.Load(); wb < 500 {
				t.Fatalf("500B PreparedMessage (< CompressionMinSize=1024) was compressed: wireBytes=%d, want >= 504", wb)
			}

			// Highly compressible 2048B payload (>= 1024B threshold) MUST compress to << 200 bytes!
			large := bytes.Repeat([]byte("C"), 2048)
			cliH.wireBytes.Store(0)
			if err := srvConn.Send(BinaryMessage, large); err != nil {
				t.Fatal(err)
			}
			if got := <-cliH.msgs; !bytes.Equal(got, large) {
				t.Fatal("large payload mismatch")
			}
			if wb := cliH.wireBytes.Load(); wb >= 200 {
				t.Fatalf("2048B payload (>= CompressionMinSize=1024) was NOT compressed: wireBytes=%d, want < 200", wb)
			}
		})
	}
}

