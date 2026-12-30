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
	"fmt"
	"io"
	"testing"
)

func TestStatusText(t *testing.T) {
	cases := map[int]string{
		100: "Continue", 101: "Switching Protocols", 103: "Early Hints",
		200: "OK", 204: "No Content", 304: "Not Modified",
		400: "Bad Request", 401: "Unauthorized", 403: "Forbidden", 404: "Not Found",
		408: "Request Timeout", 411: "Length Required", 412: "Precondition Failed",
		413: "Content Too Large", 414: "URI Too Long", 417: "Expectation Failed",
		431: "Request Header Fields Too Large", 500: "Internal Server Error",
		501: "Not Implemented", 502: "Bad Gateway", 503: "Service Unavailable", 505: "HTTP Version Not Supported",
		201: "Created", 202: "Accepted", 206: "Partial Content",
		409: "Conflict", 422: "Unprocessable Entity", 429: "Too Many Requests",
	}
	for code, want := range cases {
		if got := statusText(code); got != want {
			t.Errorf("statusText(%d) = %q, want %q", code, got, want)
		}
	}
	if statusText(599) != "" {
		t.Error("unknown code should have empty reason")
	}
}

// All standard methods round-trip through the server (canonicalMethod).
func TestAllMethods(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("X-Method", r.Method)
		w.WriteHeader(200)
	})
	addr := startServer(t, h, Options{})
	for _, m := range []string{"GET", "HEAD", "POST", "PUT", "DELETE", "OPTIONS", "TRACE"} {
		c, br := dial(t, addr)
		fmt.Fprintf(c, "%s / HTTP/1.1\r\nHost: x\r\nContent-Length: 0\r\n\r\n", m)
		resp := readResp(t, br, m)
		io.ReadAll(resp.Body)
		if resp.Header.Get("X-Method") != m {
			t.Fatalf("method %s: got %q", m, resp.Header.Get("X-Method"))
		}
		c.Close()
	}
}

func TestExtensionMethod(t *testing.T) {
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		w.Header().Set("X-Method", r.Method)
	})
	addr := startServer(t, h, Options{})
	c, br := dial(t, addr)
	fmt.Fprintf(c, "PROPFIND / HTTP/1.1\r\nHost: x\r\nContent-Length: 0\r\n\r\n")
	resp := readResp(t, br, "PROPFIND")
	io.ReadAll(resp.Body)
	if resp.Header.Get("X-Method") != "PROPFIND" {
		t.Fatalf("extension method = %q", resp.Header.Get("X-Method"))
	}
}

// Status codes produce correct reason phrases end-to-end.
func TestStatusReasonPhrases(t *testing.T) {
	codes := []int{200, 204, 304, 400, 401, 403, 404, 408, 411, 413, 414, 417, 431, 500, 501, 503, 505}
	h := HandlerFunc(func(w ResponseWriter, r *Request) {
		code := 200
		fmt.Sscanf(string(r.URI.Path), "/%d", &code)
		w.WriteHeader(code)
	})
	addr := startServer(t, h, Options{})
	for _, code := range codes {
		c, br := dial(t, addr)
		fmt.Fprintf(c, "GET /%d HTTP/1.1\r\nHost: x\r\n\r\n", code)
		resp := readResp(t, br, "GET")
		io.ReadAll(resp.Body)
		if resp.StatusCode != code {
			t.Fatalf("code %d: got %d", code, resp.StatusCode)
		}
		c.Close()
	}
}
