package blockio_test

import (
	"bytes"
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/blockio"
)

// TestHalfOpenConcurrentPeerEOFAndWrite exercises off-turn Write and
// WriteOwnedContext while the peer sends data + FIN on an AllowHalfOpen
// connection, verifying that blockio never races with turn-owned inbound state.
func TestHalfOpenConcurrentPeerEOFAndWrite(t *testing.T) {
	accepted := make(chan *blockio.Conn, 1)
	srvEv := &uio.Events{
		AllowHalfOpen:       true,
		MaxOutboundBuffered: 16 << 10,
		Handler: &blockio.Handler{
			Accept: func(c *blockio.Conn) { accepted <- c },
		},
	}
	started := make(chan struct{})
	srvEv.Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(started) }}
	srvErr := make(chan error, 1)
	go func() { srvErr <- srvEv.Serve() }()
	<-started
	defer func() { _ = srvEv.Close(nil); <-srvErr }()
	ln, err := srvEv.Listen("tcp4://127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	cliEv := &uio.Events{
		AllowHalfOpen: true,
		Handler:       &blockio.Handler{},
	}
	cliStarted := make(chan struct{})
	cliEv.Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(cliStarted) }}
	cliErr := make(chan error, 1)
	go func() { cliErr <- cliEv.Serve() }()
	<-cliStarted
	defer func() { _ = cliEv.Close(nil); <-cliErr }()

	addr := ln.Addr().String()
	cli, err := blockio.Dial(context.Background(), cliEv, "tcp4://"+addr)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	srv := <-accepted
	defer srv.Close()

	// Client sends data then half-closes its write side so server's readEOF is
	// set while inbound bytes remain buffered and concurrent writes hit overflow.
	inPayload := bytes.Repeat([]byte("i"), 32<<10)
	if _, err := cli.Write(inPayload); err != nil {
		t.Fatal(err)
	}
	if err := cli.CloseWrite(); err != nil {
		t.Fatal(err)
	}

	outChunk := bytes.Repeat([]byte("o"), 8<<10)
	const writes = 8
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		got, err := io.ReadAll(srv)
		if err != nil || !bytes.Equal(got, inPayload) {
			t.Errorf("server ReadAll: len=%d err=%v", len(got), err)
		}
	}()
	go func() {
		defer wg.Done()
		for i := range writes {
			if i%2 == 0 {
				if _, err := srv.Write(outChunk); err != nil {
					t.Errorf("srv.Write %d: %v", i, err)
					return
				}
			} else {
				buf := uio.AcquireBuffer(len(outChunk))
				_, _ = buf.Write(outChunk)
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				_, err := srv.WriteOwnedContext(ctx, buf)
				cancel()
				if err != nil {
					t.Errorf("srv.WriteOwnedContext %d: %v", i, err)
					return
				}
			}
		}
		_ = srv.CloseWrite()
	}()
	go func() {
		defer wg.Done()
		got, err := io.ReadAll(cli)
		if err != nil || len(got) != writes*len(outChunk) {
			t.Errorf("client ReadAll: len=%d want=%d err=%v", len(got), writes*len(outChunk), err)
		}
	}()
	wg.Wait()
}
