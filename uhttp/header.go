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
	"iter"
	"strings"
	"unsafe"
)

// headerKV is one header field stored as strings. A parsed request's key/value
// alias the connection's head buffer zero-copy (valid for the handler call); a
// response header set by the handler holds the handler's own strings. Storing
// strings (not []byte) avoids a copy on every Set/Add and on every Get.
type headerKV struct {
	key   string
	value string
}

const (
	hdrHasCL      uint8 = 1 << iota // Content-Length was Set or Add'ed
	hdrHasTE                        // Transfer-Encoding was Set or Add'ed
	hdrHasTrailer                   // Trailer or Trailer:* was Set or Add'ed
	hdrDeleted                      // Del was called; presence bits may be stale
)

// Header is an ordered list of header fields with case-insensitive lookup. It
// is reused across requests on a connection (reset clears it without freeing).
// The zero value is ready to use.
type Header struct {
	kv    []headerKV
	flags uint8
}

func (h *Header) reset() {
	h.kv = h.kv[:0]
	h.flags = 0
}

// release empties the header and drops every entry's strings, which may view
// a closed connection's buffers, so a recycled array holds nothing of it.
func (h *Header) release() {
	clear(h.kv[:cap(h.kv)])
	h.kv = h.kv[:0]
	h.flags = 0
}

// clone returns a deep copy of h whose key and value strings no longer alias
// any connection head buffer.
func (h *Header) clone() Header {
	if len(h.kv) == 0 {
		return Header{flags: h.flags}
	}
	kv := make([]headerKV, len(h.kv))
	for i, e := range h.kv {
		kv[i] = headerKV{
			key:   strings.Clone(e.key),
			value: strings.Clone(e.value),
		}
	}
	return Header{kv: kv, flags: h.flags}
}

func (h *Header) noteKey(key string) {
	switch len(key) {
	case 14:
		if key == "Content-Length" {
			h.flags |= hdrHasCL
			return
		}
		h.noteKeySlow(key)
	case 17:
		if key == "Transfer-Encoding" {
			h.flags |= hdrHasTE
			return
		}
		h.noteKeySlow(key)
	case 7:
		if key == "Trailer" {
			h.flags |= hdrHasTrailer
			return
		}
		h.noteKeySlow(key)
	default:
		if len(key) > len(TrailerPrefix) && key[0] == 'T' {
			h.noteKeySlow(key)
		}
	}
}

//go:noinline
func (h *Header) noteKeySlow(key string) {
	switch len(key) {
	case 7:
		if equalFoldStrLower(key, "trailer") {
			h.flags |= hdrHasTrailer
			return
		}
	case 14:
		if equalFoldStrLower(key, "content-length") {
			h.flags |= hdrHasCL
			return
		}
	case 17:
		if equalFoldStrLower(key, "transfer-encoding") {
			h.flags |= hdrHasTE
			return
		}
	}
	if len(key) > len(TrailerPrefix) && key[0] == 'T' && key[:len(TrailerPrefix)] == TrailerPrefix {
		h.flags |= hdrHasTrailer
	}
}

// Len reports the number of header fields.
func (h *Header) Len() int { return len(h.kv) }

// Lookup returns the first value for key (case-insensitive) as a zero-copy
// []byte view. The view is read-only and valid only while the underlying
// storage lives (the handler call for request headers). ok is false if absent.
func (h *Header) Lookup(key string) ([]byte, bool) {
	for i := range h.kv {
		if equalFoldStr(h.kv[i].key, key) {
			return s2b(h.kv[i].value), true
		}
	}
	return nil, false
}

// Get returns the first value for key as a string, or "" when absent. No copy.
func (h *Header) Get(key string) string {
	for i := range h.kv {
		if equalFoldStr(h.kv[i].key, key) {
			return h.kv[i].value
		}
	}
	return ""
}

// Values returns all values for key (case-insensitive).
func (h *Header) Values(key string) []string {
	var out []string
	for i := range h.kv {
		if equalFoldStr(h.kv[i].key, key) {
			out = append(out, h.kv[i].value)
		}
	}
	return out
}

// Set replaces all values for key with one. No copy of key/value.
func (h *Header) Set(key, value string) {
	h.noteKey(key)
	if len(h.kv) == 0 {
		h.kv = append(h.kv, headerKV{key: key, value: value})
		return
	}
	for i := range h.kv {
		if equalFoldStr(h.kv[i].key, key) {
			h.kv[i].key = key
			h.kv[i].value = value
			// Drop any duplicate entries after the first match.
			out := h.kv[:i+1]
			for j := i + 1; j < len(h.kv); j++ {
				if !equalFoldStr(h.kv[j].key, key) {
					out = append(out, h.kv[j])
				}
			}
			h.kv = out
			return
		}
	}
	h.kv = append(h.kv, headerKV{key: key, value: value})
}

// Add appends a field. No copy of key/value.
func (h *Header) Add(key, value string) {
	h.noteKey(key)
	h.kv = append(h.kv, headerKV{key: key, value: value})
}

// Del removes all fields for key (case-insensitive).
func (h *Header) Del(key string) {
	n := len(h.kv)
	if n == 0 {
		return
	}
	out := h.kv[:0]
	for _, kv := range h.kv {
		if !equalFoldStr(kv.key, key) {
			out = append(out, kv)
		}
	}
	h.kv = out
	if len(out) == 0 {
		h.flags = 0
	} else if len(out) != n {
		h.flags |= hdrDeleted
	}
}

func sameStr(a, b string) bool {
	return len(a) == len(b) && unsafe.StringData(a) == unsafe.StringData(b)
}

// All returns an iterator over header fields in order, yielding zero-copy
// key/value []byte views. Mutating h during iteration via [Header.Del],
// [Header.Set], or [Header.Add] is safe and neither panics nor skips fields
// shifted by deleting the current or earlier keys.
func (h *Header) All() iter.Seq2[[]byte, []byte] {
	return func(yield func(key, value []byte) bool) {
		for i := 0; i < len(h.kv); {
			kv := h.kv[i]
			if !yield(s2b(kv.key), s2b(kv.value)) {
				return
			}
			if i < len(h.kv) && (sameStr(h.kv[i].key, kv.key) || equalFoldStr(h.kv[i].key, kv.key)) {
				i++
				continue
			}
			// h.kv was compacted during yield: if kv shifted left because an
			// earlier field was deleted, resume right after kv's new slot;
			// otherwise kv itself was deleted and slot i holds the next field.
			for j := min(i, len(h.kv)) - 1; j >= 0; j-- {
				if sameStr(h.kv[j].key, kv.key) && sameStr(h.kv[j].value, kv.value) {
					i = j + 1
					break
				}
			}
		}
	}
}

// addParsed appends a parsed field aliasing the head buffer zero-copy.
func (h *Header) addParsed(key, value []byte) {
	h.kv = append(h.kv, headerKV{key: b2s(key), value: b2s(value)})
}

// b2s aliases b as a string without copying. b must outlive the string and not
// be mutated while the string is used (the head buffer during a handler call).
func b2s(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(unsafe.SliceData(b), len(b))
}

// s2b aliases s as a read-only []byte without copying. The result must not be
// mutated (it backs an immutable string).
func s2b(s string) []byte {
	if len(s) == 0 {
		return nil
	}
	return unsafe.Slice(unsafe.StringData(s), len(s))
}

// equalFoldStr reports whether a and b are ASCII-equal case-insensitively.
func equalFoldStr(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// equalFold reports whether b equals the ASCII string s case-insensitively,
// without allocation.
func equalFold(b []byte, s string) bool {
	if len(b) != len(s) {
		return false
	}
	for i := range b {
		c := b[i]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		d := s[i]
		if 'A' <= d && d <= 'Z' {
			d += 'a' - 'A'
		}
		if c != d {
			return false
		}
	}
	return true
}

// equalFoldLower reports whether b equals the ASCII-lowercase string lower
// (whose letters are all 'a'..'z') case-insensitively, without allocation.
func equalFoldLower(b []byte, lower string) bool {
	if len(b) != len(lower) {
		return false
	}
	for i := 0; i < len(lower); i++ {
		c := b[i]
		if c != lower[i] && (c|0x20 != lower[i] || c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}

// equalFoldStrLower reports whether s equals the ASCII-lowercase string lower
// case-insensitively.
func equalFoldStrLower(s, lower string) bool {
	if len(s) != len(lower) {
		return false
	}
	for i := 0; i < len(lower); i++ {
		c := s[i]
		if c != lower[i] && (c|0x20 != lower[i] || c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}

// URI is a parsed request-target whose fields alias the head buffer.
type URI struct {
	Raw      []byte // the full request-target
	Scheme   []byte // absolute-form scheme (empty for origin-form)
	Host     []byte // authority (CONNECT / absolute-form)
	Path     []byte // path (origin / absolute-form)
	RawQuery []byte // query without the leading '?'
}

var (
	schemeHTTP  = []byte("http")
	schemeHTTPS = []byte("https")
	slashPath   = []byte("/")
)

// splitAbsoluteHTTP splits an absolute-form "http://" or "https://" prefix
// (case-insensitive per RFC 3986 §3.1), returning the canonical lowercase
// scheme slice and the remainder after "://".
func splitAbsoluteHTTP(raw []byte) (scheme, rest []byte, ok bool) {
	if len(raw) >= 7 && string(raw[4:7]) == "://" && equalFoldLower(raw[:4], "http") {
		return schemeHTTP, raw[7:], true
	}
	if len(raw) >= 8 && string(raw[5:8]) == "://" && equalFoldLower(raw[:5], "https") {
		return schemeHTTPS, raw[8:], true
	}
	return nil, nil, false
}
