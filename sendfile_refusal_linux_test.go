//go:build linux && !stdio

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
	"syscall"
	"testing"
)

// appendOnly makes the connection's socket refuse sendfile(2) on Linux — the
// kernel's split of a file into a socket answers EINVAL for one opened
// O_APPEND — while send(2) goes on working.
func appendOnly(c Conn) {
	fd := int(socketOfConn(c).fd)
	flags, _, _ := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFL, 0)
	_, _, _ = syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_SETFL, flags|syscall.O_APPEND)
}


// A file that cannot be read fails the SendFile before it is queued, whether
// or not something else is queued, and the connection outlives it.
func TestSendFileOfAnUnreadableFileFailsTheCallOnly(t *testing.T) {
	path, _ := writeTestFile(t, "wronly", 1<<20)
	first, second := make(chan error, 1), make(chan error, 1)
	got := servePair(t, &Events{}, 16<<10, func(c Conn) {
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			t.Error(err)
			return
		}
		defer f.Close()
		awaitOpened(c)
		n, err := SendFile(c, f, 0, -1)
		if n != 0 {
			t.Errorf("SendFile of a write-only file reported %d bytes", n)
		}
		first <- err
		// A range behind queued output takes the queue path.
		_, _ = c.Write(bytes.Repeat([]byte{'Q'}, 64<<10))
		n, err = SendFile(c, f, 0, -1)
		if n != 0 {
			t.Errorf("queued SendFile of a write-only file reported %d bytes", n)
		}
		second <- err
		_ = c.Close()
	}, func(cli net.Conn) []byte {
		b, _ := io.ReadAll(cli)
		return b
	})
	if err := <-first; err == nil {
		t.Fatal("SendFile of a write-only file succeeded on an empty queue")
	}
	if err := <-second; err == nil {
		t.Fatal("SendFile of a write-only file succeeded behind queued output")
	}
	if len(got) != 64<<10 || !bytes.Equal(got, bytes.Repeat([]byte{'Q'}, 64<<10)) {
		t.Fatalf("the peer got %d bytes, want only the write before the failed SendFiles", len(got))
	}
}

// When sendfile(2) refuses the socket with EINVAL (O_APPEND on Linux), both
// direct SendFile (empty queue) and queued SendFile (behind pending bytes)
// transparently fall back to Pread+Send via sendFileReads and deliver the
// complete file intact.
func TestSendFileFallsBackToReadsWhenSendfileRefused(t *testing.T) {
	const size = 256 << 10
	path, data := writeTestFile(t, "fallback-reads", size)
	prefix := bytes.Repeat([]byte{'P'}, 64<<10)

	got := servePair(t, &Events{}, 16<<10, func(c Conn) {
		awaitOpened(c)
		appendOnly(c)

		f1, err := os.Open(path)
		if err != nil {
			t.Error(err)
			return
		}
		defer f1.Close()
		// 1. Empty queue -> sendFileDirect hits EINVAL -> queueRangeFirst(Reads=true) -> sendFileReads.
		if n, err := SendFile(c, f1, 0, size); err != nil || n != size {
			t.Errorf("direct fallback SendFile = (%d, %v)", n, err)
			return
		}
		// 2. Behind queued bytes -> queueRange -> sendQueuedFiles hits EINVAL -> seg.reads=true -> sendFileReads.
		if _, err := c.Write(prefix); err != nil {
			t.Errorf("Write prefix: %v", err)
			return
		}
		if n, err := SendFile(c, f1, 0, size); err != nil || n != size {
			t.Errorf("queued fallback SendFile = (%d, %v)", n, err)
			return
		}
		_ = c.Close()
	}, func(cli net.Conn) []byte {
		b, _ := io.ReadAll(cli)
		return b
	})

	var want bytes.Buffer
	want.Write(data)
	want.Write(prefix)
	want.Write(data)
	if !bytes.Equal(got, want.Bytes()) {
		t.Fatalf("got %d bytes, want %d bytes", len(got), want.Len())
	}
}
