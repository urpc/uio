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
	"net"
	"sync/atomic"
	"testing"
	"time"
)

type funcTask struct {
	run func()
	key uint32
}

func (t *funcTask) RunTask()         { t.run() }
func (t *funcTask) ShardKey() uint32 { return t.key }

// serveOneConn starts a server and returns one accepted connection's Conn.
func serveOneConn(t *testing.T) (Conn, func()) {
	t.Helper()
	connCh := make(chan Conn, 1)
	ev := &Events{Handler: FuncHandler{
		Open: func(c Conn) { connCh <- c },
		Read: func(c Conn) error { _, _ = c.Discard(-1); return nil },
	}}
	go func() { _ = ev.Serve() }()
	var addr string
	deadline := time.Now().Add(5 * time.Second)
	for {
		ln, err := ev.Listen("tcp://127.0.0.1:0")
		if err == nil {
			addr = ln.Addr().String()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case sc := <-connCh:
		return sc, func() { _ = c.Close(); _ = ev.Close(nil); _ = ev.Wait() }
	case <-time.After(5 * time.Second):
		t.Fatal("no connection")
		return nil, nil
	}
}

// NewExecutor runs application tasks off the connection's turn.
func TestNewExecutorRunsOffTurn(t *testing.T) {
	conn, cleanup := serveOneConn(t)
	defer cleanup()
	exec := NewExecutor(2)
	onTurn := make(chan bool, 1)
	if !exec.Submit(&funcTask{run: func() { onTurn <- connInOwnTurn(conn) }}) {
		t.Fatal("Submit refused")
	}
	select {
	case got := <-onTurn:
		if got {
			t.Fatal("NewExecutor task ran on the connection's turn")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("task did not run")
	}
}

// SubmitBatch runs every task exactly once.
func TestNewExecutorSubmitBatch(t *testing.T) {
	exec := NewExecutor(2)
	var n atomic.Int32
	tasks := make([]IOTask, 50)
	for i := range tasks {
		tasks[i] = &funcTask{run: func() { n.Add(1) }, key: uint32(i)}
	}
	if got := exec.SubmitBatch(tasks); got != len(tasks) {
		t.Fatalf("SubmitBatch accepted %d, want %d", got, len(tasks))
	}
	deadline := time.Now().Add(5 * time.Second)
	for n.Load() < int32(len(tasks)) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := n.Load(); got != int32(len(tasks)) {
		t.Fatalf("ran %d tasks, want %d", got, len(tasks))
	}
}

// A connection's Read callback runs on its own turn.
func TestConnectionTurnStaysOnTurn(t *testing.T) {
	var checked atomic.Bool
	ev := &Events{Handler: FuncHandler{
		Read: func(c Conn) error {
			if !connInOwnTurn(c) {
				t.Error("connection turn ran off its own turn")
			}
			checked.Store(true)
			_ = c.Close()
			return nil
		},
	}}
	go func() { _ = ev.Serve() }()
	defer func() { _ = ev.Close(nil); _ = ev.Wait() }()
	var addr string
	deadline := time.Now().Add(5 * time.Second)
	for {
		ln, err := ev.Listen("tcp://127.0.0.1:0")
		if err == nil {
			addr = ln.Addr().String()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = c.Write([]byte("x"))
	deadline = time.Now().Add(3 * time.Second)
	for !checked.Load() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !checked.Load() {
		t.Fatal("connection turn did not run")
	}
}
func connInOwnTurn(c Conn) bool {
	ot, ok := c.(interface{ InOwnTurn() bool })
	return ok && ot.InOwnTurn()
}
