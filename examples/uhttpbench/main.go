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

// Command uhttpbench runs a uhttp server for load testing (wrk) with a pprof
// endpoint. It serves a fixed-size payload on every request.
//
//	go run ./uhttpbench -addr :8080 -pprof :6060 -size 128
//	wrk -t8 -c256 -d30s http://127.0.0.1:8080/
//	go tool pprof http://127.0.0.1:6060/debug/pprof/profile?seconds=20
package main

import (
	"bytes"
	"flag"
	"fmt"
	"log"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"syscall"

	"github.com/urpc/uio"
	"github.com/urpc/uio/uhttp"
)

func main() {
	addr := flag.String("addr", ":8080", "uhttp listen address")
	pprofAddr := flag.String("pprof", ":6060", "pprof listen address (empty disables)")
	size := flag.Int("size", 128, "response body size in bytes")
	async := flag.Bool("async", false, "use async handler dispatch")
	pollers := flag.Int("pollers", 0, "uio pollers (0 = adaptive)")
	buf := flag.Int("buf", 0, "socket read buffer size (0 = uio default 4096)")
	flag.Parse()

	payload := bytes.Repeat([]byte("x"), *size)
	cl := fmt.Sprintf("%d", len(payload))
	h := uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		w.Header().Set("Content-Length", cl)
		w.Write(payload)
	})

	var exec uio.Executor
	if *async {
		exec = uio.NewExecutor(0)
	}
	srv := uhttp.NewServer(uhttp.Options{Handler: h, Executor: exec})
	if *pollers > 0 {
		srv.Events().Pollers = *pollers
	}
	if *buf > 0 {
		srv.Events().ReadBufferSize = *buf
	}

	if *pprofAddr != "" {
		go func() { log.Println(http.ListenAndServe(*pprofAddr, nil)) }()
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() { <-sig; _ = srv.Close() }()

	fmt.Printf("uhttpbench listening on %s (size=%d async=%v pprof=%s)\n", *addr, *size, *async, *pprofAddr)
	if err := srv.Serve("tcp://" + *addr); err != nil {
		fmt.Println("server exited:", err)
		os.Exit(1)
	}
	_ = srv.Wait()
}