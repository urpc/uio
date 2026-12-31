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
