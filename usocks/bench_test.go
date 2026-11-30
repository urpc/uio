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

package usocks

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/urpc/uio"
)

func BenchmarkSOCKS5RelayParallel(b *testing.B) {
	echoEv := &uio.Events{
		Handler: uio.FuncHandler{
			Read: func(c uio.Conn) error {
				_, err := c.WriteTo(c)
				return err
			},
		},
		AllowHalfOpen: true,
	}
	echoReady := make(chan struct{})
	echoEv.Hooks = uio.FuncHandler{Start: func(*uio.Events) { close(echoReady) }}
	go func() { _ = echoEv.Serve() }()
	<-echoReady
	echoLn, err := echoEv.Listen("tcp://127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = echoEv.Close(nil); _ = echoEv.Wait() }()

	srv := NewServer(Options{})
	go func() { _ = srv.Serve() }()
	var proxyAddr string
	deadline := time.Now().Add(5 * time.Second)
	for {
		ln, err := srv.Listen("tcp://127.0.0.1:0")
		if err == nil {
			proxyAddr = ln.Addr().String()
			break
		}
		if time.Now().After(deadline) {
			b.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	defer func() { _ = srv.Close(); _ = srv.Wait() }()

	target := echoLn.Addr().String()
	const size = 1024
	b.SetBytes(size)
	b.SetParallelism(4)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		c, err := DialSOCKS5(context.Background(), proxyAddr, target, nil)
		if err != nil {
			b.Error(err)
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(60 * time.Second))
		payload := make([]byte, size)
		echo := make([]byte, size)
		for pb.Next() {
			if _, err := c.Write(payload); err != nil {
				b.Error(err)
				return
			}
			if _, err := io.ReadFull(c, echo); err != nil {
				b.Error(err)
				return
			}
		}
	})
}
