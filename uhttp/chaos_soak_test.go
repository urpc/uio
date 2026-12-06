package uhttp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urpc/uio"
)

// TestChaosMixedWorkload runs a concurrent mixed workload combining keep-alive
// small requests, large chunked uploads/downloads, streaming Flush + deadlines,
// pre-declared and dynamic trailers, unread bodies (both <=256 KiB keep-alive
// drain and >256 KiB close), mid-stream disconnects, handler panics, and
// header/body timeouts. Set UHTTP_SOAK_DURATION (e.g. "2m") for extended soak
// testing with periodic RSS/heap/fd/goroutine telemetry.
func TestChaosMixedWorkload(t *testing.T) {
	dur := 2 * time.Second
	if raw := os.Getenv("UHTTP_SOAK_DURATION"); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil || parsed <= 0 {
			t.Fatalf("invalid UHTTP_SOAK_DURATION=%q: %v", raw, err)
		}
		dur = parsed
	}

	mux := NewServeMux()
	mux.HandleFunc("GET /small", func(w ResponseWriter, r *Request) {
		w.Header().Set("Content-Type", "text/plain")
		SetCookie(w, &http.Cookie{Name: "c", Value: "1", Path: "/"})
		u, _, ok := r.BasicAuth()
		_, _ = fmt.Fprintf(w, "ok:%s:%v:%d", r.QueryValue("k"), ok && u == "u", len(r.Cookies()))
	})
	mux.HandleFunc("POST /echo", func(w ResponseWriter, r *Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(body)
	})
	mux.HandleFunc("GET /stream", func(w ResponseWriter, _ *Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Trailer", "X-Stream-Done")
		for i := range 4 {
			if _, err := fmt.Fprintf(w, "data: chunk-%d\n\n", i); err != nil {
				return
			}
			if err := w.Flush(); err != nil {
				return
			}
		}
		w.Header().Set("X-Stream-Done", "yes")
		w.Header().Set(TrailerPrefix+"X-Dyn", "ok")
	})
	mux.HandleFunc("POST /reject-unread", func(w ResponseWriter, _ *Request) {
		// Leave body unread to exercise both <=256 KiB drain and >256 KiB close.
		Error(w, "unauthorized", StatusUnauthorized)
	})
	mux.HandleFunc("GET /panic", func(w ResponseWriter, r *Request) {
		if r.QueryValue("abort") == "1" {
			panic(ErrAbortHandler)
		}
		panic("chaos-handler-panic")
	})

	adaptMux := http.NewServeMux()
	adaptMux.HandleFunc("/adapt/dl", func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Now().Add(2 * time.Second))
		_ = rc.SetWriteDeadline(time.Now().Add(2 * time.Second))
		w.Header().Set(http.TrailerPrefix+"X-Ad", "1")
		_, _ = w.Write([]byte("adapted"))
	})
	mux.Handle("/adapt/{rest...}", AdaptHandler(adaptMux))

	origLogOut := log.Writer()
	log.SetOutput(io.Discard)
	defer log.SetOutput(origLogOut)

	fdBefore := openFDCount()
	srv := NewServer(Options{
		Handler:       mux,
		HeaderTimeout: 200 * time.Millisecond,
		BodyTimeout:   500 * time.Millisecond,
		IdleTimeout:   2 * time.Second,
		WriteTimeout:  2 * time.Second,
		MaxBodyBytes:  4 << 20,
	})
	serveErr := make(chan error, 1)
	started := make(chan struct{})
	prev := srv.Events().Hooks
	srv.Events().Hooks = uio.FuncHandler{
		Start: func(ev *uio.Events) {
			if prev != nil {
				prev.OnStart(ev)
			}
			close(started)
		},
		Stop: func(ev *uio.Events) {
			if prev != nil {
				prev.OnStop(ev)
			}
		},
	}
	go func() { serveErr <- srv.Serve() }()
	<-started
	ln, err := srv.Listen("tcp4://127.0.0.1:0")
	if err != nil {
		_ = srv.Close()
		<-serveErr
		t.Fatal(err)
	}
	addr := ln.Addr().String()

	ctx, cancel := context.WithTimeout(context.Background(), dur)
	defer cancel()

	var completed atomic.Int64
	var wg sync.WaitGroup

	// 1. Keep-alive small + adapted + streaming + trailer workers.
	authHdr := "Basic " + base64.StdEncoding.EncodeToString([]byte("u:p"))
	for worker := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			tr := &http.Transport{MaxIdleConnsPerHost: 4, DisableCompression: true}
			defer tr.CloseIdleConnections()
			client := &http.Client{Transport: tr, Timeout: 3 * time.Second}
			rng := rand.New(rand.NewPCG(uint64(id+1), 42))
			for ctx.Err() == nil {
				switch rng.IntN(4) {
				case 0:
					req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+addr+"/small?k=v1", nil)
					req.Header.Set("Authorization", authHdr)
					req.Header.Set("Cookie", "a=1; b=2;")
					resp, err := client.Do(req)
					if err == nil {
						b, _ := io.ReadAll(resp.Body)
						resp.Body.Close()
						if resp.StatusCode == 200 && string(b) == "ok:v1:true:2" {
							completed.Add(1)
						}
					}
				case 1:
					req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+addr+"/stream", nil)
					resp, err := client.Do(req)
					if err == nil {
						_, _ = io.ReadAll(resp.Body)
						resp.Body.Close()
						if resp.StatusCode == 200 && resp.Trailer.Get("X-Stream-Done") == "yes" && resp.Trailer.Get("X-Dyn") == "ok" {
							completed.Add(1)
						}
					}
				case 2:
					req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+addr+"/adapt/dl", nil)
					resp, err := client.Do(req)
					if err == nil {
						b, _ := io.ReadAll(resp.Body)
						resp.Body.Close()
						if resp.StatusCode == 200 && string(b) == "adapted" && resp.Trailer.Get("X-Ad") == "1" {
							completed.Add(1)
						}
					}
				case 3:
					size := 8192
					if rng.IntN(4) == 0 {
						size = 300 << 10 // >256 KiB forces close instead of drain
					}
					req, _ := http.NewRequestWithContext(ctx, "POST", "http://"+addr+"/reject-unread", bytes.NewReader(bytes.Repeat([]byte("u"), size)))
					resp, err := client.Do(req)
					if err == nil {
						_, _ = io.ReadAll(resp.Body)
						resp.Body.Close()
						if resp.StatusCode == 401 {
							completed.Add(1)
						}
					}
				}
			}
		}(worker)
	}

	// 2. Large chunked upload/download echo workers (exercises backpressure).
	for worker := range 2 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			tr := &http.Transport{MaxIdleConnsPerHost: 2, DisableCompression: true}
			defer tr.CloseIdleConnections()
			client := &http.Client{Transport: tr, Timeout: 3 * time.Second}
			payload := bytes.Repeat([]byte{byte('a' + id)}, 96<<10)
			for ctx.Err() == nil {
				req, _ := http.NewRequestWithContext(ctx, "POST", "http://"+addr+"/echo", bytes.NewReader(payload))
				req.ContentLength = -1 // chunked upload
				resp, err := client.Do(req)
				if err == nil {
					b, rerr := io.ReadAll(resp.Body)
					resp.Body.Close()
					if rerr == nil && resp.StatusCode == 200 && bytes.Equal(b, payload) {
						completed.Add(1)
					}
				}
			}
		}(worker)
	}

	// 3. Chaos worker: mid-head disconnects, mid-body disconnects, panics, slow headers.
	wg.Add(1)
	go func() {
		defer wg.Done()
		rng := rand.New(rand.NewPCG(99, 77))
		for ctx.Err() == nil {
			c, err := net.DialTimeout("tcp", addr, time.Second)
			if err != nil {
				time.Sleep(5 * time.Millisecond)
				continue
			}
			switch rng.IntN(4) {
			case 0: // truncated head + abrupt close
				_, _ = io.WriteString(c, "GET /small HTTP/1.1\r\nHost: x\r\nX-Cut:")
				_ = c.Close()
			case 1: // mid-body disconnect on chunked POST
				_, _ = io.WriteString(c, "POST /echo HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n100\r\npartial")
				_ = c.Close()
			case 2: // handler panic (both ErrAbortHandler and arbitrary panic)
				p := "/panic?abort=1"
				if rng.IntN(2) == 0 {
					p = "/panic"
				}
				_, _ = fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: x\r\n\r\n", p)
				_ = c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
				_, _ = bufio.NewReader(c).ReadByte()
				_ = c.Close()
			case 3: // slow header hitting HeaderTimeout
				_, _ = io.WriteString(c, "GET /small HTTP/1.1\r\n")
				_ = c.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
				_, _ = io.Copy(io.Discard, c)
				_ = c.Close()
			}
		}
	}()

	// Periodic telemetry during extended soak runs.
	if dur >= 10*time.Second {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ticker := time.NewTicker(5 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					var ms runtime.MemStats
					runtime.ReadMemStats(&ms)
					st := srv.Stats()
					t.Logf("soak: completed=%d active=%d totalReqs=%d goroutines=%d heapInuse=%dMiB fds=%d",
						completed.Load(), st.ActiveConns, st.TotalRequests, runtime.NumGoroutine(), ms.HeapInuse>>20, openFDCount())
				}
			}
		}()
	}

	wg.Wait()

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutCancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	<-serveErr

	if st := srv.Stats(); st.ActiveConns != 0 {
		t.Fatalf("ActiveConns after Shutdown = %d, want 0", st.ActiveConns)
	}
	if completed.Load() == 0 {
		t.Fatal("expected positive completed request count")
	}
	if fdBefore > 0 {
		// Allow brief GC/close settling before checking fd delta.
		deadline := time.Now().Add(time.Second)
		for {
			fdAfter := openFDCount()
			if fdAfter <= fdBefore+4 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("possible fd leak: before=%d after=%d", fdBefore, fdAfter)
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
}

func openFDCount() int {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return -1
	}
	return len(entries)
}
