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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"strings"
	"testing"
	"time"
)

func buildTestMultipart(t *testing.T, fn func(*multipart.Writer)) (contentType string, body []byte) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	fn(w)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return w.FormDataContentType(), buf.Bytes()
}

func addFormFileWithType(t *testing.T, w *multipart.Writer, field, filename, contentType string, data []byte) {
	t.Helper()
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, field, filename))
	if contentType != "" {
		h.Set("Content-Type", contentType)
	}
	part, err := w.CreatePart(h)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatal(err)
	}
}

// blockingTailReader serves prefix bytes and then blocks until released, used
// to prove early break/return/limit-rejection/panic never drain unread tail.
type blockingTailReader struct {
	prefix []byte
	pos    int
	unblock chan struct{}
	blocked chan struct{}
}

func (r *blockingTailReader) Read(p []byte) (int, error) {
	if r.pos < len(r.prefix) {
		n := copy(p, r.prefix[r.pos:])
		r.pos += n
		return n, nil
	}
	select {
	case r.blocked <- struct{}{}:
	default:
	}
	<-r.unblock
	return 0, io.EOF
}

func TestNewMultipartStreamValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		ct   string
		want error
	}{
		{"empty", "", ErrNotMultipart},
		{"json", "application/json", ErrNotMultipart},
		{"malformed", "multipart/form-data; ===bad", ErrNotMultipart},
		{"missing boundary", "multipart/form-data", ErrMissingBoundary},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewMultipartStream(tc.ct, strings.NewReader(""), MultipartLimits{}); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}

	// Failed Request.MultipartStream must not claim the body.
	var req Request
	req.Header.Set("Content-Type", "application/json")
	req.Body = strings.NewReader(`{}`)
	if _, err := req.MultipartStream(MultipartLimits{}); !errors.Is(err, ErrNotMultipart) {
		t.Fatalf("err = %v, want ErrNotMultipart", err)
	}
	if req.bodyClaim {
		t.Fatal("failed MultipartStream claimed request body")
	}

	// multipart/mixed is accepted.
	if ms, err := NewMultipartStream("multipart/mixed; boundary=abc", strings.NewReader("--abc--\r\n"), MultipartLimits{}); err != nil {
		t.Fatalf("multipart/mixed rejected: %v", err)
	} else {
		for _, ferr := range ms.Files() {
			if ferr != nil {
				t.Fatalf("unexpected iter err: %v", ferr)
			}
		}
	}
}

func TestMultipartStreamRejectsEmptyGarbageAndMissingCloseBoundary(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"empty body", ""},
		{"garbage without boundary", "not multipart at all"},
		{"missing closing dashes", "--b\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\nval\r\n--b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms, err := NewMultipartStream("multipart/form-data; boundary=b", strings.NewReader(tc.body), MultipartLimits{})
			if err != nil {
				t.Fatal(err)
			}
			var gotErr error
			for file, err := range ms.Files() {
				if err != nil {
					gotErr = err
					break
				}
				_, _ = io.Copy(io.Discard, file)
			}
			if gotErr == nil {
				t.Fatalf("%s: expected error from Files(), got nil", tc.name)
			}
		})
	}
}

func TestMultipartStreamMultiFileAndIncrementalFields(t *testing.T) {
	ct, body := buildTestMultipart(t, func(w *multipart.Writer) {
		_ = w.WriteField("dir", "photos/2026")
		_ = w.WriteField("tag", "summer")
		addFormFileWithType(t, w, "files", "a.png", "image/png", []byte("PNG-DATA-1"))
		_ = w.WriteField("tag", "vacation")
		addFormFileWithType(t, w, "files", "b.jpg", "image/jpeg", []byte("JPG-DATA-2222"))
		_ = w.WriteField("remark", "trailing-meta")
	})

	ms, err := NewMultipartStream(ct, bytes.NewReader(body), MultipartLimits{})
	if err != nil {
		t.Fatal(err)
	}

	type gotFile struct {
		index       int
		formName    string
		fileName    string
		contentType string
		data        string
		bytesRead   int64
		dirAtYield  string
		tagsAtYield int
	}
	var got []gotFile
	var retained *FilePart

	for file, err := range ms.Files() {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		data, err := io.ReadAll(file)
		if err != nil {
			t.Fatalf("read file %s: %v", file.FileName, err)
		}
		got = append(got, gotFile{
			index:       file.Index,
			formName:    file.FormName,
			fileName:    file.FileName,
			contentType: file.ContentType,
			data:        string(data),
			bytesRead:   file.BytesRead(),
			dirAtYield:  ms.Fields().Get("dir"),
			tagsAtYield: len(ms.Fields()["tag"]),
		})
		retained = file
	}

	if len(got) != 2 {
		t.Fatalf("files = %d, want 2", len(got))
	}
	if got[0].index != 0 || got[0].formName != "files" || got[0].fileName != "a.png" ||
		got[0].contentType != "image/png" || got[0].data != "PNG-DATA-1" || got[0].bytesRead != 10 ||
		got[0].dirAtYield != "photos/2026" || got[0].tagsAtYield != 1 {
		t.Fatalf("file[0] = %+v", got[0])
	}
	if got[1].index != 1 || got[1].fileName != "b.jpg" || got[1].contentType != "image/jpeg" ||
		got[1].data != "JPG-DATA-2222" || got[1].bytesRead != 13 || got[1].tagsAtYield != 2 {
		t.Fatalf("file[1] = %+v", got[1])
	}
	if ms.Fields().Get("remark") != "trailing-meta" {
		t.Fatalf("trailing remark = %q, want trailing-meta", ms.Fields().Get("remark"))
	}

	// Reading a FilePart retained past its iteration fails with io.ErrClosedPipe.
	if _, err := retained.Read(make([]byte, 4)); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("read after iteration = %v, want io.ErrClosedPipe", err)
	}

	// Second Files() call reports ErrUnsupported.
	var secondErr error
	for _, err := range ms.Files() {
		secondErr = err
	}
	if !errors.Is(secondErr, ErrUnsupported) {
		t.Fatalf("second Files() err = %v, want ErrUnsupported", secondErr)
	}
}

func TestMultipartStreamPartialReadSkipAndEarlyBreak(t *testing.T) {
	ct, body := buildTestMultipart(t, func(w *multipart.Writer) {
		addFormFileWithType(t, w, "f", "skip.bin", "application/octet-stream", bytes.Repeat([]byte("A"), 8192))
		addFormFileWithType(t, w, "f", "keep.txt", "text/plain", []byte("hello"))
		addFormFileWithType(t, w, "f", "third.txt", "text/plain", []byte("ignored"))
	})

	ms, err := NewMultipartStream(ct, bytes.NewReader(body), MultipartLimits{})
	if err != nil {
		t.Fatal(err)
	}

	var kept string
	for file, err := range ms.Files() {
		if err != nil {
			t.Fatal(err)
		}
		if file.Index == 0 {
			// Sniff only 4 bytes and skip the rest of the file.
			var head [4]byte
			if _, err := io.ReadFull(file, head[:]); err != nil {
				t.Fatal(err)
			}
			continue
		}
		data, err := io.ReadAll(file)
		if err != nil {
			t.Fatal(err)
		}
		kept = string(data)
		break
	}
	if kept != "hello" {
		t.Fatalf("kept = %q, want hello", kept)
	}
}

func TestMultipartStreamEarlyBreakAndPanicDoNotDrainWire(t *testing.T) {
	headerPrefix := "--b\r\nContent-Disposition: form-data; name=\"f\"; filename=\"huge.bin\"\r\n\r\nhello"

	t.Run("early break", func(t *testing.T) {
		r := &blockingTailReader{prefix: []byte(headerPrefix), unblock: make(chan struct{}), blocked: make(chan struct{}, 1)}
		defer close(r.unblock)

		ms, err := NewMultipartStream("multipart/form-data; boundary=b", r, MultipartLimits{})
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			for file, err := range ms.Files() {
				if err != nil {
					t.Errorf("unexpected err: %v", err)
					return
				}
				var sniff [2]byte
				_, _ = io.ReadFull(file, sniff[:])
				break
			}
		}()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("early break blocked draining unread file bytes")
		}
	})

	t.Run("panic in loop", func(t *testing.T) {
		r := &blockingTailReader{prefix: []byte(headerPrefix), unblock: make(chan struct{}), blocked: make(chan struct{}, 1)}
		defer close(r.unblock)

		ms, err := NewMultipartStream("multipart/form-data; boundary=b", r, MultipartLimits{})
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan any, 1)
		go func() {
			defer func() { done <- recover() }()
			for _, err := range ms.Files() {
				if err != nil {
					t.Errorf("unexpected err: %v", err)
					return
				}
				panic("boom")
			}
		}()
		select {
		case p := <-done:
			if p != "boom" {
				t.Fatalf("recovered = %v, want boom", p)
			}
		case <-time.After(time.Second):
			t.Fatal("panic unwinding blocked draining unread file bytes")
		}
	})
}

func TestMultipartStreamLimits(t *testing.T) {
	t.Run("MaxFileBytes exact and overflow", func(t *testing.T) {
		ct, body := buildTestMultipart(t, func(w *multipart.Writer) {
			addFormFileWithType(t, w, "f", "exact.bin", "", []byte("12345"))
			addFormFileWithType(t, w, "f", "over.bin", "", []byte("123456"))
		})
		ms, err := NewMultipartStream(ct, bytes.NewReader(body), MultipartLimits{MaxFileBytes: 5})
		if err != nil {
			t.Fatal(err)
		}
		var sawOverflow bool
		for file, err := range ms.Files() {
			if err != nil {
				t.Fatal(err)
			}
			data, rerr := io.ReadAll(file)
			if file.Index == 0 {
				if rerr != nil || string(data) != "12345" || file.BytesRead() != 5 {
					t.Fatalf("exact file: data=%q read=%d err=%v", data, file.BytesRead(), rerr)
				}
			} else {
				if !errors.Is(rerr, ErrFileTooLarge) || len(data) != 5 || file.BytesRead() != 5 {
					t.Fatalf("overflow file: len=%d read=%d err=%v, want ErrFileTooLarge", len(data), file.BytesRead(), rerr)
				}
				sawOverflow = true
				break
			}
		}
		if !sawOverflow {
			t.Fatal("did not observe ErrFileTooLarge")
		}
	})

	t.Run("skipped file still enforces MaxFileBytes", func(t *testing.T) {
		ct, body := buildTestMultipart(t, func(w *multipart.Writer) {
			addFormFileWithType(t, w, "f", "huge-skip.bin", "", bytes.Repeat([]byte("X"), 1024))
			addFormFileWithType(t, w, "f", "next.bin", "", []byte("ok"))
		})
		ms, err := NewMultipartStream(ct, bytes.NewReader(body), MultipartLimits{MaxFileBytes: 64})
		if err != nil {
			t.Fatal(err)
		}
		var gotErr error
		for file, err := range ms.Files() {
			if err != nil {
				gotErr = err
				break
			}
			if file.Index == 0 {
				continue // skip without reading; drain must still enforce MaxFileBytes
			}
			t.Fatal("should not have reached second file after oversized skipped file")
		}
		if !errors.Is(gotErr, ErrFileTooLarge) {
			t.Fatalf("err = %v, want ErrFileTooLarge", gotErr)
		}
	})

	t.Run("MaxFiles", func(t *testing.T) {
		ct, body := buildTestMultipart(t, func(w *multipart.Writer) {
			addFormFileWithType(t, w, "f", "1.bin", "", []byte("a"))
			addFormFileWithType(t, w, "f", "2.bin", "", []byte("b"))
		})
		ms, err := NewMultipartStream(ct, bytes.NewReader(body), MultipartLimits{MaxFiles: 1})
		if err != nil {
			t.Fatal(err)
		}
		var gotErr error
		count := 0
		for file, err := range ms.Files() {
			if err != nil {
				gotErr = err
				break
			}
			count++
			_, _ = io.Copy(io.Discard, file)
		}
		if count != 1 || !errors.Is(gotErr, ErrTooManyFiles) {
			t.Fatalf("count=%d err=%v, want 1 / ErrTooManyFiles", count, gotErr)
		}
	})

	t.Run("MaxFieldBytes including trailing field and field name", func(t *testing.T) {
		ct, body := buildTestMultipart(t, func(w *multipart.Writer) {
			_ = w.WriteField("ok", "12") // len("ok")+len("12") == 4
			addFormFileWithType(t, w, "f", "a.bin", "", []byte("x"))
			_ = w.WriteField("k", "1234") // len("k")+len("1234") == 5 > 4
		})
		ms, err := NewMultipartStream(ct, bytes.NewReader(body), MultipartLimits{MaxFieldBytes: 4})
		if err != nil {
			t.Fatal(err)
		}
		var gotErr error
		for file, err := range ms.Files() {
			if err != nil {
				gotErr = err
				break
			}
			_, _ = io.Copy(io.Discard, file)
		}
		if !errors.Is(gotErr, ErrFieldTooLarge) {
			t.Fatalf("trailing field err = %v, want ErrFieldTooLarge", gotErr)
		}
	})

	t.Run("MaxFields counts unnamed parts against DoS", func(t *testing.T) {
		raw := "--b\r\n\r\n1\r\n--b\r\n\r\n2\r\n--b\r\n\r\n3\r\n--b--\r\n"
		ms, err := NewMultipartStream("multipart/form-data; boundary=b", strings.NewReader(raw), MultipartLimits{MaxFields: 2})
		if err != nil {
			t.Fatal(err)
		}
		var gotErr error
		for _, err := range ms.Files() {
			gotErr = err
		}
		if !errors.Is(gotErr, ErrTooManyFields) {
			t.Fatalf("unnamed parts err = %v, want ErrTooManyFields", gotErr)
		}
	})

	t.Run("MaxBodyBytes fails before yielding when NextPart prefetch trips limit", func(t *testing.T) {
		ct, body := buildTestMultipart(t, func(w *multipart.Writer) {
			addFormFileWithType(t, w, "f", "big.bin", "", bytes.Repeat([]byte("Z"), 4096))
		})
		ms, err := NewMultipartStream(ct, bytes.NewReader(body), MultipartLimits{MaxBodyBytes: 512})
		if err != nil {
			t.Fatal(err)
		}
		yieldedFile := false
		var gotErr error
		for file, err := range ms.Files() {
			if err != nil {
				gotErr = err
				break
			}
			yieldedFile = true
			if _, rerr := io.Copy(io.Discard, file); rerr != nil {
				gotErr = rerr
				break
			}
		}
		if yieldedFile || !errors.Is(gotErr, ErrBodyTooLarge) {
			t.Fatalf("yieldedFile=%v err=%v, want false / ErrBodyTooLarge", yieldedFile, gotErr)
		}
	})

	t.Run("MaxInt64 limits do not overflow or panic", func(t *testing.T) {
		ct, body := buildTestMultipart(t, func(w *multipart.Writer) {
			_ = w.WriteField("k", "val")
			addFormFileWithType(t, w, "f", "a.bin", "", []byte("payload"))
		})
		ms, err := NewMultipartStream(ct, bytes.NewReader(body), MultipartLimits{
			MaxBodyBytes:  math.MaxInt64,
			MaxFileBytes:  math.MaxInt64,
			MaxFieldBytes: math.MaxInt64,
		})
		if err != nil {
			t.Fatal(err)
		}
		var got string
		for file, err := range ms.Files() {
			if err != nil {
				t.Fatal(err)
			}
			data, rerr := io.ReadAll(file)
			if rerr != nil {
				t.Fatal(rerr)
			}
			got = string(data)
		}
		if got != "payload" || ms.Fields().Get("k") != "val" {
			t.Fatalf("got=%q field=%q", got, ms.Fields().Get("k"))
		}
	})

	t.Run("negative field limits disable defaults", func(t *testing.T) {
		bigVal := strings.Repeat("v", defaultMaxMultipartFieldBytes+1024)
		ct, body := buildTestMultipart(t, func(w *multipart.Writer) {
			_ = w.WriteField("big", bigVal)
		})
		ms, err := NewMultipartStream(ct, bytes.NewReader(body), MultipartLimits{MaxFieldBytes: -1, MaxFields: -1})
		if err != nil {
			t.Fatal(err)
		}
		for _, err := range ms.Files() {
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
		}
		if ms.Fields().Get("big") != bigVal {
			t.Fatalf("field len = %d, want %d", len(ms.Fields().Get("big")), len(bigVal))
		}
	})

	t.Run("truncated closing boundary reports error in Files", func(t *testing.T) {
		ct, body := buildTestMultipart(t, func(w *multipart.Writer) {
			addFormFileWithType(t, w, "f", "a.bin", "", []byte("payload"))
		})
		truncated := body[:len(body)-6]
		ms, err := NewMultipartStream(ct, bytes.NewReader(truncated), MultipartLimits{})
		if err != nil {
			t.Fatal(err)
		}
		var gotErr error
		for file, err := range ms.Files() {
			if err != nil {
				gotErr = err
				break
			}
			if _, rerr := io.Copy(io.Discard, file); rerr != nil {
				gotErr = rerr
				break
			}
		}
		if gotErr == nil {
			t.Fatal("expected error on truncated multipart stream, got nil")
		}
	})

	t.Run("oversized epilogue rejected with ErrBodyTooLarge", func(t *testing.T) {
		ct, body := buildTestMultipart(t, func(w *multipart.Writer) {
			_ = w.WriteField("a", "1")
		})
		// Exceed both multipart.Reader's 4 KiB bufio prefetch and maxMultipartEpilogueDrain.
		withHugeEpilogue := append(body, bytes.Repeat([]byte("e"), maxMultipartEpilogueDrain+8<<10)...)
		ms, err := NewMultipartStream(ct, bytes.NewReader(withHugeEpilogue), MultipartLimits{})
		if err != nil {
			t.Fatal(err)
		}
		var gotErr error
		for _, err := range ms.Files() {
			gotErr = err
		}
		if !errors.Is(gotErr, ErrBodyTooLarge) {
			t.Fatalf("oversized epilogue err = %v, want ErrBodyTooLarge", gotErr)
		}
	})
}

func TestRequestMultipartStreamOverLiveServer(t *testing.T) {
	// Stream two files totaling > 1 MiB (exceeding the 256 KiB async stream
	// window) chunked over a live uhttp.Server, hashing on the fly without disk
	// or full-file buffering, and verify HTTP/1.1 keep-alive connection reuse.
	payload1 := bytes.Repeat([]byte("0123456789abcdef"), 40<<10) // 640 KiB
	payload2 := bytes.Repeat([]byte("fedcba9876543210"), 32<<10) // 512 KiB
	sum1 := sha256.Sum256(payload1)
	sum2 := sha256.Sum256(payload2)

	mux := NewServeMux()
	mux.HandleFunc("POST /upload", func(w ResponseWriter, r *Request) {
		ms, err := r.MultipartStream(MultipartLimits{
			MaxFiles:     4,
			MaxFileBytes: 2 << 20,
		})
		if err != nil {
			w.WriteHeader(StatusBadRequest)
			_, _ = w.WriteString(err.Error())
			return
		}
		// Second claim on the same Request must fail cleanly.
		if _, err := r.MultipartStream(MultipartLimits{}); !errors.Is(err, ErrUnsupported) {
			w.WriteHeader(StatusInternalError)
			return
		}
		var parts []string
		for file, err := range ms.Files() {
			if err != nil {
				w.WriteHeader(StatusBadRequest)
				_, _ = w.WriteString(err.Error())
				return
			}
			h := sha256.New()
			if _, err := io.Copy(h, file); err != nil {
				w.WriteHeader(StatusInternalError)
				_, _ = w.WriteString(err.Error())
				return
			}
			parts = append(parts, fmt.Sprintf("%s=%s:%d", file.FileName, hex.EncodeToString(h.Sum(nil)), file.BytesRead()))
		}
		parts = append(parts, "bucket="+ms.Fields().Get("bucket"), "tail="+ms.Fields().Get("tail"))
		_, _ = w.WriteString(strings.Join(parts, "|"))
	})
	mux.HandleFunc("GET /ping", func(w ResponseWriter, _ *Request) {
		_, _ = w.WriteString("pong")
	})

	addr := startServer(t, mux, Options{MaxBodyBytes: 4 << 20})

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	ct := mw.FormDataContentType()
	go func() {
		_ = mw.WriteField("bucket", "game-assets")
		addFormFileWithType(t, mw, "file", "f1.bin", "application/octet-stream", payload1)
		addFormFileWithType(t, mw, "file", "f2.bin", "application/octet-stream", payload2)
		_ = mw.WriteField("tail", "done")
		_ = pw.CloseWithError(mw.Close())
	}()

	client := &http.Client{Timeout: 10 * time.Second}
	req, err := http.NewRequest(http.MethodPost, "http://"+addr+"/upload", pr)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", ct)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	gotBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	want := fmt.Sprintf("f1.bin=%s:%d|f2.bin=%s:%d|bucket=game-assets|tail=done",
		hex.EncodeToString(sum1[:]), len(payload1),
		hex.EncodeToString(sum2[:]), len(payload2))
	if resp.StatusCode != http.StatusOK || string(gotBytes) != want {
		t.Fatalf("upload status=%d\n got=%s\nwant=%s", resp.StatusCode, gotBytes, want)
	}

	// Verify the chunked multipart upload truly kept the TCP connection alive.
	var reused bool
	pingReq, err := http.NewRequest(http.MethodGet, "http://"+addr+"/ping", nil)
	if err != nil {
		t.Fatal(err)
	}
	pingReq = pingReq.WithContext(httptrace.WithClientTrace(pingReq.Context(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused },
	}))
	pingResp, err := client.Do(pingReq)
	if err != nil {
		t.Fatal(err)
	}
	pingBody, _ := io.ReadAll(pingResp.Body)
	_ = pingResp.Body.Close()
	if pingResp.StatusCode != http.StatusOK || string(pingBody) != "pong" {
		t.Fatalf("ping after upload status=%d body=%q", pingResp.StatusCode, pingBody)
	}
	if !reused {
		t.Fatal("keep-alive connection was NOT reused after chunked multipart upload")
	}
}
