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

package uhttp

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"testing"
)

// On a sync handler, ReceiveFile/SpliceTo fall back to a buffered copy.
func TestReceiveFileSyncFallback(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		var buf bytes.Buffer
		n, err := r.SpliceTo(&buf)
		if err != nil {
			w.WriteHeader(500)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", n))
		w.Write(buf.Bytes())
	})
	addr := startServer(t, h, Options{}) // sync (no AsyncHandlers)
	c, br := dial(t, addr)
	payload := "sync-fallback-body"
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(payload), payload)
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != payload {
		t.Fatalf("sync SpliceTo body = %q", body)
	}
}

func TestReceiveFileSyncFile(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		f, _ := os.CreateTemp("", "uhttp-sync-*")
		defer os.Remove(f.Name())
		defer f.Close()
		n, err := r.ReceiveFile(f)
		if err != nil {
			w.WriteHeader(500)
			return
		}
		f.Seek(0, 0)
		data, _ := io.ReadAll(f)
		w.Header().Set("Content-Length", fmt.Sprintf("%d", n))
		w.Write(data)
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	payload := "sync-file-receive"
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(payload), payload)
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != payload {
		t.Fatalf("sync ReceiveFile body = %q", body)
	}
}

func TestRequestHasBody(t *testing.T) {
	cases := []struct {
		cl      int64
		chunked bool
		want    bool
	}{
		{0, false, false},
		{5, false, true},
		{-1, true, true},
		{-1, false, false},
	}
	for _, c := range cases {
		r := Request{ContentLength: c.cl, Chunked: c.chunked}
		if r.hasBody() != c.want {
			t.Errorf("hasBody(CL=%d,chunked=%v)=%v", c.cl, c.chunked, r.hasBody())
		}
	}
}

func TestRequestContextDefault(t *testing.T) {
	var r Request
	if r.Context() == nil {
		t.Fatal("zero-value Context should default to Background")
	}
}

// A second zero-copy receive claim is refused (body already claimed).
func TestReceiveFileDoubleClaim(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		f, _ := os.CreateTemp("", "uhttp-claim-*")
		defer os.Remove(f.Name())
		defer f.Close()
		_, err1 := r.ReceiveFile(f)
		_, err2 := r.ReceiveFile(f) // already claimed
		if err1 != nil || err2 == nil {
			w.WriteHeader(500)
			fmt.Fprintf(w, "err1=%v err2=%v", err1, err2)
			return
		}
		w.Write([]byte("ok"))
	})
	addr := startServer(t, h, Options{AsyncHandlers: true})
	c, br := dial(t, addr)
	payload := "claim-body"
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(payload), payload)
	resp := readResp(t, br, "POST")
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "ok" {
		t.Fatalf("body = %q", body)
	}
}
