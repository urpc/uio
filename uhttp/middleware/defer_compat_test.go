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

package middleware_test

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/uhttp"
	"github.com/urpc/uio/uhttp/middleware"
)

// TestMiddlewareLoggerAndCompressSupportDeferredResponse reproduces M8: when a
// handler wrapped by middleware.Logger and middleware.Compress calls
// uhttp.Defer(w) and writes the response after ServeHTTP returns, the pooled
// wrappers must remain live until Deferred.Complete() runs rather than being
// reset and returned to sync.Pool while the deferred writer is in flight.
func TestMiddlewareLoggerAndCompressSupportDeferredResponse(t *testing.T) {
	var mu sync.Mutex
	var entries []middleware.LogEntry

	wantBody := bytes.Repeat([]byte("deferred-compressible-payload-"), 100)

	base := uhttp.HandlerFunc(func(w uhttp.ResponseWriter, _ *uhttp.Request) {
		d, err := uhttp.Defer(w)
		if err != nil {
			t.Errorf("Defer failed: %v", err)
			w.WriteHeader(uhttp.StatusInternalError)
			return
		}
		go func() {
			time.Sleep(15 * time.Millisecond)
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write(wantBody)
			d.Complete()
		}()
	})

	wrapped := middleware.Chain(
		base,
		middleware.Logger(func(e middleware.LogEntry) {
			mu.Lock()
			entries = append(entries, e)
			mu.Unlock()
		}),
		middleware.CompressWith(middleware.CompressConfig{MinSize: 64}),
	)

	srv := uhttp.NewServer(uhttp.Options{Handler: wrapped})
	started := make(chan struct{})
	srv.Events().Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(started) }}
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve() }()
	<-started
	t.Cleanup(func() {
		_ = srv.Close()
		<-serveDone
	})
	ln, err := srv.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	client := &http.Client{
		Transport: &http.Transport{DisableCompression: true},
		Timeout:   2 * time.Second,
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/defer", nil)
			req.Header.Set("Accept-Encoding", "gzip")
			resp, rerr := client.Do(req)
			if rerr != nil {
				t.Errorf("client.Do: %v", rerr)
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusCreated {
				t.Errorf("status = %d, want 201", resp.StatusCode)
				return
			}
			if resp.Header.Get("Content-Encoding") != "gzip" {
				t.Errorf("Content-Encoding = %q, want gzip", resp.Header.Get("Content-Encoding"))
				return
			}
			gr, gerr := gzip.NewReader(resp.Body)
			if gerr != nil {
				t.Errorf("gzip.NewReader: %v", gerr)
				return
			}
			got, _ := io.ReadAll(gr)
			_ = gr.Close()
			if !bytes.Equal(got, wantBody) {
				t.Errorf("decompressed len=%d, want %d", len(got), len(wantBody))
			}
		}()
	}
	wg.Wait()

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(entries)
		mu.Unlock()
		if n == 8 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(entries) != 8 {
		t.Fatalf("got %d log entries, want 8", len(entries))
	}
	for i, e := range entries {
		if e.Status != http.StatusCreated || e.BytesWritten <= 0 {
			t.Fatalf("entry[%d] = (status=%d, bytes=%d), want (201, >0)", i, e.Status, e.BytesWritten)
		}
	}
}
