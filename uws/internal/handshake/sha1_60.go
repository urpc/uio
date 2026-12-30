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

import "math/bits"

const base64Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"

// sha1AcceptBlock1W is the complete 80-word SHA-1 message schedule for the
// second 64-byte block of any 60-byte WebSocket accept challenge
// (24-byte Sec-WebSocket-Key || 36-byte RFC 6455 GUID): 15 zero words followed
// by the fixed 480-bit length word. Precomputing it removes the second block's
// entire message expansion from every handshake.
var sha1AcceptBlock1W [80]uint32

func init() {
	sha1AcceptBlock1W[15] = 60 * 8 // 480 bits
	for i := 16; i < 80; i++ {
		sha1AcceptBlock1W[i] = bits.RotateLeft32(
			sha1AcceptBlock1W[i-3]^sha1AcceptBlock1W[i-8]^sha1AcceptBlock1W[i-14]^sha1AcceptBlock1W[i-16], 1,
		)
	}
}

// writeAcceptKey24 computes base64(SHA-1(key || webSocketGUID)) directly into
// out[:28] for a standard 24-byte Sec-WebSocket-Key. Avoiding crypto/sha1's
// generic streaming digest and base64.Encode skips padding copies, FIPS/boring
// hooks, and the second block's message schedule expansion.
func writeAcceptKey24(out []byte, key string) {
	_ = out[27]
	_ = key[23]

	var h [5]uint32
	sha1Accept24(&h, key)
	encodeAcceptBase64(out, h[0], h[1], h[2], h[3], h[4])
}

func sha1Accept24Generic(h *[5]uint32, key string) {
	_ = key[23]

	var w [80]uint32
	w[0] = uint32(key[0])<<24 | uint32(key[1])<<16 | uint32(key[2])<<8 | uint32(key[3])
	w[1] = uint32(key[4])<<24 | uint32(key[5])<<16 | uint32(key[6])<<8 | uint32(key[7])
	w[2] = uint32(key[8])<<24 | uint32(key[9])<<16 | uint32(key[10])<<8 | uint32(key[11])
	w[3] = uint32(key[12])<<24 | uint32(key[13])<<16 | uint32(key[14])<<8 | uint32(key[15])
	w[4] = uint32(key[16])<<24 | uint32(key[17])<<16 | uint32(key[18])<<8 | uint32(key[19])
	w[5] = uint32(key[20])<<24 | uint32(key[21])<<16 | uint32(key[22])<<8 | uint32(key[23])
	// "258EAFA5-E914-47DA-95CA-C5AB0DC85B11" + 0x80 padding byte + 3 zero bytes.
	w[6] = 0x32353845
	w[7] = 0x41464135
	w[8] = 0x2d453931
	w[9] = 0x342d3437
	w[10] = 0x44412d39
	w[11] = 0x3543412d
	w[12] = 0x43354142
	w[13] = 0x30444338
	w[14] = 0x35423131
	w[15] = 0x80000000

	for i := 16; i < 80; i++ {
		w[i] = bits.RotateLeft32(w[i-3]^w[i-8]^w[i-14]^w[i-16], 1)
	}

	h0, h1, h2, h3, h4 := uint32(0x67452301), uint32(0xEFCDAB89), uint32(0x98BADCFE), uint32(0x10325476), uint32(0xC3D2E1F0)
	h0, h1, h2, h3, h4 = sha1Compress(h0, h1, h2, h3, h4, &w)
	h[0], h[1], h[2], h[3], h[4] = sha1Compress(h0, h1, h2, h3, h4, &sha1AcceptBlock1W)
}

func encodeAcceptBase64(out []byte, h0, h1, h2, h3, h4 uint32) {
	_ = out[27]
	// Encode the 160-bit big-endian digest directly to 28 Base64 bytes.
	out[0] = base64Alphabet[h0>>26]
	out[1] = base64Alphabet[(h0>>20)&0x3f]
	out[2] = base64Alphabet[(h0>>14)&0x3f]
	out[3] = base64Alphabet[(h0>>8)&0x3f]

	v1 := (h0&0xff)<<16 | h1>>16
	out[4] = base64Alphabet[v1>>18]
	out[5] = base64Alphabet[(v1>>12)&0x3f]
	out[6] = base64Alphabet[(v1>>6)&0x3f]
	out[7] = base64Alphabet[v1&0x3f]

	v2 := (h1&0xffff)<<8 | h2>>24
	out[8] = base64Alphabet[v2>>18]
	out[9] = base64Alphabet[(v2>>12)&0x3f]
	out[10] = base64Alphabet[(v2>>6)&0x3f]
	out[11] = base64Alphabet[v2&0x3f]

	out[12] = base64Alphabet[(h2>>18)&0x3f]
	out[13] = base64Alphabet[(h2>>12)&0x3f]
	out[14] = base64Alphabet[(h2>>6)&0x3f]
	out[15] = base64Alphabet[h2&0x3f]

	out[16] = base64Alphabet[h3>>26]
	out[17] = base64Alphabet[(h3>>20)&0x3f]
	out[18] = base64Alphabet[(h3>>14)&0x3f]
	out[19] = base64Alphabet[(h3>>8)&0x3f]

	v5 := (h3&0xff)<<16 | h4>>16
	out[20] = base64Alphabet[v5>>18]
	out[21] = base64Alphabet[(v5>>12)&0x3f]
	out[22] = base64Alphabet[(v5>>6)&0x3f]
	out[23] = base64Alphabet[v5&0x3f]

	out[24] = base64Alphabet[(h4>>10)&0x3f]
	out[25] = base64Alphabet[(h4>>4)&0x3f]
	out[26] = base64Alphabet[(h4&0xf)<<2]
	out[27] = '='
}

func sha1Compress(h0, h1, h2, h3, h4 uint32, w *[80]uint32) (uint32, uint32, uint32, uint32, uint32) {
	a, b, c, d, e := h0, h1, h2, h3, h4

	for i := 0; i < 20; i += 5 {
		e = bits.RotateLeft32(a, 5) + (d ^ (b & (c ^ d))) + e + 0x5A827999 + w[i]
		b = bits.RotateLeft32(b, 30)
		d = bits.RotateLeft32(e, 5) + (c ^ (a & (b ^ c))) + d + 0x5A827999 + w[i+1]
		a = bits.RotateLeft32(a, 30)
		c = bits.RotateLeft32(d, 5) + (b ^ (e & (a ^ b))) + c + 0x5A827999 + w[i+2]
		e = bits.RotateLeft32(e, 30)
		b = bits.RotateLeft32(c, 5) + (a ^ (d & (e ^ a))) + b + 0x5A827999 + w[i+3]
		d = bits.RotateLeft32(d, 30)
		a = bits.RotateLeft32(b, 5) + (e ^ (c & (d ^ e))) + a + 0x5A827999 + w[i+4]
		c = bits.RotateLeft32(c, 30)
	}
	for i := 20; i < 40; i += 5 {
		e = bits.RotateLeft32(a, 5) + (b ^ c ^ d) + e + 0x6ED9EBA1 + w[i]
		b = bits.RotateLeft32(b, 30)
		d = bits.RotateLeft32(e, 5) + (a ^ b ^ c) + d + 0x6ED9EBA1 + w[i+1]
		a = bits.RotateLeft32(a, 30)
		c = bits.RotateLeft32(d, 5) + (e ^ a ^ b) + c + 0x6ED9EBA1 + w[i+2]
		e = bits.RotateLeft32(e, 30)
		b = bits.RotateLeft32(c, 5) + (d ^ e ^ a) + b + 0x6ED9EBA1 + w[i+3]
		d = bits.RotateLeft32(d, 30)
		a = bits.RotateLeft32(b, 5) + (c ^ d ^ e) + a + 0x6ED9EBA1 + w[i+4]
		c = bits.RotateLeft32(c, 30)
	}
	for i := 40; i < 60; i += 5 {
		e = bits.RotateLeft32(a, 5) + ((b & (c | d)) | (c & d)) + e + 0x8F1BBCDC + w[i]
		b = bits.RotateLeft32(b, 30)
		d = bits.RotateLeft32(e, 5) + ((a & (b | c)) | (b & c)) + d + 0x8F1BBCDC + w[i+1]
		a = bits.RotateLeft32(a, 30)
		c = bits.RotateLeft32(d, 5) + ((e & (a | b)) | (a & b)) + c + 0x8F1BBCDC + w[i+2]
		e = bits.RotateLeft32(e, 30)
		b = bits.RotateLeft32(c, 5) + ((d & (e | a)) | (e & a)) + b + 0x8F1BBCDC + w[i+3]
		d = bits.RotateLeft32(d, 30)
		a = bits.RotateLeft32(b, 5) + ((c & (d | e)) | (d & e)) + a + 0x8F1BBCDC + w[i+4]
		c = bits.RotateLeft32(c, 30)
	}
	for i := 60; i < 80; i += 5 {
		e = bits.RotateLeft32(a, 5) + (b ^ c ^ d) + e + 0xCA62C1D6 + w[i]
		b = bits.RotateLeft32(b, 30)
		d = bits.RotateLeft32(e, 5) + (a ^ b ^ c) + d + 0xCA62C1D6 + w[i+1]
		a = bits.RotateLeft32(a, 30)
		c = bits.RotateLeft32(d, 5) + (e ^ a ^ b) + c + 0xCA62C1D6 + w[i+2]
		e = bits.RotateLeft32(e, 30)
		b = bits.RotateLeft32(c, 5) + (d ^ e ^ a) + b + 0xCA62C1D6 + w[i+3]
		d = bits.RotateLeft32(d, 30)
		a = bits.RotateLeft32(b, 5) + (c ^ d ^ e) + a + 0xCA62C1D6 + w[i+4]
		c = bits.RotateLeft32(c, 30)
	}

	return h0 + a, h1 + b, h2 + c, h3 + d, h4 + e
}
