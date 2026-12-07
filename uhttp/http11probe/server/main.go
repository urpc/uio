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

// Target HTTP/1.1 server for the Http11Probe RFC 9110 / RFC 9112 conformance
// suite (https://github.com/http-arena/Http11Probe).
package main

import (
	"bytes"
	"errors"
	"flag"
	"io"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/urpc/uio/uhttp"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:19702", "listen address")
	flag.Parse()

	srv := uhttp.NewServer(uhttp.Options{
		Handler: uhttp.HandlerFunc(handle),
		Pollers: 4,
	})

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		_ = srv.Close()
	}()

	if err := srv.Serve(*addr); err != nil {
		log.Fatal(err)
	}
}

func handle(w uhttp.ResponseWriter, r *uhttp.Request) {
	switch string(r.URI.Path) {
	case "/echo":
		var buf bytes.Buffer
		for k, v := range r.Header.All() {
			buf.Write(k)
			buf.WriteString(": ")
			buf.Write(v)
			buf.WriteByte('\n')
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write(buf.Bytes())
	case "/cookie":
		var buf bytes.Buffer
		for _, c := range r.Cookies() {
			buf.WriteString(c.Name)
			buf.WriteByte('=')
			buf.WriteString(c.Value)
			buf.WriteByte('\n')
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write(buf.Bytes())
	default:
		if r.Method == uhttp.MethodPost {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				switch {
				case errors.Is(err, uhttp.ErrBodyTooLarge):
					w.WriteHeader(uhttp.StatusContentTooLarge)
				case errors.Is(err, uhttp.ErrBodyTimeout):
					w.WriteHeader(uhttp.StatusRequestTimeout)
				default:
					w.WriteHeader(uhttp.StatusBadRequest)
				}
				return
			}
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write(body)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.WriteString("OK")
	}
}
