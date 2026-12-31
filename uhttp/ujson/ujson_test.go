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

package ujson_test

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/uhttp"
	"github.com/urpc/uio/uhttp/middleware"
	"github.com/urpc/uio/uhttp/ujson"
)

func startTestServer(t *testing.T, h uhttp.Handler, opts uhttp.Options) string {
	t.Helper()
	opts.Handler = h
	srv := uhttp.NewServer(opts)
	done := make(chan error, 1)
	go func() { done <- srv.Serve() }()

	var (
		ln  uio.Listener
		err error
	)
	deadline := time.Now().Add(3 * time.Second)
	for {
		ln, err = srv.Listen("127.0.0.1:0")
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Listen: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
	t.Cleanup(func() {
		_ = ln.Close()
		_ = srv.Close()
		<-done
	})
	return ln.Addr().String()
}

func dialHTTP(t *testing.T, addr string) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, bufio.NewReader(c)
}

func readHTTPResp(t *testing.T, br *bufio.Reader, method string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, "http://x/", nil)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		t.Fatalf("ReadResponse(%s): %v", method, err)
	}
	return resp
}

type sampleOrder struct {
	ID     int64    `json:"id"`
	Title  string   `json:"title"`
	Tags   []string `json:"tags"`
	Active bool     `json:"active"`
}

func TestReadWriteStructInlineStreamedAndKeepAlive(t *testing.T) {
	mux := uhttp.NewServeMux()
	mux.HandleFunc("POST /order", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		var in sampleOrder
		if err := ujson.Read(r, &in); err != nil {
			if errors.Is(err, uhttp.ErrBodyTooLarge) {
				uhttp.Error(w, "too large", uhttp.StatusContentTooLarge)
				return
			}
			if errors.Is(err, ujson.ErrTooDeep) {
				uhttp.Error(w, "too deep", uhttp.StatusBadRequest)
				return
			}
			uhttp.Error(w, "bad json", uhttp.StatusBadRequest)
			return
		}
		in.Title += "-ok"
		code := uhttp.StatusOK
		if r.QueryValue("code") == "201" {
			code = http.StatusCreated
		}
		if err := ujson.Write(w, code, &in); err != nil {
			t.Errorf("ujson.Write unexpected error: %v", err)
		}
	})

	addr := startTestServer(t, mux, uhttp.Options{MaxBodyBytes: 512 << 10})
	c, br := dialHTTP(t, addr)

	// 1. Small inline Content-Length request -> 200 OK autoCL fast path.
	p1 := `{"id":9007199254740991,"title":"<widget>&co","tags":["a","b"],"active":true}`
	_, _ = fmt.Fprintf(c, "POST /order HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(p1), p1)
	r1 := readHTTPResp(t, br, "POST")
	b1, _ := io.ReadAll(r1.Body)
	r1.Body.Close()
	if r1.StatusCode != 200 || r1.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("r1 status=%d ct=%q", r1.StatusCode, r1.Header.Get("Content-Type"))
	}
	if r1.ContentLength != int64(len(b1)) {
		t.Fatalf("expected exact Content-Length %d, got %d (TE=%v)", len(b1), r1.ContentLength, r1.TransferEncoding)
	}
	// HTML chars (<, >, &) must not be mangled into \u003c in either v1 or v2.
	if !bytes.Contains(b1, []byte(`"<widget>&co-ok"`)) {
		t.Fatalf("unexpected escaped body: %s", b1)
	}

	// 2. Large (> 64 KiB, <= 256 KiB inline window) 201 Created response -> exact Content-Length (> 4 KiB).
	bigTags := make([]string, 1500)
	for i := range bigTags {
		bigTags[i] = fmt.Sprintf("tag-%04d-payload-segment-value-xxxx", i)
	}
	bigIn, _ := json.Marshal(sampleOrder{ID: 42, Title: "large", Tags: bigTags, Active: true})
	_, _ = fmt.Fprintf(c, "POST /order?code=201 HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", len(bigIn))
	_, _ = c.Write(bigIn)
	r2 := readHTTPResp(t, br, "POST")
	b2, _ := io.ReadAll(r2.Body)
	r2.Body.Close()
	if r2.StatusCode != 201 || r2.ContentLength != int64(len(b2)) {
		t.Fatalf("r2 status=%d cl=%d len=%d", r2.StatusCode, r2.ContentLength, len(b2))
	}

	// 3. Multi-packet streamed chunked body (> 256 KiB, <= 512 KiB MaxBodyBytes) over the same keep-alive connection.
	hugeTags := make([]string, 6500)
	for i := range hugeTags {
		hugeTags[i] = fmt.Sprintf("stream-chunk-tag-%04d-0123456789abcdef", i)
	}
	hugeIn, _ := json.Marshal(sampleOrder{ID: 99, Title: "streamed", Tags: hugeTags})
	_, _ = io.WriteString(c, "POST /order HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
	for off := 0; off < len(hugeIn); off += 8192 {
		piece := hugeIn[off:min(off+8192, len(hugeIn))]
		_, _ = fmt.Fprintf(c, "%x\r\n", len(piece))
		_, _ = c.Write(piece)
		_, _ = io.WriteString(c, "\r\n")
	}
	_, _ = io.WriteString(c, "0\r\n\r\n")
	r3 := readHTTPResp(t, br, "POST")
	b3, _ := io.ReadAll(r3.Body)
	r3.Body.Close()
	if r3.StatusCode != 200 || r3.ContentLength != int64(len(b3)) {
		t.Fatalf("r3 status=%d cl=%d len=%d", r3.StatusCode, r3.ContentLength, len(b3))
	}
	var out3 sampleOrder
	if err := json.Unmarshal(b3, &out3); err != nil || out3.Title != "streamed-ok" || len(out3.Tags) != 6500 {
		t.Fatalf("r3 decode err=%v title=%q tags=%d", err, out3.Title, len(out3.Tags))
	}
}

func TestWriteTransactionalErrorAndSpecialStatuses(t *testing.T) {
	mux := uhttp.NewServeMux()
	mux.HandleFunc("GET /nan", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		// math.NaN() fails JSON serialization; w must remain completely uncommitted
		// so uhttp.Error can emit 500 Internal Server Error cleanly.
		err := ujson.Write(w, uhttp.StatusOK, map[string]float64{"bad": math.NaN()})
		if err == nil {
			t.Errorf("expected error marshaling NaN")
			return
		}
		if w.Status() != 0 {
			t.Errorf("w.Status() mutated to %d on failed Write", w.Status())
		}
		if ct := w.Header().Get("Content-Type"); ct != "" {
			t.Errorf("Content-Type leaked on failed Write: %q", ct)
		}
		uhttp.Error(w, "marshal failed", uhttp.StatusInternalError)
	})
	mux.HandleFunc("GET /nocontent", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		if err := ujson.Write(w, uhttp.StatusNoContent, map[string]int{"a": 1}); err != nil {
			t.Errorf("204 Write error: %v", err)
		}
	})
	mux.HandleFunc("GET /custom-ct", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		_ = ujson.Write(w, uhttp.StatusBadRequest, map[string]string{"title": "invalid"})
	})
	mux.HandleFunc("GET /invalid-status", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		for _, bad := range []int{-1, 99, 100, 101, 103, 1000} {
			if err := ujson.Write(w, bad, map[string]int{"a": 1}); !errors.Is(err, ujson.ErrInvalidStatus) {
				t.Errorf("Write(%d) err = %v, want ErrInvalidStatus", bad, err)
			}
		}
		if w.Status() != 0 || w.Header().Get("Content-Type") != "" {
			t.Errorf("failed status check mutated w: status=%d ct=%q", w.Status(), w.Header().Get("Content-Type"))
		}
		_ = ujson.Write(w, 0, map[string]bool{"ok": true}) // 0 defaults to 200 OK
	})
	mux.HandleFunc("GET /head-json", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		_ = ujson.Write(w, uhttp.StatusOK, map[string]string{"hello": "world"})
	})

	comp := middleware.CompressWith(middleware.CompressConfig{MinSize: -1})
	mux.Handle("GET /compressed", comp(uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		items := make([]string, 200)
		for i := range items {
			items[i] = "compressible-json-element-payload"
		}
		_ = ujson.Write(w, uhttp.StatusOK, items)
	})))

	addr := startTestServer(t, mux, uhttp.Options{})
	c, br := dialHTTP(t, addr)

	// 1. Transactional marshal failure -> clean 500 text/plain error.
	_, _ = io.WriteString(c, "GET /nan HTTP/1.1\r\nHost: x\r\n\r\n")
	r1 := readHTTPResp(t, br, "GET")
	b1, _ := io.ReadAll(r1.Body)
	r1.Body.Close()
	if r1.StatusCode != 500 || !strings.HasPrefix(r1.Header.Get("Content-Type"), "text/plain") || string(b1) != "marshal failed\n" {
		t.Fatalf("nan response: status=%d ct=%q body=%q", r1.StatusCode, r1.Header.Get("Content-Type"), b1)
	}

	// 2. 204 No Content -> empty body and no spurious Content-Type.
	_, _ = io.WriteString(c, "GET /nocontent HTTP/1.1\r\nHost: x\r\n\r\n")
	r2 := readHTTPResp(t, br, "GET")
	b2, _ := io.ReadAll(r2.Body)
	r2.Body.Close()
	if r2.StatusCode != 204 || len(b2) != 0 || r2.Header.Get("Content-Type") != "" {
		t.Fatalf("204 response: status=%d ct=%q body=%q", r2.StatusCode, r2.Header.Get("Content-Type"), b2)
	}

	// 2b. Invalid status codes rejected transactionally; code==0 defaults to 200 OK.
	_, _ = io.WriteString(c, "GET /invalid-status HTTP/1.1\r\nHost: x\r\n\r\n")
	r2b := readHTTPResp(t, br, "GET")
	b2b, _ := io.ReadAll(r2b.Body)
	r2b.Body.Close()
	if r2b.StatusCode != 200 || string(b2b) != `{"ok":true}` {
		t.Fatalf("invalid-status fallback: status=%d body=%q", r2b.StatusCode, b2b)
	}

	// 3. Pre-set custom Content-Type preserved.
	_, _ = io.WriteString(c, "GET /custom-ct HTTP/1.1\r\nHost: x\r\n\r\n")
	r3 := readHTTPResp(t, br, "GET")
	b3, _ := io.ReadAll(r3.Body)
	r3.Body.Close()
	if r3.StatusCode != 400 || r3.Header.Get("Content-Type") != "application/problem+json" || string(b3) != `{"title":"invalid"}` {
		t.Fatalf("custom-ct: status=%d ct=%q body=%q", r3.StatusCode, r3.Header.Get("Content-Type"), b3)
	}

	// 4. HEAD request -> exact Content-Length matching GET without body bytes on wire.
	_, _ = io.WriteString(c, "HEAD /head-json HTTP/1.1\r\nHost: x\r\n\r\n")
	r4 := readHTTPResp(t, br, "HEAD")
	b4, _ := io.ReadAll(r4.Body)
	r4.Body.Close()
	const wantHeadCL = int64(len(`{"hello":"world"}`))
	if r4.StatusCode != 200 || len(b4) != 0 || r4.Header.Get("Content-Type") != "application/json" || r4.ContentLength != wantHeadCL {
		t.Fatalf("HEAD response: status=%d ct=%q cl=%d (want %d) body=%q", r4.StatusCode, r4.Header.Get("Content-Type"), r4.ContentLength, wantHeadCL, b4)
	}

	// 5. CompressWith middleware interoperability.
	_, _ = io.WriteString(c, "GET /compressed HTTP/1.1\r\nHost: x\r\nAccept-Encoding: gzip\r\n\r\n")
	r5 := readHTTPResp(t, br, "GET")
	b5, _ := io.ReadAll(r5.Body)
	r5.Body.Close()
	if r5.StatusCode != 200 || r5.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("compressed: status=%d ce=%q", r5.StatusCode, r5.Header.Get("Content-Encoding"))
	}
	gz, err := gzip.NewReader(bytes.NewReader(b5))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	raw5, err := io.ReadAll(gz)
	_ = gz.Close()
	if err != nil {
		t.Fatalf("gzip readall: %v", err)
	}
	var gotItems []string
	if err := json.Unmarshal(raw5, &gotItems); err != nil || len(gotItems) != 200 {
		t.Fatalf("decompressed unmarshal err=%v len=%d", err, len(gotItems))
	}
}

func TestReadRejectionsDepthLimitAndOversize(t *testing.T) {
	if !errors.Is(ujson.Read(nil, &struct{}{}), ujson.ErrNilRequest) {
		t.Fatal("expected ErrNilRequest")
	}
	if !errors.Is(ujson.Write(nil, 200, struct{}{}), ujson.ErrNilResponseWriter) {
		t.Fatal("expected ErrNilResponseWriter")
	}

	addr := startTestServer(t, uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		doc := ujson.Acquire()
		defer ujson.Release(doc)
		err := ujson.Read(r, doc)
		switch {
		case err == nil:
			_ = ujson.Write(w, uhttp.StatusOK, doc)
		case errors.Is(err, uhttp.ErrBodyTooLarge):
			uhttp.Error(w, "too large", uhttp.StatusContentTooLarge)
		case errors.Is(err, ujson.ErrTooDeep):
			uhttp.Error(w, "too deep", uhttp.StatusBadRequest)
		default:
			uhttp.Error(w, "bad json", uhttp.StatusBadRequest)
		}
	}), uhttp.Options{MaxBodyBytes: 32 << 10})

	invalidPayloads := []struct {
		name string
		body string
		code int
	}{
		{"empty", "", 400},
		{"whitespace-only", "  \t\r\n ", 400},
		{"trailing-garbage", `[1,2]x`, 400},
		{"double-root", `{"a":1}{"b":2}`, 400},
		{"extra-close", `{"a":[1,2}}`, 400},
		{"invalid-utf8", "{\"a\":\"\xff\xfe\"}", 400},
		{"exceeds-stdlib-max-depth-10001", strings.Repeat("[", 10001) + "0" + strings.Repeat("]", 10001), 400},
	}

	for _, tc := range invalidPayloads {
		c, br := dialHTTP(t, addr)
		_, _ = fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(tc.body), tc.body)
		resp := readHTTPResp(t, br, "POST")
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		_ = c.Close()
		if resp.StatusCode != tc.code {
			t.Fatalf("%s: got %d, want %d", tc.name, resp.StatusCode, tc.code)
		}
	}

	// Verify 500 nested arrays (JSONTestSuite i_structure_500_nested_arrays) and
	// brackets inside escaped strings (`"[[[[..."`) are ACCEPTED!
	validEdge := []string{
		strings.Repeat("[", 500) + "1" + strings.Repeat("]", 500),
		`{"brackets_in_str":"` + `\"` + strings.Repeat("[", 1000) + `\"` + `"}`,
	}
	c, br := dialHTTP(t, addr)
	for _, body := range validEdge {
		_, _ = fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
		resp := readHTTPResp(t, br, "POST")
		out, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || len(out) == 0 {
			t.Fatalf("valid edge failed: status=%d out=%q", resp.StatusCode, out)
		}
	}

	// Oversize chunked stream > MaxBodyBytes (32 KiB) must return 413 via ErrBodyTooLarge.
	bigChunk := `"` + strings.Repeat("a", 40<<10) + `"`
	_, _ = fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n0\r\n\r\n", len(bigChunk), bigChunk)
	resp := readHTTPResp(t, br, "POST")
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 413 {
		t.Fatalf("oversize chunked got %d, want 413", resp.StatusCode)
	}
}

func reorderByK(elems []ujson.NodeID, k int64) {
	n := len(elems)
	if n < 2 {
		return
	}
	r := int(k % int64(n))
	if r == 0 {
		slices.Reverse(elems)
		return
	}
	// Reversing [0..n-1] then rotating right by r places the first r original
	// elements reversed at the front and the remaining n-r original elements
	// reversed at the back — two sub-slice reversals instead of three!
	slices.Reverse(elems[:r])
	slices.Reverse(elems[r:])
}

func TestDocDynamicRoundTripSemanticsAndConcurrentPool(t *testing.T) {
	addr := startTestServer(t, uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		k, err := strconv.ParseInt(r.QueryValue("k"), 10, 64)
		if err != nil || k < 0 {
			uhttp.Error(w, "bad k", uhttp.StatusBadRequest)
			return
		}
		doc := ujson.Acquire()
		defer ujson.Release(doc)
		if err := ujson.Read(r, doc); err != nil {
			uhttp.Error(w, "bad json", uhttp.StatusBadRequest)
			return
		}
		doc.WalkArrays(func(elems []ujson.NodeID) {
			reorderByK(elems, k)
		})
		_ = ujson.Write(w, uhttp.StatusOK, doc)
	}), uhttp.Options{MaxBodyBytes: 2 << 20})

	// 1. Verify exact example from HttpArena json specification:
	// [a,b,c,d] with k=2 -> reversed [d,c,b,a] -> rotated right by 2 -> [b,a,d,c].
	// [1,2,3] with k=2 -> reversed [3,2,1] -> rotated right by 2 -> [2,1,3].
	// Also test: empty {} vs [], case-sensitive keys (Name/name/NAME), 53-bit ints,
	// floats with exponents, \u0000, emoji, escaped \u0041rena -> Arena, literal \\u0041.
	input := `{"version":4,"maxInt":9007199254740991,"minInt":-9007199254740991,"exp":3.25e-07,"emptyObj":{},"emptyArr":[],"Name":1,"name":2,"NAME":3,"\u0043ity":"\u0041rena","lit":"\\u0041","nul":"a\u0000b","emoji":"🚀👨‍👩‍👧","tags":["a","b","c","d"],"orders":[{"uid":482913077,"lines":[1,2,3]},{"uid":731004512,"lines":[]}]}`

	c, br := dialHTTP(t, addr)
	_, _ = fmt.Fprintf(c, "POST /json?k=2 HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(input), input)
	resp := readHTTPResp(t, br, "POST")
	rawOut, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d out=%s", resp.StatusCode, rawOut)
	}
	// Escaped \u0041rena must be serialized back decoded as "Arena", while \\u0041 stays \\u0041.
	if !bytes.Contains(rawOut, []byte(`"City":"Arena"`)) || !bytes.Contains(rawOut, []byte(`"lit":"\\u0041"`)) {
		t.Fatalf("escape round-trip mismatch: %s", rawOut)
	}
	if !bytes.Contains(rawOut, []byte(`"emptyObj":{}`)) || !bytes.Contains(rawOut, []byte(`"emptyArr":[]`)) {
		t.Fatalf("empty container mismatch: %s", rawOut)
	}
	if !bytes.Contains(rawOut, []byte(`"tags":["b","a","d","c"]`)) || !bytes.Contains(rawOut, []byte(`"lines":[2,1,3]`)) {
		t.Fatalf("array reorder mismatch: %s", rawOut)
	}
	if !bytes.Contains(rawOut, []byte(`"maxInt":9007199254740991`)) || !bytes.Contains(rawOut, []byte(`"minInt":-9007199254740991`)) {
		t.Fatalf("53-bit integer precision lost: %s", rawOut)
	}

	// Inspect Doc accessors directly, including duplicate keys & nested structures.
	d := ujson.Acquire()
	defer ujson.Release(d)
	if err := json.Unmarshal([]byte(`{"dup":1,"dup":2,"b":true,"n":null,"s":"hello","arr":[10,20]}`), d); err != nil {
		t.Fatalf("Doc.UnmarshalJSON: %v", err)
	}
	root := d.Root()
	if d.Kind(root) != ujson.KindObject || d.ObjectLen(root) != 6 {
		t.Fatalf("root kind=%v len=%d", d.Kind(root), d.ObjectLen(root))
	}
	var keys []string
	for m := range d.ObjectMembers(root) {
		keys = append(keys, m.Key)
		switch m.Key {
		case "b":
			if !d.Bool(m.Value) {
				t.Fatal("expected true")
			}
		case "s":
			if d.String(m.Value) != "hello" {
				t.Fatalf("got %q", d.String(m.Value))
			}
		case "arr":
			elems := d.ArrayElems(m.Value)
			if len(elems) != 2 || d.RawNumber(elems[0]) != "10" || d.RawNumber(elems[1]) != "20" {
				t.Fatalf("unexpected arr elems: %v", elems)
			}
		}
	}
	if !slices.Equal(keys, []string{"dup", "dup", "b", "n", "s", "arr"}) {
		t.Fatalf("unexpected member order: %v", keys)
	}

	// Verify empty Doc / InvalidNode safety, direct json.Unmarshal depth guard,
	// value-type Doc marshaling, and nested *Doc with duplicate keys inside structs.
	emptyDoc := ujson.Acquire()
	if emptyDoc.Root() != ujson.InvalidNode || emptyDoc.Kind(emptyDoc.Root()) != ujson.KindNull ||
		emptyDoc.Bool(ujson.InvalidNode) || emptyDoc.String(ujson.InvalidNode) != "" ||
		emptyDoc.RawNumber(ujson.InvalidNode) != "" || emptyDoc.ArrayElems(ujson.InvalidNode) != nil ||
		emptyDoc.ObjectLen(ujson.InvalidNode) != 0 {
		t.Fatal("unexpected accessor result on emptyDoc / InvalidNode")
	}
	ujson.Release(emptyDoc)

	deepRaw := []byte(strings.Repeat("[", 10001) + "0" + strings.Repeat("]", 10001))
	deepDoc := ujson.Acquire()
	if err := deepDoc.UnmarshalJSON(deepRaw); !errors.Is(err, ujson.ErrTooDeep) {
		t.Fatalf("Doc.UnmarshalJSON deep err = %v, want ErrTooDeep", err)
	}
	ujson.Release(deepDoc)

	type nestedEnvelope struct {
		Ptr *ujson.Doc `json:"ptr"`
		Val ujson.Doc  `json:"val"`
	}
	envAddr := startTestServer(t, uhttp.HandlerFunc(func(w uhttp.ResponseWriter, r *uhttp.Request) {
		var env nestedEnvelope
		if err := ujson.Read(r, &env); err != nil {
			uhttp.Error(w, err.Error(), uhttp.StatusBadRequest)
			return
		}
		if err := ujson.Write(w, uhttp.StatusOK, env); err != nil {
			t.Errorf("nested Write error: %v", err)
		}
	}), uhttp.Options{})
	ec, ebr := dialHTTP(t, envAddr)
	const envBody = `{"ptr":{"dup":1,"dup":2,"arr":[1,2]},"val":{"dup":3,"dup":4}}`
	_, _ = fmt.Fprintf(ec, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(envBody), envBody)
	eresp := readHTTPResp(t, ebr, "POST")
	ebody, _ := io.ReadAll(eresp.Body)
	eresp.Body.Close()
	if eresp.StatusCode != 200 || string(ebody) != envBody {
		t.Fatalf("nested envelope round-trip: status=%d got=%s want=%s", eresp.StatusCode, ebody, envBody)
	}

	// Corrupted / cyclic NodeID mutation in ArrayElems must return an error on
	// MarshalJSON instead of panicking or overflowing the stack.
	corruptDoc := ujson.Acquire()
	_ = corruptDoc.UnmarshalJSON([]byte(`[1,2]`))
	elems := corruptDoc.ArrayElems(corruptDoc.Root())
	elems[0] = ujson.InvalidNode
	if _, err := corruptDoc.MarshalJSON(); err == nil {
		t.Fatal("expected error marshaling corrupted InvalidNode element")
	}
	elems[0] = corruptDoc.Root() // self-cycle
	if _, err := corruptDoc.MarshalJSON(); !errors.Is(err, ujson.ErrTooDeep) {
		t.Fatalf("expected ErrTooDeep on cyclic NodeID, got %v", err)
	}
	ujson.Release(corruptDoc)

	// Trailing garbage must leave Doc reset (Root == InvalidNode) in both v1 and v2.
	trailDoc := ujson.Acquire()
	if err := trailDoc.UnmarshalJSON([]byte(`[1,2]x`)); err == nil || trailDoc.Root() != ujson.InvalidNode {
		t.Fatalf("trailing garbage left non-empty Doc: err=%v root=%v", err, trailDoc.Root())
	}
	ujson.Release(trailDoc)

	// 2. Concurrent stress across 24 goroutines with distinct k and payload sizes (including 1 MiB).
	var wg sync.WaitGroup
	for g := range 24 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			conn, rdr := dialHTTP(t, addr)
			defer conn.Close()
			for iter := range 20 {
				k := int64(id*100 + iter)
				n := 5 + (id+iter)%17
				arr := make([]int, n)
				for i := range arr {
					arr[i] = i*1000 + id
				}
				payload, _ := json.Marshal(map[string]any{
					"worker": id,
					"iter":   iter,
					"list":   arr,
				})
				_, _ = fmt.Fprintf(conn, "POST /json?k=%d HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", k, len(payload))
				_, _ = conn.Write(payload)
				rsp := readHTTPResp(t, rdr, "POST")
				body, _ := io.ReadAll(rsp.Body)
				rsp.Body.Close()
				if rsp.StatusCode != 200 {
					t.Errorf("worker %d iter %d status=%d", id, iter, rsp.StatusCode)
					return
				}
				var parsed struct {
					Worker int   `json:"worker"`
					Iter   int   `json:"iter"`
					List   []int `json:"list"`
				}
				if err := json.Unmarshal(body, &parsed); err != nil {
					t.Errorf("unmarshal: %v", err)
					return
				}
				want := slices.Clone(arr)
				r := int(k % int64(len(want)))
				if r == 0 {
					slices.Reverse(want)
				} else {
					slices.Reverse(want[:r])
					slices.Reverse(want[r:])
				}
				if parsed.Worker != id || parsed.Iter != iter || !slices.Equal(parsed.List, want) {
					t.Errorf("mismatch worker=%d iter=%d got=%v want=%v", id, iter, parsed.List, want)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

type errBodyReader struct{}

func (errBodyReader) Read([]byte) (int, error) { return 0, errors.New("simulated body read error") }
func (errBodyReader) Close() error             { return nil }

func TestKindStringEdgeCasesAndCodecBoundaries(t *testing.T) {
	// 1. Kind.String() coverage across all valid kinds and unknown sentinel.
	wantKinds := map[ujson.Kind]string{
		ujson.KindNull:   "null",
		ujson.KindBool:   "bool",
		ujson.KindNumber: "number",
		ujson.KindString: "string",
		ujson.KindArray:  "array",
		ujson.KindObject: "object",
		ujson.Kind(255):  "invalid",
	}
	for k, want := range wantKinds {
		if got := k.String(); got != want {
			t.Fatalf("Kind(%d).String() = %q, want %q", k, got, want)
		}
	}

	// 2. Release(nil) and Release(oversized > 256 KiB slab) safety.
	ujson.Release(nil)
	hugeDoc := ujson.Acquire()
	hugeJSON := `"` + strings.Repeat("x", 300<<10) + `"`
	if err := hugeDoc.UnmarshalJSON([]byte(hugeJSON)); err != nil {
		t.Fatalf("hugeDoc UnmarshalJSON: %v", err)
	}
	if len(hugeDoc.String(hugeDoc.Root())) != 300<<10 {
		t.Fatalf("unexpected hugeDoc len=%d", len(hugeDoc.String(hugeDoc.Root())))
	}
	ujson.Release(hugeDoc) // exceeds maxPooledSlabCap; dropped to GC cleanly

	// 3. Direct ujson.Read boundary conditions (nil Body, 0-len *bytes.Reader,
	// empty stream, stream error, nil *Doc, unclosed string, >64 KiB inline *bytes.Reader,
	// and typed-struct malformed/trailing/invalid-UTF8 inputs).
	var ord sampleOrder
	if !errors.Is(ujson.Read(&uhttp.Request{}, &ord), io.ErrUnexpectedEOF) {
		t.Fatal("expected ErrUnexpectedEOF on nil Request.Body")
	}
	if !errors.Is(ujson.Read(&uhttp.Request{Body: bytes.NewReader(nil)}, &ord), io.ErrUnexpectedEOF) {
		t.Fatal("expected ErrUnexpectedEOF on empty *bytes.Reader")
	}
	if !errors.Is(ujson.Read(&uhttp.Request{Body: io.NopCloser(strings.NewReader(""))}, &ord), io.ErrUnexpectedEOF) {
		t.Fatal("expected ErrUnexpectedEOF on empty streamed body")
	}
	if err := ujson.Read(&uhttp.Request{Body: errBodyReader{}}, &ord); err == nil || !strings.Contains(err.Error(), "simulated body read error") {
		t.Fatalf("expected propagated stream error, got %v", err)
	}
	if err := ujson.Read(&uhttp.Request{Body: bytes.NewReader([]byte(`{}`))}, (*ujson.Doc)(nil)); err == nil {
		t.Fatal("expected error reading into nil *Doc")
	}
	if err := ujson.Read(&uhttp.Request{Body: bytes.NewReader([]byte(`"unclosed`))}, &ord); err == nil {
		t.Fatal("expected error on unclosed JSON string")
	}
	largeInline := `{"id":7,"title":"` + strings.Repeat("z", 80<<10) + `"}`
	inlineDoc := ujson.Acquire()
	if err := ujson.Read(&uhttp.Request{Body: bytes.NewReader([]byte(largeInline))}, inlineDoc); err != nil {
		t.Fatalf("Read >64KiB inline *bytes.Reader: %v", err)
	}
	ujson.Release(inlineDoc)

	for _, badStruct := range []string{
		"   \t\n  ",
		`{bad`,
		"{\"title\":\"\xff\"}",
		`{"id":1}{"id":2}`,
		`{"id":1}]`,
	} {
		if err := ujson.Read(&uhttp.Request{Body: bytes.NewReader([]byte(badStruct))}, &ord); err == nil {
			t.Fatalf("expected typed Read error on %q", badStruct)
		}
	}

	// 4. Doc accessors: empty string (ln==0), false bool, empty array ArrayElems,
	// WalkArrays on empty Doc / nil fn, ObjectMembers on non-object & early break,
	// and full RFC 8259 control character escape round-trip (\b \f \n \r \t \" \\ \u0001).
	var zeroDoc ujson.Doc
	zeroDoc.WalkArrays(func([]ujson.NodeID) { t.Fatal("must not visit empty Doc") })

	ctrlDoc := ujson.Acquire()
	defer ujson.Release(ctrlDoc)
	const ctrlInput = `{"empty":"","bf":false,"bt":true,"ea":[],"ctrl":"\b\f\n\r\t\"\\\u0001"}`
	if err := ctrlDoc.UnmarshalJSON([]byte(ctrlInput)); err != nil {
		t.Fatalf("ctrlDoc UnmarshalJSON: %v", err)
	}
	ctrlDoc.WalkArrays(nil) // nil callback is a safe no-op
	for range ctrlDoc.ObjectMembers(ujson.InvalidNode) {
		t.Fatal("must not yield on InvalidNode")
	}
	visited := 0
	for range ctrlDoc.ObjectMembers(ctrlDoc.Root()) {
		visited++
		break // early iterator break
	}
	if visited != 1 {
		t.Fatalf("visited=%d, want 1", visited)
	}
	for m := range ctrlDoc.ObjectMembers(ctrlDoc.Root()) {
		switch m.Key {
		case "empty":
			if ctrlDoc.String(m.Value) != "" {
				t.Fatalf("expected empty string, got %q", ctrlDoc.String(m.Value))
			}
		case "bf":
			if ctrlDoc.Bool(m.Value) {
				t.Fatal("expected false")
			}
		case "ea":
			if ctrlDoc.ArrayElems(m.Value) != nil {
				t.Fatal("expected nil slice for empty array")
			}
			for range ctrlDoc.ObjectMembers(m.Value) {
				t.Fatal("must not yield ObjectMembers on KindArray")
			}
		}
	}
	ctrlOut, err := (*ctrlDoc).MarshalJSON()
	if err != nil || string(ctrlOut) != ctrlInput {
		t.Fatalf("ctrl round-trip:\ngot =%s\nwant=%s\nerr =%v", ctrlOut, ctrlInput, err)
	}

	// 5. Direct Doc.UnmarshalJSON syntax errors & nested struct depth limits
	// (exercising both array and object depth guards in UnmarshalJSONFrom / v1).
	for _, badDoc := range []string{
		"",
		"   ",
		"x",
		"\"bad\xff\"",
		"{",
		`{"k":`,
		`{"k":1,`,
		"[",
		"[1,",
		"[1}",
		`{"k":1]`,
		`[1] ]`,
	} {
		d := ujson.Acquire()
		if err := d.UnmarshalJSON([]byte(badDoc)); err == nil || d.Root() != ujson.InvalidNode {
			t.Fatalf("expected Doc error and clean reset on %q, got err=%v root=%v", badDoc, err, d.Root())
		}
		ujson.Release(d)
	}

	type docWrap struct {
		D *ujson.Doc `json:"d"`
	}
	deepArrWrap := `{"d":` + strings.Repeat("[", 10001) + "0" + strings.Repeat("]", 10001) + `}`
	deepObjWrap := `{"d":` + strings.Repeat(`{"a":`, 10001) + "0" + strings.Repeat("}", 10001) + `}`
	for _, deepIn := range []string{deepArrWrap, deepObjWrap} {
		var w docWrap
		if err := ujson.Read(&uhttp.Request{Body: bytes.NewReader([]byte(deepIn))}, &w); !errors.Is(err, ujson.ErrTooDeep) {
			t.Fatalf("ujson.Read deep wrap err=%v, want ErrTooDeep", err)
		}
	}

	// 6. HTTP Write variations: nil *Doc, empty *Doc, empty value Doc, populated
	// value Doc, 304 Not Modified, pre-set Content-Length, and corrupted object-child
	// Doc failing transactionally in both direct Write and struct-embedded Write.
	type valWrap struct {
		V ujson.Doc `json:"v"`
	}
	mux := uhttp.NewServeMux()
	mux.HandleFunc("GET /nil-doc", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		_ = ujson.Write(w, uhttp.StatusOK, (*ujson.Doc)(nil))
	})
	mux.HandleFunc("GET /empty-val-doc", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		_ = ujson.Write(w, uhttp.StatusOK, ujson.Doc{})
	})
	mux.HandleFunc("GET /populated-val-doc", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		vd := ujson.Acquire()
		defer ujson.Release(vd)
		_ = vd.UnmarshalJSON([]byte(ctrlInput))
		_ = ujson.Write(w, uhttp.StatusOK, *vd)
	})
	mux.HandleFunc("GET /not-modified", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		_ = ujson.Write(w, uhttp.StatusNotModified, map[string]int{"x": 1})
	})
	mux.HandleFunc("GET /preset-cl", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		w.Header().Set("Content-Length", "2")
		_ = ujson.Write(w, uhttp.StatusOK, struct{}{})
	})
	mux.HandleFunc("GET /corrupt-obj", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		cd := ujson.Acquire()
		defer ujson.Release(cd)
		_ = cd.UnmarshalJSON([]byte(`{"arr":[1]}`))
		var arrID ujson.NodeID
		for m := range cd.ObjectMembers(cd.Root()) {
			arrID = m.Value
		}
		elems := cd.ArrayElems(arrID)
		elems[0] = cd.Root() // object -> array -> object cycle
		if err := ujson.Write(w, uhttp.StatusOK, cd); !errors.Is(err, ujson.ErrTooDeep) {
			t.Errorf("direct Write cyclic object err=%v, want ErrTooDeep", err)
		}
		if err := ujson.Write(w, uhttp.StatusOK, valWrap{V: *cd}); err == nil {
			t.Errorf("expected struct-embedded cyclic Doc Write to fail")
		}
		elems[0] = ujson.InvalidNode
		if err := ujson.Write(w, uhttp.StatusOK, cd); err == nil {
			t.Errorf("expected InvalidNode in object child to fail Write")
		}
		_ = ujson.Write(w, uhttp.StatusOK, valWrap{}) // empty value Doc inside struct -> {"v":null}
	})

	addr := startTestServer(t, mux, uhttp.Options{})
	c, br := dialHTTP(t, addr)
	for _, tc := range []struct {
		path string
		code int
		body string
	}{
		{"/nil-doc", 200, "null"},
		{"/empty-val-doc", 200, "null"},
		{"/populated-val-doc", 200, ctrlInput},
		{"/not-modified", 304, ""},
		{"/preset-cl", 200, "{}"},
		{"/corrupt-obj", 200, `{"v":null}`},
	} {
		_, _ = fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: x\r\n\r\n", tc.path)
		rsp := readHTTPResp(t, br, "GET")
		b, _ := io.ReadAll(rsp.Body)
		rsp.Body.Close()
		if rsp.StatusCode != tc.code || string(b) != tc.body {
			t.Fatalf("%s: got %d %q, want %d %q", tc.path, rsp.StatusCode, b, tc.code, tc.body)
		}
	}
}

type appendProbePayload struct {
	Raw string
}

func (p *appendProbePayload) UnmarshalJSON(data []byte) error {
	// Attempt to append beyond len(data) to verify DrainUnread / bytes.Buffer
	// fast paths cap slice capacity and never clobber trailing scratch bytes.
	_ = append(data, 'X', 'Y', 'Z', '!')
	p.Raw = string(data)
	return nil
}

type zeroAllocLenProbe struct {
	Len int
}

func (p *zeroAllocLenProbe) UnmarshalJSON(data []byte) error {
	if len(data) < 2 || data[0] != '{' || data[len(data)-1] != '}' {
		return errors.New("expected JSON object")
	}
	p.Len = len(data)
	return nil
}

type probeEchoResp struct {
	Name string `json:"name"`
	Raw  string `json:"raw"`
}

type zeroCopy80kResp struct {
	Len   uint64 `json:"len"`
	Alloc uint64 `json:"alloc"`
}

func TestReadZeroCopyInlineBodyCursorScratchAndBytesBuffer(t *testing.T) {
	// 1. *bytes.Buffer fast-path:
	//    - empty -> ErrUnexpectedEOF,
	//    - partial prefix read + trailing capacity guard -> zero-copy Next(Len()) to EOF without clobbering tail.
	var ord sampleOrder
	if !errors.Is(ujson.Read(&uhttp.Request{Body: bytes.NewBuffer(nil)}, &ord), io.ErrUnexpectedEOF) {
		t.Fatal("expected ErrUnexpectedEOF on empty *bytes.Buffer")
	}
	backing := []byte(`/*{"id":55,"title":"from-buf","tags":["z"],"active":true}TAIL`)
	bb := bytes.NewBuffer(backing[:len(backing)-4])
	var preBuf [2]byte
	if _, err := io.ReadFull(bb, preBuf[:]); err != nil || string(preBuf[:]) != "/*" {
		t.Fatalf("prefix read from *bytes.Buffer: %v", err)
	}
	var bufProbe appendProbePayload
	if err := ujson.Read(&uhttp.Request{Body: bb}, &bufProbe); err != nil {
		t.Fatalf("Read(*bytes.Buffer) probe: %v", err)
	}
	if bb.Len() != 0 || string(backing[len(backing)-4:]) != "TAIL" {
		t.Fatalf("*bytes.Buffer tail clobbered or unread left: rem=%d tail=%q", bb.Len(), backing[len(backing)-4:])
	}
	if !errors.Is(ujson.Read(&uhttp.Request{Body: bb}, &ord), io.ErrUnexpectedEOF) {
		t.Fatal("expected ErrUnexpectedEOF on drained *bytes.Buffer")
	}
	bb2 := bytes.NewBufferString(bufProbe.Raw)
	if err := ujson.Read(&uhttp.Request{Body: bb2}, &ord); err != nil || ord.ID != 55 || ord.Title != "from-buf" || bb2.Len() != 0 {
		t.Fatalf("unexpected *bytes.Buffer typed decode: err=%v ord=%+v rem=%d", err, ord, bb2.Len())
	}

	// 2. Live uhttp.Server inline body zero-copy semantics across single-chunk fixed-length,
	//    inline chunked, and >64 KiB (80 KiB <= 256 KiB streamWindow) multi-segment bodies:
	//    - partial prefix read before ujson.Read drains only unread remainder,
	//    - 3-index capacity cap protects %-unescaped PathValue in asyncState.head tail,
	//    - post-Read cursor is at io.EOF and second ujson.Read returns io.ErrUnexpectedEOF,
	//    - 80 KiB inline body decodes directly from uhttp's buffer without an 80 KiB intermediate copy.
	var probeMu sync.Mutex
	mux := uhttp.NewServeMux()
	mux.HandleFunc("POST /probe/{name}", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		pathNameBefore := r.PathValue("name")
		if r.QueryValue("prefix") == "1" {
			var pre [2]byte
			if n, err := io.ReadFull(r.Body, pre[:]); err != nil || string(pre[:n]) != "/*" {
				uhttp.Error(w, "bad prefix", uhttp.StatusBadRequest)
				return
			}
		}
		var probe appendProbePayload
		if err := ujson.Read(r, &probe); err != nil {
			uhttp.Error(w, err.Error(), uhttp.StatusBadRequest)
			return
		}
		// PathValue string backed by asyncState.head[bodyEnd:] must be uncorrupted!
		if r.PathValue("name") != pathNameBefore {
			uhttp.Error(w, "path scratch clobbered", uhttp.StatusInternalError)
			return
		}
		// Body cursor must now be at EOF, and a second ujson.Read must report ErrUnexpectedEOF.
		var tail [1]byte
		if n, err := r.Body.Read(tail[:]); n != 0 || err != io.EOF {
			uhttp.Error(w, fmt.Sprintf("expected EOF after Read, got n=%d err=%v", n, err), uhttp.StatusInternalError)
			return
		}
		if err := ujson.Read(r, &probe); !errors.Is(err, io.ErrUnexpectedEOF) {
			uhttp.Error(w, fmt.Sprintf("expected ErrUnexpectedEOF on drained body, got %v", err), uhttp.StatusInternalError)
			return
		}
		_ = ujson.Write(w, uhttp.StatusOK, probeEchoResp{
			Name: r.PathValue("name"),
			Raw:  probe.Raw,
		})
	})

	mux.HandleFunc("POST /zero-copy-80k", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		probeMu.Lock()
		defer probeMu.Unlock()
		var zp zeroAllocLenProbe
		var ms0, ms1 runtime.MemStats
		runtime.ReadMemStats(&ms0)
		err := ujson.Read(r, &zp)
		runtime.ReadMemStats(&ms1)
		if err != nil {
			uhttp.Error(w, err.Error(), uhttp.StatusBadRequest)
			return
		}
		var tail [1]byte
		if n, rerr := r.Body.Read(tail[:]); n != 0 || rerr != io.EOF {
			uhttp.Error(w, fmt.Sprintf("expected EOF after 80k Read, got n=%d err=%v", n, rerr), uhttp.StatusInternalError)
			return
		}
		allocBytes := ms1.TotalAlloc - ms0.TotalAlloc
		_ = ujson.Write(w, uhttp.StatusOK, zeroCopy80kResp{
			Len:   uint64(zp.Len),
			Alloc: allocBytes,
		})
	})

	addr := startTestServer(t, mux, uhttp.Options{MaxBodyBytes: 512 << 10})
	c, br := dialHTTP(t, addr)

	// (a) Single-chunk inline body with %-escaped path + 2-byte prefix read + append probe.
	const p1 = `/*{"ok":1}`
	_, _ = fmt.Fprintf(c, "POST /probe/caf%%C3%%A9?prefix=1 HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(p1), p1)
	r1 := readHTTPResp(t, br, "POST")
	b1, _ := io.ReadAll(r1.Body)
	r1.Body.Close()
	if r1.StatusCode != 200 || string(b1) != `{"name":"café","raw":"{\"ok\":1}"}` {
		t.Fatalf("inline prefix/scratch probe failed: status=%d body=%s", r1.StatusCode, b1)
	}

	// (b) Inline chunked body over the same keep-alive connection.
	const chunkElem = `{"chunked":true}`
	_, _ = fmt.Fprintf(c, "POST /probe/item%%2F1 HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n0\r\n\r\n", len(chunkElem), chunkElem)
	r2 := readHTTPResp(t, br, "POST")
	b2, _ := io.ReadAll(r2.Body)
	r2.Body.Close()
	if r2.StatusCode != 200 || string(b2) != `{"name":"item/1","raw":"{\"chunked\":true}"}` {
		t.Fatalf("inline chunked probe failed: status=%d body=%s", r2.StatusCode, b2)
	}

	// (c) 80 KiB (> 64 KiB maxPooledBufCap) inline body: if ujson.Read copied
	// r.Body into a scratch buffer, every iteration would allocate >= 80 KiB.
	// With DrainUnread() zero-copy, minAlloc across 3 warmed requests is < 4 KiB.
	body80k := `{"pad":"` + strings.Repeat("A", 80<<10) + `"}`
	minAlloc := uint64(math.MaxUint64)
	for iter := range 4 {
		_, _ = fmt.Fprintf(c, "POST /zero-copy-80k HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", len(body80k))
		_, _ = io.WriteString(c, body80k)
		r3 := readHTTPResp(t, br, "POST")
		b3, _ := io.ReadAll(r3.Body)
		r3.Body.Close()
		if r3.StatusCode != 200 {
			t.Fatalf("iter %d: status=%d body=%s", iter, r3.StatusCode, b3)
		}
		var res struct {
			Len   int    `json:"len"`
			Alloc uint64 `json:"alloc"`
		}
		if err := json.Unmarshal(b3, &res); err != nil || res.Len != len(body80k) {
			t.Fatalf("iter %d: unexpected response %q err=%v", iter, b3, err)
		}
		if iter > 0 && res.Alloc < minAlloc {
			minAlloc = res.Alloc
		}
	}
	if minAlloc >= 4<<10 {
		t.Fatalf("expected zero 80 KiB intermediate buffer copy, got minAlloc=%d bytes", minAlloc)
	}
}

// TestDocReadLargeStringsZeroTempStringAlloc verifies that Doc decoding scans
// long JSON strings and object keys directly onto Doc's owned byte slab without
// allocating temporary heap strings across both v1 and v2 build modes.
func TestDocReadLargeStringsZeroTempStringAlloc(t *testing.T) {
	var mu sync.Mutex
	warmDoc := ujson.Acquire()
	_ = warmDoc.UnmarshalJSON([]byte(`{"long_key_0123456789_0123456789_0123456789":"` + strings.Repeat("w", 96<<10) + `","n":1234567890}`))
	warmDoc.Reset()
	defer func() {
		mu.Lock()
		ujson.Release(warmDoc)
		mu.Unlock()
	}()
	mux := uhttp.NewServeMux()
	mux.HandleFunc("POST /doc-80k", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		mu.Lock()
		defer mu.Unlock()
		warmDoc.Reset()
		var ms0, ms1 runtime.MemStats
		runtime.ReadMemStats(&ms0)
		err := ujson.Read(r, warmDoc)
		runtime.ReadMemStats(&ms1)
		if err != nil {
			uhttp.Error(w, err.Error(), uhttp.StatusBadRequest)
			return
		}
		_ = ujson.Write(w, uhttp.StatusOK, zeroCopy80kResp{
			Len:   uint64(warmDoc.ObjectLen(warmDoc.Root())),
			Alloc: ms1.TotalAlloc - ms0.TotalAlloc,
		})
	})

	addr := startTestServer(t, mux, uhttp.Options{MaxBodyBytes: 512 << 10})
	c, br := dialHTTP(t, addr)

	body80k := `{"long_key_0123456789_0123456789_0123456789":"` + strings.Repeat("S", 80<<10) + `","num":987654321012345}`
	minAlloc := uint64(math.MaxUint64)
	for iter := range 4 {
		_, _ = fmt.Fprintf(c, "POST /doc-80k HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", len(body80k))
		_, _ = io.WriteString(c, body80k)
		rsp := readHTTPResp(t, br, "POST")
		b, _ := io.ReadAll(rsp.Body)
		rsp.Body.Close()
		if rsp.StatusCode != 200 {
			t.Fatalf("iter %d: status=%d body=%s", iter, rsp.StatusCode, b)
		}
		var res zeroCopy80kResp
		if err := json.Unmarshal(b, &res); err != nil || res.Len != 2 {
			t.Fatalf("iter %d: unexpected resp=%s err=%v", iter, b, err)
		}
		if iter > 0 && res.Alloc < minAlloc {
			minAlloc = res.Alloc
		}
	}
	if minAlloc >= 4<<10 {
		t.Fatalf("expected zero 80 KiB temporary string allocation in Doc decode, got minAlloc=%d bytes", minAlloc)
	}
}

type deepBox struct {
	Next *deepBox `json:"n,omitempty"`
	Leaf int      `json:"v,omitempty"`
}

func TestStdlibDepthParitySWARQuotingAndContentLengthDigits(t *testing.T) {
	// 1. Both Doc and ordinary Go structs/values align with the Go standard
	//    library's 10,000-level nesting limit (e.g. 600..2000 levels succeed on
	//    both; 10,001 levels reject with ErrTooDeep on both, and oversized Doc
	//    parse stacks > 1024 frames drop cleanly to GC on Release).
	const midDepth = 1200
	var sb strings.Builder
	for range midDepth {
		sb.WriteString(`{"n":`)
	}
	sb.WriteString(`{"v":77}`)
	for range midDepth {
		sb.WriteByte('}')
	}
	midValidJSON := []byte(sb.String())

	var box deepBox
	if err := ujson.Read(&uhttp.Request{Body: bytes.NewReader(midValidJSON)}, &box); err != nil {
		t.Fatalf("ordinary Go struct at depth %d failed: %v", midDepth+1, err)
	}
	cur := &box
	for range midDepth {
		if cur.Next == nil {
			t.Fatal("truncated deepBox chain")
		}
		cur = cur.Next
	}
	if cur.Leaf != 77 {
		t.Fatalf("deepBox leaf = %d, want 77", cur.Leaf)
	}

	doc := ujson.Acquire()
	if err := ujson.Read(&uhttp.Request{Body: bytes.NewReader(midValidJSON)}, doc); err != nil {
		t.Fatalf("Doc at depth %d (<= 10000) should succeed like stdlib, got: %v", midDepth+1, err)
	}
	if out, err := doc.MarshalJSON(); err != nil || !bytes.Equal(out, midValidJSON) {
		t.Fatalf("Doc at depth %d MarshalJSON mismatch: err=%v len=%d", midDepth+1, err, len(out))
	}
	ujson.Release(doc) // stackFrames cap > 1024 -> dropped to GC cleanly

	doc = ujson.Acquire()
	defer ujson.Release(doc)
	exact10000 := []byte(strings.Repeat("[", 10000) + "9" + strings.Repeat("]", 10000))
	if err := ujson.Read(&uhttp.Request{Body: bytes.NewReader(exact10000)}, doc); err != nil {
		t.Fatalf("Doc at exact 10000 stdlib depth failed: %v", err)
	}
	tooDeep10001 := []byte(strings.Repeat("[", 10001) + "9" + strings.Repeat("]", 10001))
	if err := ujson.Read(&uhttp.Request{Body: bytes.NewReader(tooDeep10001)}, doc); !errors.Is(err, ujson.ErrTooDeep) || doc.Root() != ujson.InvalidNode {
		t.Fatalf("Doc at depth 10001: err=%v root=%v, want ErrTooDeep & InvalidNode", err, doc.Root())
	}
	var generic any
	if err := ujson.Read(&uhttp.Request{Body: bytes.NewReader(tooDeep10001)}, &generic); !errors.Is(err, ujson.ErrTooDeep) {
		t.Fatalf("ordinary value at depth 10001: err=%v, want ErrTooDeep", err)
	}

	// Non-string object key / malformed escapes / bad numbers / trailing commas inside containers.
	for _, badObj := range []string{
		"\x0c{}",
		`{123:1}`,
		`{"a"}`,
		`{"a"   `,
		`{"a" 1}`,
		`{"":1,}`,
		`{"a":1,}`,
		`{"a":1, 2:3}`,
		`{"a":1 "b":2}`,
		`[1,]`,
		`[,1]`,
		`[1 2]`,
		`{"\q":1}`,
		`{"\n"`,
		`{"\n" 1}`,
		`["\q"]`,
		`"\"`,
		`"\`,
		`"\u12"`,
		`"\u123g"`,
		`"\uD800"`,
		`"\uD800x"`,
		`"\uD800\u123g"`,
		`"\uD800\u0041"`,
		`"\uD800\uD800"`,
		`"\uDC00"`,
		`"\uDC00\uD800"`,
		"\"raw\tctrl\"",
		"{\"raw\tkey\":1}",
		"\"\\n\x01\"",
		"\"\\n\xff\"",
		"{\"k\xff\":1}",
		"\"trunc\xe4\xb8\"",
		`tr`,
		`truX`,
		`fal`,
		`falsX`,
		`nu`,
		`nulX`,
		`-`,
		`-.5`,
		`+1`,
		`[01]`,
		`[-01]`,
		`[1.]`,
		`[1.x]`,
		`[1e]`,
		`[1e+]`,
		`[1E-x]`,
		`{"":1,"long_key_exceeding_32_bytes_0123456789":}`,
	} {
		if err := doc.UnmarshalJSON([]byte(badObj)); err == nil || doc.Root() != ujson.InvalidNode {
			t.Fatalf("expected Doc error on %q, got err=%v root=%v", badObj, err, doc.Root())
		}
	}

	// Valid whitespace, escaped/unescaped UTF-8 keys & values, forward-slash escape,
	// upper/lower hex escapes, valid surrogate pairs, and edge numbers (-0, 0e0, 1.5E+2).
	const richValid = " \t\r\n { \"\" : \"\" , \"spaced\" : [ -0 , 0e0 , 1.25E+2 , 3.5e-2 , \"\\/\\u004a\\u004F\\uD83D\\uDE80\" ] , \"价格表\" : \"🚀直出\" , \"\\u0043ity\" : \"a\\nb价格🚀end\" } \r\n "
	if err := doc.UnmarshalJSON([]byte(richValid)); err != nil {
		t.Fatalf("richValid UnmarshalJSON failed: %v", err)
	}
	richOut, err := doc.MarshalJSON()
	if err != nil || !json.Valid(richOut) {
		t.Fatalf("richValid MarshalJSON invalid: err=%v out=%s", err, richOut)
	}
	var richMap map[string]any
	if err := json.Unmarshal(richOut, &richMap); err != nil || richMap["价格表"] != "🚀直出" || richMap["City"] != "a\nb价格🚀end" {
		t.Fatalf("richValid semantic mismatch: err=%v map=%v out=%s", err, richMap, richOut)
	}

	// 2. 8-byte SWAR appendQuotedJSONString boundary matrix: escapes and UTF-8
	//    runes at every byte alignment 0..17 across 8-byte SWAR word lanes, plus
	//    empty strings "" and >32B strings/keys.
	specials := []string{`"`, `\`, "\n", "\r", "\t", "\b", "\f", "\x00", "\x1f", "<>&", "é", "🚀"}
	for padLen := 0; padLen <= 19; padLen++ {
		prefix := strings.Repeat("a", padLen)
		suffix := strings.Repeat("z", 17)
		for _, sp := range specials {
			val := prefix + sp + suffix
			key := "k_" + prefix + sp + "_key_over_32_bytes_0123456789"
			in, err := json.Marshal(map[string]string{key: val, "": ""})
			if err != nil {
				t.Fatal(err)
			}
			if err := doc.UnmarshalJSON(in); err != nil {
				t.Fatalf("SWAR unmarshal pad=%d sp=%q: %v", padLen, sp, err)
			}
			out, err := doc.MarshalJSON()
			if err != nil {
				t.Fatalf("SWAR marshal pad=%d sp=%q: %v", padLen, sp, err)
			}
			var got map[string]string
			if err := json.Unmarshal(out, &got); err != nil || got[key] != val || got[""] != "" {
				t.Fatalf("SWAR round-trip mismatch pad=%d sp=%q: err=%v got=%v out=%s", padLen, sp, err, got, out)
			}
		}
	}

	// 3. Content-Length digit lookup table across all 1..6 digit tiers (0..65536 & >65536)
	//    and both empty-header (h.Len()==0) and pre-populated header paths.
	mux := uhttp.NewServeMux()
	mux.HandleFunc("GET /cl/{n}", func(w uhttp.ResponseWriter, r *uhttp.Request) {
		n, _ := strconv.Atoi(r.PathValue("n"))
		if r.QueryValue("hdr") == "1" {
			w.Header().Set("X-Trace", "1")
		}
		_ = ujson.Write(w, uhttp.StatusOK, strings.Repeat("x", n))
	})
	addr := startTestServer(t, mux, uhttp.Options{})
	c, br := dialHTTP(t, addr)
	// String `"..."` adds 2 quote bytes, so n=0->2B(1d), n=8->10B(2d), n=98->100B(3d),
	// n=998->1000B(4d), n=9998->10000B(5d), n=65534->65536B(max table), n=65535->65537B(>table).
	for _, tc := range []struct {
		n   int
		hdr string
	}{
		{0, "0"},
		{7, "0"},
		{8, "1"},
		{97, "0"},
		{98, "1"},
		{997, "0"},
		{998, "1"},
		{9997, "0"},
		{9998, "1"},
		{65534, "0"},
		{65535, "1"},
	} {
		_, _ = fmt.Fprintf(c, "GET /cl/%d?hdr=%s HTTP/1.1\r\nHost: x\r\n\r\n", tc.n, tc.hdr)
		rsp := readHTTPResp(t, br, "GET")
		b, _ := io.ReadAll(rsp.Body)
		rsp.Body.Close()
		wantLen := tc.n + 2
		if rsp.StatusCode != 200 || len(b) != wantLen || rsp.ContentLength != int64(wantLen) {
			t.Fatalf("n=%d hdr=%s: status=%d cl=%d len=%d, want %d", tc.n, tc.hdr, rsp.StatusCode, rsp.ContentLength, len(b), wantLen)
		}
	}
}

func FuzzReadRequestParity(f *testing.F) {
	for _, s := range []string{
		`{}`,
		`{"id":123,"title":"hello\b\f\n\r\t\"\\","tags":["a","b"],"active":true}`,
		`"[[[[\\\"[[[["`,
		strings.Repeat("{", 515),
		`[1,2] extra`,
		"\"bad\xff\"",
		`1E700`,
		`{"":[],"":true}`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		docInline := ujson.Acquire()
		defer ujson.Release(docInline)
		errInline := ujson.Read(&uhttp.Request{Body: bytes.NewReader(raw)}, docInline)

		docStream := ujson.Acquire()
		defer ujson.Release(docStream)
		errStream := ujson.Read(&uhttp.Request{Body: io.NopCloser(bytes.NewReader(raw))}, docStream)

		if (errInline == nil) != (errStream == nil) {
			t.Fatalf("inline vs stream Read mismatch on %q: inline=%v stream=%v", raw, errInline, errStream)
		}
		if errInline != nil {
			if docInline.Root() != ujson.InvalidNode || docStream.Root() != ujson.InvalidNode {
				t.Fatalf("failed Read left non-empty Doc: inline=%v stream=%v", docInline.Root(), docStream.Root())
			}
			return
		}
		if !json.Valid(raw) {
			t.Fatalf("Read accepted invalid RFC 8259 JSON %q", raw)
		}
		outInline, err1 := docInline.MarshalJSON()
		outStream, err2 := docStream.MarshalJSON()
		if err1 != nil || err2 != nil || !bytes.Equal(outInline, outStream) || !json.Valid(outInline) {
			t.Fatalf("Read output mismatch: err1=%v err2=%v inline=%q stream=%q", err1, err2, outInline, outStream)
		}
	})
}

func FuzzDocRoundTrip(f *testing.F) {
	seeds := []string{
		`{}`,
		`[]`,
		`{"a":1,"b":[true,false,null,"hi\n\t\"\\\u0000🚀",3.14,-0,9007199254740991]}`,
		`[[],[{}],{"":[],"":{}}]`,
		`{"Name":1,"name":2,"dup":1,"dup":2}`,
		`"\u0041\uD83D\uDE80"`,
		strings.Repeat("[", 500) + "42" + strings.Repeat("]", 500),
		strings.Repeat("[", 520) + "42" + strings.Repeat("]", 520),
		`[1,2]trailing`,
		`1E1000`,
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		d := ujson.Acquire()
		defer ujson.Release(d)
		err := d.UnmarshalJSON(raw)
		if err != nil {
			if d.Root() != ujson.InvalidNode {
				t.Fatalf("failed UnmarshalJSON left dirty Root=%v", d.Root())
			}
			return
		}
		out, err := d.MarshalJSON()
		if err != nil {
			t.Fatalf("MarshalJSON failed after valid UnmarshalJSON: %v", err)
		}
		if !json.Valid(out) {
			t.Fatalf("Doc output %q is not valid RFC 8259 JSON", out)
		}
		d2 := ujson.Acquire()
		defer ujson.Release(d2)
		if err := d2.UnmarshalJSON(out); err != nil {
			t.Fatalf("second pass Doc.UnmarshalJSON failed on %q: %v", out, err)
		}
		out2, err := d2.MarshalJSON()
		if err != nil {
			t.Fatalf("second pass MarshalJSON failed: %v", err)
		}
		if !bytes.Equal(out, out2) {
			t.Fatalf("non-idempotent Doc round-trip:\nout1=%s\nout2=%s", out, out2)
		}
	})
}

type captureResponseWriter struct {
	hdr    uhttp.Header
	status int
	buf    bytes.Buffer
}

func (w *captureResponseWriter) reset() {
	for k := range w.hdr.All() {
		w.hdr.Del(string(k))
	}
	w.status = 0
	w.buf.Reset()
}

func (w *captureResponseWriter) Header() *uhttp.Header                        { return &w.hdr }
func (w *captureResponseWriter) WriteHeader(code int)                         { w.status = code }
func (w *captureResponseWriter) Status() int                                  { return w.status }
func (w *captureResponseWriter) Write(p []byte) (int, error)                  { return w.buf.Write(p) }
func (w *captureResponseWriter) WriteString(s string) (int, error)            { return w.buf.WriteString(s) }
func (w *captureResponseWriter) Flush() error                                 { return nil }
func (w *captureResponseWriter) SendFile(*os.File, int64, int64) (int64, error) { return 0, nil }
func (w *captureResponseWriter) WriteShared(*uio.SharedBuffer) (int, error)   { return 0, nil }
func (w *captureResponseWriter) Hijack() (uio.Conn, error)                    { return nil, nil }
func (w *captureResponseWriter) SwitchProtocols(string) (uio.Conn, error)     { return nil, nil }

type emptySubStruct struct{}

type middleEmptyStruct struct {
	E emptySubStruct `json:"e"`
}

type ratingSubStruct struct {
	Score int `json:"score"`
	Count int `json:"count"`
}

type allKindsStruct struct {
	unexported int
	Ignored    string          `json:"-"`
	DefaultKey string
	BTrue      bool            `json:"b_true"`
	BFalse     bool            `json:"b_false"`
	I          int             `json:"i"`
	I8         int8            `json:"i8"`
	I16        int16           `json:"i16"`
	I32        int32           `json:"i32"`
	I64        int64           `json:"i64"`
	U          uint            `json:"u"`
	U8         uint8           `json:"u8"`
	U16        uint16          `json:"u16"`
	U32        uint32          `json:"u32"`
	U64        uint64          `json:"u64"`
	Uptr       uintptr         `json:"uptr"`
	F32        float32         `json:"f32"`
	F64        float64         `json:"f64"`
	EmptyStr   string          `json:"empty_str"`
	SpecialStr string          `json:"$special.tag/name_1-2@3"`
	EmptyMid   middleEmptyStruct `json:"empty_mid"`
	EmptyLeaf  emptySubStruct  `json:"empty_leaf"`
	Rating     ratingSubStruct `json:"rating"`
	StrSlice   []string        `json:"str_slice"`
	IntSlice   []int           `json:"int_slice"`
	I64Slice   []int64         `json:"i64_slice"`
	U16Slice   []uint16        `json:"u16_slice"`
	SubSlice   []ratingSubStruct `json:"sub_slice"`
	PtrNil     *int            `json:"ptr_nil"`
	PtrVal     *int32          `json:"ptr_val"`
	PtrStruct  *ratingSubStruct `json:"ptr_struct"`
}

type cyclicPtrNode struct {
	ID   int            `json:"id"`
	Next *cyclicPtrNode `json:"next"`
}

type customTextVal string

func (c customTextVal) MarshalText() ([]byte, error) { return []byte("custom:" + string(c)), nil }

type ptrOnlyMarshaler struct {
	V int `json:"v"`
}

func (p *ptrOnlyMarshaler) MarshalJSON() ([]byte, error) {
	return []byte(`{"ptr_custom":true}`), nil
}

type recursiveTree []recursiveTree
type selfPtr *selfPtr
type namedNodePtr *namedCycleNode
type namedCycleNode struct {
	V    int          `json:"v"`
	Next namedNodePtr `json:"next"`
}
type envTreeNodeA struct {
	ID   int           `json:"id"`
	Next *envTreeNodeA `json:"next"`
}
type respEnvelopeA struct {
	Code int           `json:"code"`
	Data *envTreeNodeA `json:"data"`
}
type sliceTreeNodeB struct {
	ID   int             `json:"id"`
	Next *sliceTreeNodeB `json:"next"`
}
type mutualNodeList []mutualListNode
type mutualListNode struct {
	ID       int            `json:"id"`
	Children mutualNodeList `json:"children"`
}
type flatCycleValA struct {
	B *flatCycleValB `json:"b"`
}
type flatCycleValB struct {
	A flatCycleValA `json:"a"`
}
type myNamedByte byte
type depthChainNode struct {
	Strs []string        `json:"s"`
	U16s []uint16        `json:"u"`
	Next *depthChainNode `json:"n"`
}

type fallbackEmbeddedBase struct {
	Base int `json:"base"`
}

type fallbackCases struct {
	withOmit       struct{ A int `json:"a,omitempty"` }
	withUnicodeTag struct{ A int `json:"中文键"` }
	withBytes      struct{ B []byte `json:"b"` }
	withText       struct{ T customTextVal `json:"t"` }
	withEmbed      struct{ fallbackEmbeddedBase; X int `json:"x"` }
	withNumber     struct{ N json.Number `json:"n"` }
}

func TestCompiledStructAndSliceEncoderParityAndBoundaries(t *testing.T) {
	var cw captureResponseWriter

	// 1. Nil interface, typed nil struct pointer, non-struct pointer fallback,
	//    empty struct, only-empty nested struct.
	five := 5
	for _, tc := range []struct {
		v    any
		want string
	}{
		{nil, "null"},
		{(*allKindsStruct)(nil), "null"},
		{&five, "5"},
		{42, "42"},
		{&emptySubStruct{}, "{}"},
		{&middleEmptyStruct{}, `{"e":{}}`},
	} {
		cw.reset()
		if err := ujson.Write(&cw, uhttp.StatusOK, tc.v); err != nil {
			t.Fatalf("Write(%T) error: %v", tc.v, err)
		}
		if cw.buf.String() != tc.want {
			t.Fatalf("Write(%T) = %s, want %s", tc.v, cw.buf.String(), tc.want)
		}
	}

	// 2. Full primitive/nested-struct/slice/pointer matrix compared against
	//    ujson's stdlib fallback path (wrapping in a map forces stdlib encoder
	//    so v1/v2 nil-slice, UTF-8, U+2028/U+2029, and float rules are checked!).
	pv := int32(-32100)
	samples := []*allKindsStruct{
		{
			unexported: 99,
			Ignored:    "skip",
			DefaultKey: "hello <world> & \"friends\"\\\b\f\n\r\t\x01\u2028\u2029\ufffd🚀",
			BTrue:      true,
			BFalse:     false,
			I:          -42,
			I8:         math.MinInt8,
			I16:        math.MinInt16,
			I32:        math.MaxInt32,
			I64:        math.MinInt64,
			U:          42,
			U8:         math.MaxUint8,
			U16:        math.MaxUint16,
			U32:        math.MaxUint32,
			U64:        math.MaxUint64,
			Uptr:       12345678,
			F32:        1e-7, // exercises e-07 -> e-7 cleanup on float32
			F64:        3.25e-9,
			EmptyStr:   "",
			SpecialStr: "ok",
			Rating:     ratingSubStruct{Score: 48, Count: 127},
			StrSlice:   []string{"a", "", "b\"c"},
			IntSlice:   []int{1, -2, 3},
			I64Slice:   []int64{9007199254740991, -9007199254740991},
			U16Slice:   []uint16{10, 20},
			SubSlice:   []ratingSubStruct{{Score: 1, Count: 2}, {Score: 3, Count: 4}},
			PtrNil:     nil,
			PtrVal:     &pv,
			PtrStruct:  &ratingSubStruct{Score: 9, Count: 10},
		},
		// Zero/nil slices vs non-nil empty slices and large exponent floats.
		{
			F32:      1e22,
			F64:      1e21,
			StrSlice: nil,
			IntSlice: nil,
			I64Slice: nil,
			U16Slice: nil,
			SubSlice: nil,
		},
		{
			F32:      0,
			F64:      0.5,
			StrSlice: []string{},
			IntSlice: []int{},
			I64Slice: []int64{},
			U16Slice: []uint16{},
			SubSlice: []ratingSubStruct{},
		},
	}

	for idx, s := range samples {
		cw.reset()
		if err := ujson.Write(&cw, uhttp.StatusOK, s); err != nil {
			t.Fatalf("sample %d fast struct Write failed: %v", idx, err)
		}
		gotStruct := cw.buf.String()

		// Wrap in a 1-entry map to force the active stdlib encoder (v1 or v2)
		// for byte-exact parity comparison.
		cw.reset()
		if err := ujson.Write(&cw, uhttp.StatusOK, map[string]allKindsStruct{"v": *s}); err != nil {
			t.Fatalf("sample %d stdlib wrap Write failed: %v", idx, err)
		}
		wantWrapped := cw.buf.String()
		const prefix = `{"v":`
		if !strings.HasPrefix(wantWrapped, prefix) || !strings.HasSuffix(wantWrapped, "}") {
			t.Fatalf("unexpected wrapped output: %s", wantWrapped)
		}
		wantStruct := wantWrapped[len(prefix) : len(wantWrapped)-1]
		if gotStruct != wantStruct {
			t.Fatalf("sample %d parity mismatch:\ngot =%s\nwant=%s", idx, gotStruct, wantStruct)
		}
	}

	// 3. Top-level slice variations across every primitive & nested slice opKind,
	//    verified byte-for-byte against stdlib map wrapper in the active mode.
	var nilRatings []ratingSubStruct
	u8v := uint8(200)
	for _, sl := range []any{
		nilRatings,
		[]ratingSubStruct{},
		[]ratingSubStruct{{Score: 5, Count: 6}},
		[]bool{true, false},
		[]int{1, -2},
		[]int8{-8, 7},
		[]int16{-16, 15},
		[]int32{-32, 31},
		[]int64{-64, 63},
		[]uint{1, 2},
		[]*uint8{nil, &u8v},
		[]uint16{10, 20},
		[]uint32{30, 40},
		[]uint64{50, 60},
		[]uintptr{70, 80},
		[]float32{0, 1.5, 1e-7, 1e22},
		[]float64{0, math.Copysign(0, -1), 1.5, 1e-8, 1e22},
		[]string{"x", "y", "\u2028"},
		[][]string{nil, {}, {"a", "b"}},
		[][]int{nil, {}, {1, 2}},
		[][]int64{nil, {}, {3, 4}},
		[][]uint16{nil, {}, {5, 6}},
		[]map[string]int{{"k": 1}},
		[]byte("base64-bytes"),
	} {
		cw.reset()
		if err := ujson.Write(&cw, uhttp.StatusOK, sl); err != nil {
			t.Fatalf("Write(%T) failed: %v", sl, err)
		}
		gotSlice := cw.buf.String()
		var stdCW captureResponseWriter
		if err := ujson.Write(&stdCW, uhttp.StatusOK, map[string]any{"v": sl}); err != nil {
			t.Fatalf("stdlib Write(%T) failed: %v", sl, err)
		}
		stdOut := stdCW.buf.String()
		wantSlice := stdOut[len(`{"v":`) : len(stdOut)-1]
		if gotSlice != wantSlice {
			t.Fatalf("slice Write(%T) mismatch:\ngot =%s\nwant=%s", sl, gotSlice, wantSlice)
		}
	}

	// 3b. Invalid UTF-8 string parity between fast struct/slice encoder and active stdlib mode.
	badUTF8Obj := &allKindsStruct{DefaultKey: "prefix\xffsuffix", StrSlice: []string{"ok", "bad\xfe"}}
	var cwBadFast, cwBadStd captureResponseWriter
	errBadFast := ujson.Write(&cwBadFast, uhttp.StatusOK, badUTF8Obj)
	errBadStd := ujson.Write(&cwBadStd, uhttp.StatusOK, map[string]any{"v": *badUTF8Obj})
	if (errBadFast == nil) != (errBadStd == nil) {
		t.Fatalf("invalid UTF-8 error parity mismatch: fast=%v std=%v", errBadFast, errBadStd)
	}
	if errBadFast == nil {
		stdOut := cwBadStd.buf.String()
		if cwBadFast.buf.String() != stdOut[len(`{"v":`):len(stdOut)-1] {
			t.Fatalf("invalid UTF-8 output mismatch:\nfast=%s\nstd =%s", cwBadFast.buf.String(), stdOut)
		}
	}
	var cwBadSliceFast, cwBadSliceStd captureResponseWriter
	errSliceFast := ujson.Write(&cwBadSliceFast, uhttp.StatusOK, []string{"ok", "bad\xff"})
	errSliceStd := ujson.Write(&cwBadSliceStd, uhttp.StatusOK, map[string]any{"v": []string{"ok", "bad\xff"}})
	if (errSliceFast == nil) != (errSliceStd == nil) {
		t.Fatalf("invalid UTF-8 slice error parity mismatch: fast=%v std=%v", errSliceFast, errSliceStd)
	}

	// 4. Transactional error safety on NaN / Inf floats (both inside struct and inside slice)
	//    and cyclic pointer graphs (must return ErrTooDeep without mutating w).
	for _, badFloat := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		cw.reset()
		badS := &allKindsStruct{F64: badFloat}
		if err := ujson.Write(&cw, uhttp.StatusOK, badS); err == nil || cw.status != 0 || cw.hdr.Len() != 0 {
			t.Fatalf("expected transactional error on struct float %v, got err=%v status=%d", badFloat, err, cw.status)
		}
		cw.reset()
		if err := ujson.Write(&cw, uhttp.StatusOK, []float64{1.0, badFloat}); err == nil || cw.status != 0 {
			t.Fatalf("expected transactional error on slice float %v, got err=%v status=%d", badFloat, err, cw.status)
		}
		cw.reset()
		if err := ujson.Write(&cw, uhttp.StatusOK, []allKindsStruct{{F64: badFloat}}); err == nil || cw.status != 0 {
			t.Fatalf("expected transactional error on struct-slice float %v, got err=%v status=%d", badFloat, err, cw.status)
		}
	}
	cw.reset()
	badF32 := &allKindsStruct{F32: float32(math.NaN())}
	if err := ujson.Write(&cw, uhttp.StatusOK, badF32); err == nil || cw.status != 0 {
		t.Fatalf("expected transactional error on float32 NaN, got err=%v", err)
	}

	cyc := &cyclicPtrNode{ID: 1}
	cyc.Next = cyc
	cw.reset()
	if err := ujson.Write(&cw, uhttp.StatusOK, cyc); !errors.Is(err, ujson.ErrTooDeep) || cw.status != 0 {
		t.Fatalf("cyclic pointer Write: err=%v status=%d, want ErrTooDeep & uncommitted", err, cw.status)
	}

	// 5. Fallback cases (omitempty, non-ASCII tag, duplicate tag, []byte field,
	//    TextMarshaler field, anonymous embedded struct, json.Number, time.Duration,
	//    unexported-only struct, tagged unexported field) and concurrent compilation.
	var fb fallbackCases
	fb.withOmit.A = 1
	fb.withUnicodeTag.A = 2
	fb.withBytes.B = []byte("hi")
	fb.withText.T = "ok"
	fb.withEmbed.Base, fb.withEmbed.X = 5, 6
	fb.withNumber.N = json.Number("12345")
	for _, v := range []any{&fb.withOmit, &fb.withUnicodeTag, &fb.withBytes, &fb.withText, &fb.withEmbed, &fb.withNumber} {
		cw.reset()
		if err := ujson.Write(&cw, uhttp.StatusOK, v); err != nil || !json.Valid(cw.buf.Bytes()) {
			t.Fatalf("fallback Write(%T) err=%v out=%s", v, err, cw.buf.String())
		}
	}
	type durStruct struct {
		D time.Duration `json:"d"`
	}
	// Construct duplicate-tag and tagged-unexported structs dynamically so
	// `go vet` structtag passes cleanly while exercising runtime reflection.
	dupTagVal := reflect.New(reflect.StructOf([]reflect.StructField{
		{Name: "A", Type: reflect.TypeFor[int](), Tag: reflect.StructTag(`json:"x"`)},
		{Name: "B", Type: reflect.TypeFor[int](), Tag: reflect.StructTag(`json:"x"`)},
	})).Interface()
	unexpTaggedVal := reflect.New(reflect.StructOf([]reflect.StructField{
		{Name: "a", PkgPath: "github.com/urpc/uio/uhttp/ujson_test", Type: reflect.TypeFor[int](), Tag: reflect.StructTag(`json:"a"`)},
	})).Interface()
	for _, edge := range []any{dupTagVal, &durStruct{D: time.Second}, errors.New("opaque"), unexpTaggedVal} {
		var c1, c2 captureResponseWriter
		e1 := ujson.Write(&c1, uhttp.StatusOK, edge)
		e2 := ujson.Write(&c2, uhttp.StatusOK, map[string]any{"v": edge})
		if (e1 == nil) != (e2 == nil) {
			t.Fatalf("edge %T parity mismatch: fast=%v std=%v", edge, e1, e2)
		}
	}

	// 6. Recursive named slices (Tree []Tree), named pointer cycles, container-less
	//    recursive pointers (type P *P), zero-size struct slices + prealloc cap,
	//    trailing empty struct field, pointer-receiver marshaler on value subfield/slice,
	//    named []MyByte, *[]string, **int, and exact depth 10,000 vs 10,001 boundaries.
	type trailingEmptyStruct struct {
		A int            `json:"a"`
		E emptySubStruct `json:"e"`
	}
	type ptrSliceAndDoublePtr struct {
		PS1 *[]string `json:"ps1"`
		PS2 *[]string `json:"ps2"`
		PP  **int     `json:"pp"`
	}
	type valWithPtrMarshalerHolder struct {
		Sub ptrOnlyMarshaler   `json:"sub"`
		Arr []ptrOnlyMarshaler `json:"arr"`
	}
	type selfPtrHolder struct {
		P selfPtr `json:"p"`
	}
	var nilStrSlice []string
	xVal := 99
	xPtr := &xVal
	for _, adv := range []any{
		recursiveTree(nil),
		recursiveTree{},
		recursiveTree{recursiveTree{}, nil},
		&struct {
			T recursiveTree `json:"t"`
		}{T: recursiveTree{recursiveTree{}}},
		&namedCycleNode{V: 1, Next: &namedCycleNode{V: 2}},
		&respEnvelopeA{Code: 0, Data: &envTreeNodeA{ID: 1, Next: &envTreeNodeA{ID: 2}}},
		[]*sliceTreeNodeB{{ID: 1, Next: &sliceTreeNodeB{ID: 2}}},
		mutualNodeList{{ID: 1, Children: mutualNodeList{{ID: 2}}}},
		[]*flatCycleValB{{A: flatCycleValA{B: &flatCycleValB{}}}},
		&selfPtrHolder{P: nil},
		[]selfPtr{nil},
		([]emptySubStruct)(nil),
		[]emptySubStruct{},
		make([]emptySubStruct, 3),
		&trailingEmptyStruct{A: 7},
		&ptrSliceAndDoublePtr{PS1: nil, PS2: &nilStrSlice, PP: &xPtr},
		&valWithPtrMarshalerHolder{Sub: ptrOnlyMarshaler{V: 1}, Arr: []ptrOnlyMarshaler{{V: 2}}},
		[]myNamedByte{1, 2, 3},
	} {
		var cFast, cStd captureResponseWriter
		if err := ujson.Write(&cFast, uhttp.StatusOK, adv); err != nil {
			t.Fatalf("adv fast Write(%T) err: %v", adv, err)
		}
		if err := ujson.Write(&cStd, uhttp.StatusOK, map[string]any{"v": adv}); err != nil {
			t.Fatalf("adv stdlib Write(%T) err: %v", adv, err)
		}
		stdOut := cStd.buf.String()
		want := stdOut[len(`{"v":`) : len(stdOut)-1]
		if cFast.buf.String() != want {
			t.Fatalf("adv Write(%T) parity mismatch:\ngot =%s\nwant=%s", adv, cFast.buf.String(), want)
		}
	}

	// Cyclic recursive slice must return ErrTooDeep without stack overflow.
	cycTree := make(recursiveTree, 1)
	cycTree[0] = cycTree
	cw.reset()
	if err := ujson.Write(&cw, uhttp.StatusOK, cycTree); !errors.Is(err, ujson.ErrTooDeep) || cw.status != 0 {
		t.Fatalf("cyclic recursiveTree Write: err=%v status=%d, want ErrTooDeep", err, cw.status)
	}

	// Zero-size struct slice exceeding 1 MiB prealloc cap exercises overflow-safe cap clamp.
	cw.reset()
	if err := ujson.Write(&cw, uhttp.StatusOK, make([]emptySubStruct, 600000)); err != nil || cw.buf.Len() != 1+600000*3 {
		t.Fatalf("600k []emptySubStruct Write: err=%v len=%d", err, cw.buf.Len())
	}

	// Exact depth 10,000 acyclic struct chain: nil slices succeed; non-nil slice or depth 10,001 fails with ErrTooDeep.
	head := &depthChainNode{}
	cur := head
	for range 9999 {
		cur.Next = &depthChainNode{}
		cur = cur.Next
	}
	cw.reset()
	if err := ujson.Write(&cw, uhttp.StatusOK, head); err != nil {
		t.Fatalf("exact depth 10,000 with nil slices failed: %v", err)
	}
	cur.Strs = []string{}
	cw.reset()
	if err := ujson.Write(&cw, uhttp.StatusOK, head); !errors.Is(err, ujson.ErrTooDeep) {
		t.Fatalf("depth 10,000 + non-nil []string{} = %v, want ErrTooDeep", err)
	}
	cur.Strs = nil
	cur.Next = &depthChainNode{}
	cw.reset()
	if err := ujson.Write(&cw, uhttp.StatusOK, head); !errors.Is(err, ujson.ErrTooDeep) {
		t.Fatalf("depth 10,001 struct = %v, want ErrTooDeep", err)
	}

	type concurrentOnceStruct struct {
		A int      `json:"a"`
		B string   `json:"b"`
		C []string `json:"c"`
	}
	var wg sync.WaitGroup
	for g := range 24 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			var localCW captureResponseWriter
			v := &concurrentOnceStruct{A: id, B: " race ", C: []string{"x", "y"}}
			if err := ujson.Write(&localCW, uhttp.StatusOK, v); err != nil {
				t.Errorf("concurrent Write err: %v", err)
			}
		}(g)
	}
	wg.Wait()
}

func FuzzStructWriteMatchesStdlib(f *testing.F) {
	f.Add(int64(42), uint32(7), float64(3.25e-7), float32(1.5), true, "hello", "tag1", "tag2")
	f.Add(int64(math.MinInt64), uint32(math.MaxUint32), float64(1e21), float32(1e-7), false, "\"\\\n\t\x00<>&\u2028\u2029🚀", "", "b")
	f.Add(int64(0), uint32(0), math.Copysign(0, -1), float32(0), true, "bad\xffutf8", "\xfe", "ok")
	f.Fuzz(func(t *testing.T, i64 int64, u32 uint32, f64 float64, f32 float32, b bool, s, t1, t2 string) {
		type fuzzDTO struct {
			I64 int64           `json:"i64"`
			U32 uint32          `json:"u32"`
			F64 float64         `json:"f64"`
			F32 float32         `json:"f32"`
			B   bool            `json:"b"`
			S   string          `json:"s"`
			Sub ratingSubStruct `json:"sub"`
			Arr []string        `json:"arr"`
		}
		dto := fuzzDTO{
			I64: i64, U32: u32, F64: f64, F32: f32, B: b, S: s,
			Sub: ratingSubStruct{Score: int(u32), Count: int(i64 & 0xffff)},
			Arr: []string{t1, t2},
		}
		var cwFast, cwStd captureResponseWriter
		errFast := ujson.Write(&cwFast, uhttp.StatusOK, &dto)
		errStd := ujson.Write(&cwStd, uhttp.StatusOK, map[string]fuzzDTO{"d": dto})
		if (errFast == nil) != (errStd == nil) {
			t.Fatalf("error mismatch: fast=%v std=%v (dto=%+v)", errFast, errStd, dto)
		}
		if errFast != nil {
			return
		}
		stdOut := cwStd.buf.String()
		want := stdOut[len(`{"d":`) : len(stdOut)-1]
		if cwFast.buf.String() != want {
			t.Fatalf("output mismatch:\nfast=%s\nwant=%s", cwFast.buf.String(), want)
		}
	})
}
