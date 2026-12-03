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

package handshake

import (
	"bytes"
	"unsafe"
)

// Fast-path request-line shape and ASCII lookup tables.
var (
	fastRequestMethod = []byte("GET ")
	fastRequestProto  = []byte(" HTTP/1.1")

	fastTokenTable  [256]bool
	fastTargetTable [256]bool
	fastHostTable   [256]bool
)

func init() {
	for c := byte('a'); c <= 'z'; c++ {
		fastTokenTable[c] = true
		fastTargetTable[c] = true
		fastHostTable[c] = true
	}
	for c := byte('A'); c <= 'Z'; c++ {
		fastTokenTable[c] = true
		fastTargetTable[c] = true
		fastHostTable[c] = true
	}
	for c := byte('0'); c <= '9'; c++ {
		fastTokenTable[c] = true
		fastTargetTable[c] = true
		fastHostTable[c] = true
	}
	for _, c := range []byte("!#$%&'*+-.^_`|~") {
		fastTokenTable[c] = true
	}
	for _, c := range []byte("-._~!$&'()*+,;=:@/?") {
		fastTargetTable[c] = true
	}
	for _, c := range []byte(".-:[]") {
		fastHostTable[c] = true
	}
}

// parseServerRequestFastScan scans and validates one upgrade header block from
// the start of data up to maxBytes in a single pass, stopping at the empty
// line (\r\n\r\n). ok=false hands the block to the net/http parser, which keeps
// deciding exactly as it always has — error values included. Recognized header
// names and standard single-token values skip redundant character-table scans
// because their exact ASCII match already proves grammar validity.
func parseServerRequestFastScan(data []byte, maxBytes int) (Request, int, bool) {
	limit := data
	if maxBytes > 0 && len(limit) > maxBytes {
		limit = data[:maxBytes]
	}
	line, rest, ok := nextHeaderLine(limit)
	if !ok || !bytes.HasPrefix(line, fastRequestMethod) || !bytes.HasSuffix(line, fastRequestProto) ||
		len(line) <= len(fastRequestMethod)+len(fastRequestProto) {
		return Request{}, 0, false
	}
	if !validFastTarget(line[len(fastRequestMethod) : len(line)-len(fastRequestProto)]) {
		return Request{}, 0, false
	}

	var (
		hostSeen     bool
		upgradeOK    bool
		connectionOK bool
		versionSeen  int
		versionOK    bool
		keySeen      int
		key          string
		lengthSeen   bool
		protocols    []string
		extensions   []string
		terminated   bool
	)
	for len(rest) > 0 {
		line, rest, ok = nextHeaderLine(rest)
		if !ok {
			return Request{}, 0, false
		}
		if len(line) == 0 {
			terminated = true
			break
		}
		colon := bytes.IndexByte(line, ':')
		if colon <= 0 {
			return Request{}, 0, false
		}
		name := line[:colon]
		value := fastTrimOWS(line[colon+1:])
		matched := false
		switch len(name) {
		case 4:
			if fastEqualFoldASCII(name, "host") {
				if hostSeen || !validFastHost(value) {
					return Request{}, 0, false
				}
				hostSeen = true
				matched = true
			}
		case 6:
			if fastEqualFoldASCII(name, "expect") {
				// A non-empty Expect is rejected by the net/http path; an empty
				// one passes and may stay on the fast path.
				if len(value) != 0 {
					return Request{}, 0, false
				}
				matched = true
			}
		case 7:
			if fastEqualFoldASCII(name, "upgrade") {
				if fastEqualFoldASCII(value, "websocket") {
					upgradeOK = true
				} else {
					if !validFastValue(value) {
						return Request{}, 0, false
					}
					upgradeOK = upgradeOK || fastValueHasToken(value, "websocket")
				}
				matched = true
			}
		case 10:
			if fastEqualFoldASCII(name, "connection") {
				if fastEqualFoldASCII(value, "upgrade") {
					connectionOK = true
				} else {
					if !validFastValue(value) {
						return Request{}, 0, false
					}
					connectionOK = connectionOK || fastValueHasToken(value, "upgrade")
				}
				matched = true
			}
		case 14:
			if fastEqualFoldASCII(name, "content-length") {
				// Zero is what net/http exposes as ContentLength 0, which the
				// upgrade check accepts; anything else is left to net/http.
				if lengthSeen || len(value) != 1 || value[0] != '0' {
					return Request{}, 0, false
				}
				lengthSeen = true
				matched = true
			}
		case 17:
			if fastEqualFoldASCII(name, "sec-websocket-key") {
				if len(value) != 24 {
					return Request{}, 0, false
				}
				keySeen++
				key = unsafe.String(unsafe.SliceData(value), len(value))
				matched = true
			} else if fastEqualFoldASCII(name, "transfer-encoding") {
				// Any encoding, chunked included, fails the upgrade check in the
				// net/http path; let it decide.
				return Request{}, 0, false
			}
		case 21:
			if fastEqualFoldASCII(name, "sec-websocket-version") {
				versionSeen++
				versionOK = len(value) == 2 && value[0] == '1' && value[1] == '3'
				if !versionOK {
					return Request{}, 0, false
				}
				matched = true
			}
		case 22:
			if fastEqualFoldASCII(name, "sec-websocket-protocol") {
				if !validFastValue(value) {
					return Request{}, 0, false
				}
				protocols = append(protocols, string(value))
				matched = true
			}
		case 24:
			if fastEqualFoldASCII(name, "sec-websocket-extensions") {
				if !validFastValue(value) {
					return Request{}, 0, false
				}
				extensions = append(extensions, string(value))
				matched = true
			}
		}
		if !matched {
			if !validFastName(name) || !validFastValue(value) {
				return Request{}, 0, false
			}
		}
	}
	if !terminated || !hostSeen || !upgradeOK || !connectionOK ||
		versionSeen != 1 || !versionOK ||
		keySeen != 1 || !validKey24(key) {
		return Request{}, 0, false
	}
	var tokens []string
	if len(protocols) > 0 {
		var err error
		tokens, err = parseTokens(protocols)
		if err != nil {
			return Request{}, 0, false
		}
	}
	consumed := len(limit) - len(rest)
	return Request{Key: key, Subprotocols: tokens, Extensions: extensions, raw: data[:consumed]}, consumed, true
}

func validFastName(name []byte) bool {
	for i := 0; i < len(name); i++ {
		if !fastTokenTable[name[i]] {
			return false
		}
	}
	return true
}

func validFastValue(value []byte) bool {
	for i := 0; i < len(value); i++ {
		if c := value[i]; c != '\t' && (c < 0x20 || c >= 0x7f) {
			return false
		}
	}
	return true
}

func validKey24(key string) bool {
	if len(key) != 24 || key[22] != '=' || key[23] != '=' {
		return false
	}
	for i := 0; i < 22; i++ {
		if !base64CharTable[key[i]] {
			return false
		}
	}
	return true
}

// nextHeaderLine splits one \r\n-terminated line off data.
func nextHeaderLine(data []byte) (line, rest []byte, ok bool) {
	end := bytes.IndexByte(data, '\n')
	if end <= 0 || data[end-1] != '\r' {
		return nil, nil, false
	}
	return data[:end-1], data[end+1:], true
}

// fastTrimOWS trims the optional whitespace net/http's header reader trims.
func fastTrimOWS(value []byte) []byte {
	for len(value) > 0 && (value[0] == ' ' || value[0] == '\t') {
		value = value[1:]
	}
	for len(value) > 0 && (value[len(value)-1] == ' ' || value[len(value)-1] == '\t') {
		value = value[:len(value)-1]
	}
	return value
}

// fastValueHasToken mirrors headerHasToken over a raw value: comma-separated
// tokens, each trimmed and compared case-insensitively.
func fastValueHasToken(value []byte, want string) bool {
	for len(value) > 0 {
		token := value
		if i := bytes.IndexByte(value, ','); i >= 0 {
			token, value = value[:i], value[i+1:]
		} else {
			value = nil
		}
		if fastEqualFoldASCII(fastTrimOWS(token), want) {
			return true
		}
	}
	return false
}

func fastEqualFoldASCII(value []byte, want string) bool {
	if len(value) != len(want) {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != want[i] {
			return false
		}
	}
	return true
}

// validFastTarget accepts the origin-form request targets net/http is known to
// parse: an absolute path and a query, both over unreserved bytes and
// sub-delimiters. Everything else — percent escapes included — falls back.
func validFastTarget(target []byte) bool {
	if len(target) == 0 || target[0] != '/' {
		return false
	}
	for i := 0; i < len(target); i++ {
		if !fastTargetTable[target[i]] {
			return false
		}
	}
	return true
}

// validFastHost accepts the host values net/http is known to accept: a
// registered name or an IPv4/IPv6 literal with an optional port. Anything
// outside the set is left to net/http's own validation.
func validFastHost(host []byte) bool {
	if len(host) == 0 {
		return false
	}
	for i := 0; i < len(host); i++ {
		if !fastHostTable[host[i]] {
			return false
		}
	}
	return true
}
