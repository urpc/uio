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

// Package handshake parses, validates, and builds RFC 6455 HTTP upgrades.
package handshake

import (
	"bufio"
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/url"
	"strings"
)

const (
	webSocketGUID   = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	DefaultMaxBytes = 32 << 10
)

var (
	ErrBadRequest = errors.New("websocket: invalid handshake")
	ErrNotUpgrade = errors.New("websocket: not an upgrade request")
)

// ServerOptions controls request size and application origin policy.
type ServerOptions struct {
	MaxHeaderBytes int
	CheckOrigin    func(*http.Request) bool
	Subprotocols   []string
}

// Request is the validated subset of an HTTP upgrade needed to build the
// response and negotiate WebSocket features.
type Request struct {
	HTTP *http.Request
	// Key is the client's Sec-WebSocket-Key. From the fast path it references
	// the caller's input, as raw does.
	Key          string
	Subprotocols []string
	Extensions   []string

	// raw is the complete upgrade header block a fast-path parse consumed. It
	// references the caller's input, so the caller must keep that input alive
	// for as long as the request is used.
	raw []byte
}

// BuildHTTP returns the upgrade request as a net/http request, parsing the
// retained header block on first use. Requests that net/http parsed directly
// return their existing request.
func (r *Request) BuildHTTP() (*http.Request, error) {
	if r.HTTP != nil {
		return r.HTTP, nil
	}
	if len(r.raw) == 0 {
		return nil, ErrBadRequest
	}
	request, err := http.ReadRequest(newHeaderReader(r.raw))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadRequest, err)
	}
	return request, nil
}

// ParseServerRequest parses one complete HTTP/1.1 header from data. It returns
// io.ErrUnexpectedEOF while the bounded header is incomplete and reports the
// consumed byte count so callers can preserve early WebSocket frames.
func ParseServerRequest(data []byte, options ServerOptions) (Request, int, error) {
	maxBytes := options.MaxHeaderBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	// The fast path scans and validates a regular upgrade header block in a
	// single pass without net/http or a separate \r\n\r\n prescan. Anything
	// incomplete, oversized, or outside its grammar falls through to the
	// reference path below, keeping every error value identical.
	if options.CheckOrigin == nil {
		if request, consumed, ok := parseServerRequestFastScan(data, maxBytes); ok {
			return request, consumed, nil
		}
	}
	end := bytes.Index(data, []byte("\r\n\r\n"))
	if end < 0 {
		if len(data) > maxBytes {
			return Request{}, 0, ErrBadRequest
		}
		return Request{}, 0, io.ErrUnexpectedEOF
	}
	end += 4
	if end > maxBytes {
		return Request{}, 0, ErrBadRequest
	}
	return parseServerRequestNetHTTP(data[:end], options)
}

// parseServerRequestNetHTTP parses one complete upgrade header block with
// net/http and is the reference behavior for every request.
func parseServerRequestNetHTTP(block []byte, options ServerOptions) (Request, int, error) {
	reader := newHeaderReader(block)
	req, err := http.ReadRequest(reader)
	if err != nil {
		return Request{}, 0, fmt.Errorf("%w: %v", ErrBadRequest, err)
	}
	request, err := ValidateServerRequest(req, options)
	if err != nil {
		return Request{}, 0, err
	}
	return request, len(block), nil
}

// ValidateServerRequest validates an HTTP/1.1 WebSocket upgrade request that
// has already been parsed by net/http.
func ValidateServerRequest(req *http.Request, options ServerOptions) (Request, error) {
	if req == nil {
		return Request{}, ErrBadRequest
	}
	if req.Method != http.MethodGet || req.ProtoMajor != 1 || req.ProtoMinor != 1 {
		return Request{}, ErrNotUpgrade
	}
	if !headerHasToken(req.Header, "Upgrade", "websocket") ||
		!headerHasToken(req.Header, "Connection", "upgrade") {
		return Request{}, ErrNotUpgrade
	}
	if values := req.Header.Values("Sec-WebSocket-Version"); len(values) != 1 || strings.TrimSpace(values[0]) != "13" {
		return Request{}, ErrNotUpgrade
	}
	keys := req.Header.Values("Sec-WebSocket-Key")
	if len(keys) != 1 || !validKey(keys[0]) {
		return Request{}, ErrBadRequest
	}
	if req.ContentLength != 0 || len(req.TransferEncoding) != 0 || req.Header.Get("Expect") != "" {
		return Request{}, ErrBadRequest
	}
	if options.CheckOrigin != nil && !options.CheckOrigin(req) {
		return Request{}, ErrNotUpgrade
	}
	protocols, err := parseTokens(req.Header.Values("Sec-WebSocket-Protocol"))
	if err != nil {
		return Request{}, err
	}
	return Request{
		HTTP:         req,
		Key:          strings.TrimSpace(keys[0]),
		Subprotocols: protocols,
		Extensions:   req.Header.Values("Sec-WebSocket-Extensions"),
	}, nil
}

// ValidateServerHeaders validates an already-parsed HTTP/1.1 WebSocket upgrade
// request directly from its header sequence without re-parsing raw wire bytes
// or allocating a net/http.Request.
func ValidateServerHeaders(method string, protoMajor, protoMinor int, hasBody bool, headers iter.Seq2[[]byte, []byte]) (Request, error) {
	if method != http.MethodGet || protoMajor != 1 || protoMinor != 1 {
		return Request{}, ErrNotUpgrade
	}
	var (
		upgradeOK    bool
		connectionOK bool
		versionCount int
		versionOK    bool
		keyCount     int
		keyInvalid   bool
		key          string
		hasExpect    bool
		hasTE        bool
		rawProtocols []string
		extensions   []string
	)
	for name, val := range headers {
		switch len(name) {
		case 6:
			if fastEqualFoldASCII(name, "expect") && len(fastTrimOWS(val)) > 0 {
				hasExpect = true
			}
		case 7:
			if fastEqualFoldASCII(name, "upgrade") && bytesHasToken(val, "websocket") {
				upgradeOK = true
			}
		case 10:
			if fastEqualFoldASCII(name, "connection") && bytesHasToken(val, "upgrade") {
				connectionOK = true
			}
		case 17:
			if fastEqualFoldASCII(name, "sec-websocket-key") {
				keyCount++
				if keyCount == 1 {
					trimmed := fastTrimOWS(val)
					if bytesHasCTL(trimmed) {
						keyInvalid = true
					} else {
						key = string(trimmed)
					}
				}
			} else if fastEqualFoldASCII(name, "transfer-encoding") && len(fastTrimOWS(val)) > 0 {
				hasTE = true
			}
		case 21:
			if fastEqualFoldASCII(name, "sec-websocket-version") {
				versionCount++
				trimmed := fastTrimOWS(val)
				versionOK = len(trimmed) == 2 && trimmed[0] == '1' && trimmed[1] == '3'
			}
		case 22:
			if fastEqualFoldASCII(name, "sec-websocket-protocol") {
				rawProtocols = append(rawProtocols, string(val))
			}
		case 24:
			if fastEqualFoldASCII(name, "sec-websocket-extensions") {
				extensions = append(extensions, string(val))
			}
		}
	}
	if !upgradeOK || !connectionOK || versionCount != 1 || !versionOK {
		return Request{}, ErrNotUpgrade
	}
	if keyCount != 1 || keyInvalid || !validKey(key) {
		return Request{}, ErrBadRequest
	}
	if hasBody || hasExpect || hasTE {
		return Request{}, ErrBadRequest
	}
	protocols, err := parseTokens(rawProtocols)
	if err != nil {
		return Request{}, err
	}
	return Request{
		Key:          key,
		Subprotocols: protocols,
		Extensions:   extensions,
	}, nil
}

// ValidHeaderField reports whether name is a valid HTTP header token and value
// contains no ASCII control characters (RFC 9110 §5.5: HTAB is allowed, CTLs
// 0x00-0x08, 0x0a-0x1f, and 0x7f are rejected to prevent response splitting).
func ValidHeaderField(name, value string) bool {
	if !validToken(name) {
		return false
	}
	for i := 0; i < len(value); i++ {
		if c := value[i]; c != '\t' && (c < 0x20 || c == 0x7f) {
			return false
		}
	}
	return true
}

func bytesHasCTL(b []byte) bool {
	for _, c := range b {
		if c < 0x20 || c == 0x7f {
			return true
		}
	}
	return false
}

func bytesHasToken(val []byte, want string) bool {
	for len(val) > 0 {
		var part []byte
		if idx := bytes.IndexByte(val, ','); idx >= 0 {
			part, val = val[:idx], val[idx+1:]
		} else {
			part, val = val, nil
		}
		if fastEqualFoldASCII(fastTrimOWS(part), want) {
			return true
		}
	}
	return false
}

// BuildServerResponse allocates and returns an RFC 6455 upgrade response.
func BuildServerResponse(req Request, selectedSubprotocol string, extensions string) []byte {
	return AppendServerResponse(make([]byte, 0, ServerResponseSize(selectedSubprotocol, extensions)), req, selectedSubprotocol, extensions)
}

const sha1Base64Size = 28

const serverResponsePrefix = "HTTP/1.1 101 Switching Protocols\r\n" +
	"Upgrade: websocket\r\n" +
	"Connection: Upgrade\r\n" +
	"Sec-WebSocket-Accept: "

const baseServerResponseSize = len(serverResponsePrefix) + sha1Base64Size + len("\r\n\r\n")

// ServerResponseSize returns the exact number of bytes appended by
// AppendServerResponse.
func ServerResponseSize(selectedSubprotocol, extensions string) int {
	size := baseServerResponseSize
	if selectedSubprotocol != "" {
		size += len("Sec-WebSocket-Protocol: ") + len(selectedSubprotocol) + len("\r\n")
	}
	if extensions != "" {
		size += len("Sec-WebSocket-Extensions: ") + len(extensions) + len("\r\n")
	}
	return size
}

// ServerResponseSizeWithHeaders returns the exact number of bytes appended by
// AppendServerResponseWithHeaders.
func ServerResponseSizeWithHeaders(selectedSubprotocol, extensions string, extraHeaders [][2]string) int {
	size := ServerResponseSize(selectedSubprotocol, extensions)
	for _, kv := range extraHeaders {
		size += len(kv[0]) + len(": ") + len(kv[1]) + len("\r\n")
	}
	return size
}

// AppendServerResponseWithHeaders appends an RFC 6455 upgrade response to dst,
// including any caller-supplied extra response headers before the terminating
// blank line.
func AppendServerResponseWithHeaders(dst []byte, req Request, selectedSubprotocol, extensions string, extraHeaders [][2]string) []byte {
	if len(extraHeaders) == 0 {
		return AppendServerResponse(dst, req, selectedSubprotocol, extensions)
	}
	dst = append(dst, serverResponsePrefix...)
	dst = appendAcceptKey(dst, req.Key)
	dst = append(dst, "\r\n"...)
	if selectedSubprotocol != "" {
		dst = append(dst, "Sec-WebSocket-Protocol: "...)
		dst = append(dst, selectedSubprotocol...)
		dst = append(dst, "\r\n"...)
	}
	if extensions != "" {
		dst = append(dst, "Sec-WebSocket-Extensions: "...)
		dst = append(dst, extensions...)
		dst = append(dst, "\r\n"...)
	}
	for _, kv := range extraHeaders {
		dst = append(dst, kv[0]...)
		dst = append(dst, ": "...)
		dst = append(dst, kv[1]...)
		dst = append(dst, "\r\n"...)
	}
	return append(dst, "\r\n"...)
}

// AppendServerResponse appends an RFC 6455 upgrade response to dst.
func AppendServerResponse(dst []byte, req Request, selectedSubprotocol, extensions string) []byte {
	if selectedSubprotocol == "" && extensions == "" && cap(dst)-len(dst) >= baseServerResponseSize {
		off := len(dst)
		dst = dst[:off+baseServerResponseSize]
		copy(dst[off:], serverResponsePrefix)
		writeAcceptKey(dst[off+len(serverResponsePrefix):off+len(serverResponsePrefix)+sha1Base64Size], req.Key)
		dst[off+baseServerResponseSize-4] = '\r'
		dst[off+baseServerResponseSize-3] = '\n'
		dst[off+baseServerResponseSize-2] = '\r'
		dst[off+baseServerResponseSize-1] = '\n'
		return dst
	}
	dst = append(dst, serverResponsePrefix...)
	dst = appendAcceptKey(dst, req.Key)
	dst = append(dst, "\r\n"...)
	if selectedSubprotocol != "" {
		dst = append(dst, "Sec-WebSocket-Protocol: "...)
		dst = append(dst, selectedSubprotocol...)
		dst = append(dst, "\r\n"...)
	}
	if extensions != "" {
		dst = append(dst, "Sec-WebSocket-Extensions: "...)
		dst = append(dst, extensions...)
		dst = append(dst, "\r\n"...)
	}
	return append(dst, "\r\n"...)
}

// SelectSubprotocol returns the first valid supported protocol also offered by
// the peer, preserving server preference order.
func SelectSubprotocol(offered, supported []string) string {
	for _, want := range supported {
		if !validToken(want) {
			continue
		}
		for _, got := range offered {
			if want == got {
				return want
			}
		}
	}
	return ""
}

// BuildClientRequest validates inputs and builds one HTTP/1.1 upgrade request.
func BuildClientRequest(target *url.URL, key string, protocols []string, extensions string, header http.Header) ([]byte, error) {
	if target == nil || target.Host == "" || (target.Scheme != "ws" && target.Scheme != "wss") {
		return nil, ErrBadRequest
	}
	if !validKey(key) {
		return nil, ErrBadRequest
	}
	for _, protocol := range protocols {
		if !validToken(protocol) {
			return nil, ErrBadRequest
		}
	}
	path := target.EscapedPath()
	if path == "" {
		path = "/"
	}
	if target.RawQuery != "" {
		path += "?" + target.RawQuery
	}
	var b strings.Builder
	b.Grow(256)
	fmt.Fprintf(&b, "GET %s HTTP/1.1\r\n", path)
	fmt.Fprintf(&b, "Host: %s\r\n", target.Host)
	b.WriteString("Upgrade: websocket\r\nConnection: Upgrade\r\n")
	b.WriteString("Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: ")
	b.WriteString(key)
	b.WriteString("\r\n")
	if len(protocols) > 0 {
		b.WriteString("Sec-WebSocket-Protocol: ")
		b.WriteString(strings.Join(protocols, ", "))
		b.WriteString("\r\n")
	}
	if extensions != "" {
		b.WriteString("Sec-WebSocket-Extensions: ")
		b.WriteString(extensions)
		b.WriteString("\r\n")
	}
	writeHeader(&b, header)
	b.WriteString("\r\n")
	return []byte(b.String()), nil
}

// ValidateClientResponse parses and validates a server handshake response and
// returns its consumed bytes, selected subprotocol, and extension headers.
// The limit bounds the response's header; a refusal's short body, which the
// client waits for to report its reason, is bounded by MaxRejectBody on top.
func ValidateClientResponse(data []byte, key string, protocols []string, limits ...int) (int, string, []string, error) {
	maxBytes := responseLimit(limits)
	end := bytes.Index(data, []byte("\r\n\r\n"))
	if end < 0 {
		if len(data) > maxBytes {
			return 0, "", nil, ErrBadRequest
		}
		return 0, "", nil, io.ErrUnexpectedEOF
	}
	end += 4
	if end > maxBytes {
		return 0, "", nil, ErrBadRequest
	}
	reader := newHeaderReader(data[:end])
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		return 0, "", nil, fmt.Errorf("%w: %v", ErrBadRequest, err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		refused := &ResponseError{StatusCode: resp.StatusCode, Header: resp.Header}
		// A short body is the reason; wait for it rather than drop it.
		if size := resp.ContentLength; size > 0 && size <= MaxRejectBody {
			if len(data) < end+int(size) {
				return 0, "", nil, io.ErrUnexpectedEOF
			}
			refused.Body = append([]byte(nil), data[end:end+int(size)]...)
		}
		return 0, "", nil, refused
	}
	acceptValues := resp.Header.Values("Sec-WebSocket-Accept")
	if len(acceptValues) != 1 ||
		!headerHasToken(resp.Header, "Upgrade", "websocket") ||
		!headerHasToken(resp.Header, "Connection", "upgrade") ||
		strings.TrimSpace(acceptValues[0]) != acceptKey(key) {
		return 0, "", nil, ErrNotUpgrade
	}
	protocolValues := resp.Header.Values("Sec-WebSocket-Protocol")
	if len(protocolValues) > 1 {
		return 0, "", nil, ErrNotUpgrade
	}
	selected := ""
	if len(protocolValues) == 1 {
		selected = strings.TrimSpace(protocolValues[0])
	}
	if selected != "" && !contains(protocols, selected) {
		return 0, "", nil, ErrNotUpgrade
	}
	return end, selected, resp.Header.Values("Sec-WebSocket-Extensions"), nil
}

func responseLimit(limits []int) int {
	if len(limits) > 0 && limits[0] > 0 {
		return limits[0]
	}
	return DefaultMaxBytes
}

func newHeaderReader(data []byte) *bufio.Reader {
	return bufio.NewReaderSize(bytes.NewReader(data), len(data))
}

func acceptKey(key string) string {
	var encoded [sha1Base64Size]byte
	result := appendAcceptKey(encoded[:0], key)
	return string(result)
}

func writeAcceptKey(out []byte, key string) {
	if len(key) == 24 && len(out) >= sha1Base64Size {
		writeAcceptKey24(out, key)
		return
	}
	var challenge [64]byte
	if len(key)+len(webSocketGUID) > len(challenge) {
		h := sha1.New()
		_, _ = io.WriteString(h, key)
		_, _ = io.WriteString(h, webSocketGUID)
		base64.StdEncoding.Encode(out, h.Sum(nil))
		return
	}
	n := copy(challenge[:], key)
	n += copy(challenge[n:], webSocketGUID)
	sum := sha1.Sum(challenge[:n])
	base64.StdEncoding.Encode(out, sum[:])
}

func appendAcceptKey(dst []byte, key string) []byte {
	var encoded [sha1Base64Size]byte
	writeAcceptKey(encoded[:], key)
	return append(dst, encoded[:]...)
}

var base64CharTable = func() [256]bool {
	var t [256]bool
	for c := byte('A'); c <= 'Z'; c++ {
		t[c] = true
	}
	for c := byte('a'); c <= 'z'; c++ {
		t[c] = true
	}
	for c := byte('0'); c <= '9'; c++ {
		t[c] = true
	}
	t['+'] = true
	t['/'] = true
	return t
}()

func validKey(key string) bool {
	key = strings.TrimSpace(key)
	if len(key) != 24 {
		// Only a key the decoder skips line breaks in can decode to 16 bytes.
		decoded, err := base64.StdEncoding.DecodeString(key)
		return err == nil && len(decoded) == 16
	}
	if key[22] != '=' || key[23] != '=' {
		return false
	}
	for i := 0; i < 22; i++ {
		if !base64CharTable[key[i]] {
			return false
		}
	}
	return true
}

func parseTokens(values []string) ([]string, error) {
	var tokens []string
	for _, value := range values {
		for _, token := range strings.Split(value, ",") {
			token = strings.TrimSpace(token)
			if token != "" {
				if !validToken(token) {
					return nil, ErrBadRequest
				}
				tokens = append(tokens, token)
			}
		}
	}
	return tokens, nil
}

func validToken(value string) bool {
	if value == "" {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c <= 0x20 || c >= 0x7f {
			return false
		}
		switch c {
		case '(', ')', '<', '>', '@', ',', ';', ':', '\\', '"', '/', '[', ']', '?', '=', '{', '}':
			return false
		}
	}
	return true
}

func headerHasToken(header http.Header, name, want string) bool {
	for _, value := range header.Values(name) {
		for _, token := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(token), want) {
				return true
			}
		}
	}
	return false
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
