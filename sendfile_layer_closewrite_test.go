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

package uio

import (
	"bytes"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestLayeredSendFileConcurrentCloseWriteDeliversWholeFile reproduces H5: when
// queueFileRange admitted a file range on a layered connection and CloseWrite
// arrived concurrently before fq.pending was incremented, CloseWrite saw
// writers==0 && queuedFileBytes()==0 and immediately closed the lower write
// half, truncating/dropping the admitted file range.
func TestLayeredSendFileConcurrentCloseWriteDeliversWholeFile(t *testing.T) {
	want := bytes.Repeat([]byte("layered-sendfile-closewrite!"), 3000) // ~84 KiB > 16 KiB inline threshold
	path := filepath.Join(t.TempDir(), "file.bin")
	if err := os.WriteFile(path, want, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	connCh := make(chan Conn, 1)
	ev := &Events{AllowHalfOpen: true}
	started := make(chan struct{})
	ev.Hooks = FuncHandler{Start: func(*Events) { close(started) }}
	ev.Handler = FuncHandler{
		Open: func(c Conn) { connCh <- c },
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- ev.Serve() }()
	<-started
	t.Cleanup(func() {
		_ = ev.Close(nil)
		<-serveDone
	})

	ln, err := ev.Listen("127.0.0.1:0", WithLayers(PassThroughLayer))
	if err != nil {
		t.Fatal(err)
	}
	cli, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	_ = cli.SetDeadline(time.Now().Add(5 * time.Second))

	srvConn := <-connCh

	cwDone := make(chan error, 1)
	hookFn := func() {
		go func() {
			cwDone <- srvConn.CloseWrite()
		}()
		// Give CloseWrite time to run markWriteShut + shutDown while queueFileRange is inside the window.
		time.Sleep(25 * time.Millisecond)
	}
	testHookLayerQueueFileAdmitted.Store(&hookFn)
	defer testHookLayerQueueFileAdmitted.Store(nil)

	n, err := SendFile(srvConn, f, 0, int64(len(want)))
	if err != nil || n != int64(len(want)) {
		t.Fatalf("SendFile = (%d, %v), want (%d, nil)", n, err, len(want))
	}
	if err := <-cwDone; err != nil {
		t.Fatalf("CloseWrite = %v, want nil", err)
	}

	got, err := io.ReadAll(cli)
	if err != nil {
		t.Fatalf("client ReadAll: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("client received %d bytes, want %d bytes", len(got), len(want))
	}
}
