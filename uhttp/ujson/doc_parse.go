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

package ujson

import (
	"encoding/binary"
	"errors"
	"io"
	"math/bits"
	"unicode/utf16"
	"unicode/utf8"
)

var (
	errUnexpectedToken = errors.New("ujson: unexpected JSON token")
	errInvalidUTF8     = errors.New("ujson: invalid UTF-8 in JSON")
	errInvalidEscape   = errors.New("ujson: invalid escape sequence in JSON string")
	errTrailingTokens  = errors.New("ujson: trailing data after top-level JSON value")
)

// skipWS advances past RFC 8259 §2 whitespace (' ', '\t', '\n', '\r').
// In compact JSON, raw[i] > ' ' exits on the first byte comparison.
func skipWS(raw []byte, i int) int {
	for i < len(raw) && raw[i] <= ' ' {
		c := raw[i]
		if c != ' ' && c != '\n' && c != '\r' && c != '\t' {
			break
		}
		i++
	}
	return i
}

// unmarshalRawBytes parses a single RFC 8259 JSON value directly from an
// in-memory byte slice into d in one non-recursive pass without intermediate
// token-decoder state machines or per-string double scanning.
func (d *Doc) unmarshalRawBytes(raw []byte) error {
	d.Reset()
	i := skipWS(raw, 0)
	if i >= len(raw) {
		return io.ErrUnexpectedEOF
	}
	if cap(d.slab) < len(raw) && len(raw) <= maxPooledSlabCap {
		if c := raw[i]; c == '{' || c == '[' || c == '"' {
			d.slab = make([]byte, 0, min(len(raw)+64, maxPooledSlabCap))
		}
	}
	rootID, next, err := d.parseValue(raw, i)
	if err != nil {
		d.Reset()
		return err
	}
	if len(d.stackFrames) > 0 {
		next, err = d.parseContainers(raw, next)
		if err != nil {
			d.Reset()
			return err
		}
	}
	if skipWS(raw, next) != len(raw) {
		d.Reset()
		return errTrailingTokens
	}
	d.root = rootID
	d.hasRoot = true
	return nil
}

func (d *Doc) parseValue(raw []byte, i int) (NodeID, int, error) {
	switch raw[i] {
	case '"':
		off, ln, flag, next, err := d.scanString(raw, i)
		if err != nil {
			return InvalidNode, 0, err
		}
		id, err := d.addNode(docNode{kind: KindString, bval: flag, off: off, len: ln})
		return id, next, err
	case '{':
		if len(d.stackFrames) >= maxNestingDepth {
			return InvalidNode, 0, ErrTooDeep
		}
		id, err := d.addNode(docNode{kind: KindObject})
		if err != nil {
			return InvalidNode, 0, err
		}
		d.stackFrames = append(d.stackFrames, parseFrame{
			nodeIdx:  id,
			startPos: len(d.scratchMems),
			isObject: true,
		})
		return id, i + 1, nil
	case '[':
		if len(d.stackFrames) >= maxNestingDepth {
			return InvalidNode, 0, ErrTooDeep
		}
		id, err := d.addNode(docNode{kind: KindArray})
		if err != nil {
			return InvalidNode, 0, err
		}
		d.stackFrames = append(d.stackFrames, parseFrame{
			nodeIdx:  id,
			startPos: len(d.scratchIDs),
			isObject: false,
		})
		return id, i + 1, nil
	case 't':
		if i+4 > len(raw) {
			return InvalidNode, 0, io.ErrUnexpectedEOF
		}
		if string(raw[i:i+4]) != "true" {
			return InvalidNode, 0, errUnexpectedToken
		}
		id, err := d.addNode(docNode{kind: KindBool, bval: 1})
		return id, i + 4, err
	case 'f':
		if i+5 > len(raw) {
			return InvalidNode, 0, io.ErrUnexpectedEOF
		}
		if string(raw[i:i+5]) != "false" {
			return InvalidNode, 0, errUnexpectedToken
		}
		id, err := d.addNode(docNode{kind: KindBool, bval: 0})
		return id, i + 5, err
	case 'n':
		if i+4 > len(raw) {
			return InvalidNode, 0, io.ErrUnexpectedEOF
		}
		if string(raw[i:i+4]) != "null" {
			return InvalidNode, 0, errUnexpectedToken
		}
		id, err := d.addNode(docNode{kind: KindNull})
		return id, i + 4, err
	default:
		if raw[i] == '-' || uint(raw[i]-'0') < 10 {
			end, ok := scanNumberEnd(raw, i)
			if !ok {
				return InvalidNode, 0, errUnexpectedToken
			}
			off, ln, err := d.appendSlabBytes(raw[i:end])
			if err != nil {
				return InvalidNode, 0, err
			}
			id, err := d.addNode(docNode{kind: KindNumber, off: off, len: ln})
			return id, end, err
		}
		return InvalidNode, 0, errUnexpectedToken
	}
}

func (d *Doc) parseContainers(raw []byte, i int) (int, error) {
	for len(d.stackFrames) > 0 {
		i = skipWS(raw, i)
		if i >= len(raw) {
			return 0, io.ErrUnexpectedEOF
		}
		topIdx := len(d.stackFrames) - 1
		if d.stackFrames[topIdx].isObject {
			if !d.stackFrames[topIdx].afterItem {
				if raw[i] == '}' {
					d.stackFrames = d.stackFrames[:topIdx]
					i++
					continue
				}
				if raw[i] != '"' {
					return 0, errUnexpectedToken
				}
			} else {
				if raw[i] == '}' {
					startPos := d.stackFrames[topIdx].startPos
					nodeIdx := d.stackFrames[topIdx].nodeIdx
					mems := d.scratchMems[startPos:]
					count := len(mems)
					if uint64(len(d.members))+uint64(count) > maxSlabSize {
						return 0, errDocumentTooLarge
					}
					off := uint32(len(d.members))
					d.members = append(d.members, mems...)
					d.scratchMems = d.scratchMems[:startPos]
					d.nodes[nodeIdx].off = off
					d.nodes[nodeIdx].len = uint32(count)
					d.stackFrames = d.stackFrames[:topIdx]
					i++
					continue
				}
				if raw[i] != ',' {
					return 0, errUnexpectedToken
				}
				i = skipWS(raw, i+1)
				if i >= len(raw) {
					return 0, io.ErrUnexpectedEOF
				}
				if raw[i] != '"' {
					return 0, errUnexpectedToken
				}
			}

			kOff, kLen, afterColon, err := d.scanObjectKeyAndColon(raw, i)
			if err != nil {
				return 0, err
			}
			i = skipWS(raw, afterColon)
			if i >= len(raw) {
				return 0, io.ErrUnexpectedEOF
			}
			// Mark afterItem and reserve the parent's member slot before
			// parseValue, which may push a child container onto stackFrames.
			d.stackFrames[topIdx].afterItem = true
			memIdx := len(d.scratchMems)
			d.scratchMems = append(d.scratchMems, docMember{keyOff: kOff, keyLen: kLen})
			childID, nextI, err := d.parseValue(raw, i)
			if err != nil {
				return 0, err
			}
			d.scratchMems[memIdx].val = childID
			i = nextI
		} else {
			if !d.stackFrames[topIdx].afterItem {
				if raw[i] == ']' {
					d.stackFrames = d.stackFrames[:topIdx]
					i++
					continue
				}
			} else {
				if raw[i] == ']' {
					startPos := d.stackFrames[topIdx].startPos
					nodeIdx := d.stackFrames[topIdx].nodeIdx
					ids := d.scratchIDs[startPos:]
					count := len(ids)
					if uint64(len(d.elems))+uint64(count) > maxSlabSize {
						return 0, errDocumentTooLarge
					}
					off := uint32(len(d.elems))
					d.elems = append(d.elems, ids...)
					d.scratchIDs = d.scratchIDs[:startPos]
					d.nodes[nodeIdx].off = off
					d.nodes[nodeIdx].len = uint32(count)
					d.stackFrames = d.stackFrames[:topIdx]
					i++
					continue
				}
				if raw[i] != ',' {
					return 0, errUnexpectedToken
				}
				i = skipWS(raw, i+1)
				if i >= len(raw) {
					return 0, io.ErrUnexpectedEOF
				}
			}

			d.stackFrames[topIdx].afterItem = true
			elemIdx := len(d.scratchIDs)
			d.scratchIDs = append(d.scratchIDs, InvalidNode)
			childID, nextI, err := d.parseValue(raw, i)
			if err != nil {
				return 0, err
			}
			d.scratchIDs[elemIdx] = childID
			i = nextI
		}
	}
	return i, nil
}

func (d *Doc) appendSlabBytes(b []byte) (uint32, uint32, error) {
	if uint64(len(d.slab))+uint64(len(b)) > maxSlabSize {
		return 0, 0, errDocumentTooLarge
	}
	off := uint32(len(d.slab))
	d.slab = append(d.slab, b...)
	return off, uint32(len(b)), nil
}

// scanNumberEnd validates an RFC 8259 §6 number literal starting at raw[start]
// (`-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?`) and returns its end index.
func scanNumberEnd(raw []byte, start int) (int, bool) {
	n := len(raw)
	i := start
	if raw[i] == '-' {
		i++
		if i >= n {
			return 0, false
		}
	}
	if raw[i] == '0' {
		i++
		if i < n && uint(raw[i]-'0') < 10 {
			return 0, false
		}
	} else if raw[i] >= '1' && raw[i] <= '9' {
		i++
		for i < n && uint(raw[i]-'0') < 10 {
			i++
		}
	} else {
		return 0, false
	}
	if i < n && raw[i] == '.' {
		i++
		if i >= n || uint(raw[i]-'0') >= 10 {
			return 0, false
		}
		i++
		for i < n && uint(raw[i]-'0') < 10 {
			i++
		}
	}
	if i < n && (raw[i] == 'e' || raw[i] == 'E') {
		i++
		if i < n && (raw[i] == '+' || raw[i] == '-') {
			i++
		}
		if i >= n || uint(raw[i]-'0') >= 10 {
			return 0, false
		}
		i++
		for i < n && uint(raw[i]-'0') < 10 {
			i++
		}
	}
	return i, true
}

// advanceCleanPrintableASCII skips 8-byte spans of printable ASCII bytes
// (`0x20 <= b <= 0x7f`, `b != '"'`, `b != '\\'`) in a single 64-bit word test,
// using TZCNT to jump directly to the first non-clean byte within the word.
func advanceCleanPrintableASCII(raw []byte, i int) int {
	n := len(raw)
	for i+8 <= n {
		w := binary.LittleEndian.Uint64(raw[i:])
		x := w ^ 0x2222222222222222
		y := w ^ 0x5c5c5c5c5c5c5c5c
		mask := (w | (w - 0x2020202020202020) | (x - 0x0101010101010101) | (y - 0x0101010101010101)) & 0x8080808080808080
		if mask != 0 {
			return i + (bits.TrailingZeros64(mask) >> 3)
		}
		i += 8
	}
	for i < n {
		c := raw[i]
		if c < 0x20 || c >= 0x80 || c == '"' || c == '\\' {
			break
		}
		i++
	}
	return i
}

// scanString parses a JSON string starting at raw[quoteStart] == '"'.
// Strings without backslash escapes are stored verbatim with their surrounding
// quotes in d.slab (off points to the first content byte; flag = nodeFlagVerbatim)
// so serialization copies `"..."` out in a single memmove without re-scanning.
func (d *Doc) scanString(raw []byte, quoteStart int) (uint32, uint32, uint8, int, error) {
	n := len(raw)
	i := quoteStart + 1
	for {
		for i+8 <= n {
			w := binary.LittleEndian.Uint64(raw[i:])
			x := w ^ 0x2222222222222222
			y := w ^ 0x5c5c5c5c5c5c5c5c
			mask := (w | (w - 0x2020202020202020) | (x - 0x0101010101010101) | (y - 0x0101010101010101)) & 0x8080808080808080
			if mask != 0 {
				i += bits.TrailingZeros64(mask) >> 3
				goto checkStrByte
			}
			i += 8
		}
		for i < n {
			c := raw[i]
			if c < 0x20 || c >= 0x80 || c == '"' || c == '\\' {
				break
			}
			i++
		}
	checkStrByte:
		if i >= n {
			return 0, 0, 0, 0, io.ErrUnexpectedEOF
		}
		c := raw[i]
		if c == '"' {
			ln := i - (quoteStart + 1)
			if ln == 0 {
				return 0, 0, 0, i + 1, nil
			}
			wireLen := i + 1 - quoteStart
			if uint64(len(d.slab))+uint64(wireLen) > maxSlabSize {
				return 0, 0, 0, 0, errDocumentTooLarge
			}
			base := uint32(len(d.slab))
			d.slab = append(d.slab, raw[quoteStart:i+1]...)
			return base + 1, uint32(ln), nodeFlagVerbatim, i + 1, nil
		}
		if c == '\\' {
			off, ln, next, err := d.scanEscapedStringRemainder(raw, quoteStart+1, i)
			return off, ln, 0, next, err
		}
		if c < 0x20 {
			return 0, 0, 0, 0, errUnexpectedToken
		}
		r, width := utf8.DecodeRune(raw[i:])
		if r == utf8.RuneError && width == 1 {
			return 0, 0, 0, 0, errInvalidUTF8
		}
		i += width
	}
}

// scanObjectKeyAndColon parses an object member name starting at raw[quoteStart] == '"'
// together with its following ':' separator. Clean non-empty keys are stored as
// `"key":` in d.slab so serialization emits the quoted key and colon in one append.
func (d *Doc) scanObjectKeyAndColon(raw []byte, quoteStart int) (uint32, uint32, int, error) {
	n := len(raw)
	i := quoteStart + 1
	for {
		for i+8 <= n {
			w := binary.LittleEndian.Uint64(raw[i:])
			x := w ^ 0x2222222222222222
			y := w ^ 0x5c5c5c5c5c5c5c5c
			mask := (w | (w - 0x2020202020202020) | (x - 0x0101010101010101) | (y - 0x0101010101010101)) & 0x8080808080808080
			if mask != 0 {
				i += bits.TrailingZeros64(mask) >> 3
				goto checkKeyByte
			}
			i += 8
		}
		for i < n {
			c := raw[i]
			if c < 0x20 || c >= 0x80 || c == '"' || c == '\\' {
				break
			}
			i++
		}
	checkKeyByte:
		if i >= n {
			return 0, 0, 0, io.ErrUnexpectedEOF
		}
		c := raw[i]
		if c == '"' {
			ln := i - (quoteStart + 1)
			afterQuote := i + 1
			// Fast path for compact JSON (`"key":`): copy `"key":` straight from raw.
			if afterQuote < n && raw[afterQuote] == ':' {
				if ln == 0 {
					return 0, 0, afterQuote + 1, nil
				}
				if uint64(ln) > uint64(memberKeyLenMask) || uint64(len(d.slab))+uint64(ln)+3 > maxSlabSize {
					return 0, 0, 0, errDocumentTooLarge
				}
				base := uint32(len(d.slab))
				d.slab = append(d.slab, raw[quoteStart:afterQuote+1]...)
				return base + 1, uint32(ln) | memberKeyClean, afterQuote + 1, nil
			}
			colonIdx := skipWS(raw, afterQuote)
			if colonIdx >= n {
				return 0, 0, 0, io.ErrUnexpectedEOF
			}
			if raw[colonIdx] != ':' {
				return 0, 0, 0, errUnexpectedToken
			}
			if ln == 0 {
				return 0, 0, colonIdx + 1, nil
			}
			if uint64(ln) > uint64(memberKeyLenMask) || uint64(len(d.slab))+uint64(ln)+3 > maxSlabSize {
				return 0, 0, 0, errDocumentTooLarge
			}
			base := uint32(len(d.slab))
			d.slab = append(d.slab, raw[quoteStart:afterQuote]...)
			d.slab = append(d.slab, ':')
			return base + 1, uint32(ln) | memberKeyClean, colonIdx + 1, nil
		}
		if c == '\\' {
			off, ln, afterQuote, err := d.scanEscapedStringRemainder(raw, quoteStart+1, i)
			if err != nil {
				return 0, 0, 0, err
			}
			if uint64(ln) > uint64(memberKeyLenMask) {
				return 0, 0, 0, errDocumentTooLarge
			}
			colonIdx := skipWS(raw, afterQuote)
			if colonIdx >= n {
				return 0, 0, 0, io.ErrUnexpectedEOF
			}
			if raw[colonIdx] != ':' {
				return 0, 0, 0, errUnexpectedToken
			}
			return off, ln, colonIdx + 1, nil
		}
		if c < 0x20 {
			return 0, 0, 0, errUnexpectedToken
		}
		r, width := utf8.DecodeRune(raw[i:])
		if r == utf8.RuneError && width == 1 {
			return 0, 0, 0, errInvalidUTF8
		}
		i += width
	}
}

// scanEscapedStringRemainder unescapes a JSON string whose first backslash sits
// at raw[escPos] (with already-validated prefix raw[contentStart:escPos]) onto d.slab.
func (d *Doc) scanEscapedStringRemainder(raw []byte, contentStart, escPos int) (uint32, uint32, int, error) {
	n := len(raw)
	startSlab := len(d.slab)
	if escPos > contentStart {
		d.slab = append(d.slab, raw[contentStart:escPos]...)
	}
	i := escPos
	for {
		if i >= n {
			return 0, 0, 0, io.ErrUnexpectedEOF
		}
		c := raw[i]
		if c == '"' {
			ln := len(d.slab) - startSlab
			if ln == 0 {
				return 0, 0, i + 1, nil
			}
			if uint64(len(d.slab)) > maxSlabSize {
				return 0, 0, 0, errDocumentTooLarge
			}
			return uint32(startSlab), uint32(ln), i + 1, nil
		}
		if c == '\\' {
			if i+1 >= n {
				return 0, 0, 0, io.ErrUnexpectedEOF
			}
			switch raw[i+1] {
			case '"', '\\', '/':
				d.slab = append(d.slab, raw[i+1])
				i += 2
			case 'b':
				d.slab = append(d.slab, '\b')
				i += 2
			case 'f':
				d.slab = append(d.slab, '\f')
				i += 2
			case 'n':
				d.slab = append(d.slab, '\n')
				i += 2
			case 'r':
				d.slab = append(d.slab, '\r')
				i += 2
			case 't':
				d.slab = append(d.slab, '\t')
				i += 2
			case 'u':
				if i+6 > n {
					return 0, 0, 0, errInvalidEscape
				}
				v1, ok := parseHex4(raw[i+2 : i+6])
				if !ok {
					return 0, 0, 0, errInvalidEscape
				}
				i += 6
				r := rune(v1)
				if utf16.IsSurrogate(r) {
					if i+6 > n || raw[i] != '\\' || raw[i+1] != 'u' {
						return 0, 0, 0, errInvalidEscape
					}
					v2, ok := parseHex4(raw[i+2 : i+6])
					if !ok {
						return 0, 0, 0, errInvalidEscape
					}
					r = utf16.DecodeRune(r, rune(v2))
					if r == utf8.RuneError {
						return 0, 0, 0, errInvalidEscape
					}
					i += 6
				}
				d.slab = utf8.AppendRune(d.slab, r)
			default:
				return 0, 0, 0, errInvalidEscape
			}
			spanStart := i
			i = advanceCleanPrintableASCII(raw, i)
			if i > spanStart {
				d.slab = append(d.slab, raw[spanStart:i]...)
			}
			continue
		}
		if c < 0x20 {
			return 0, 0, 0, errUnexpectedToken
		}
		if c < 0x80 {
			spanStart := i
			i = advanceCleanPrintableASCII(raw, i)
			d.slab = append(d.slab, raw[spanStart:i]...)
			continue
		}
		r, width := utf8.DecodeRune(raw[i:])
		if r == utf8.RuneError && width == 1 {
			return 0, 0, 0, errInvalidUTF8
		}
		d.slab = append(d.slab, raw[i:i+width]...)
		i += width
	}
}

func parseHex4(b []byte) (uint16, bool) {
	var v uint16
	for i := range 4 {
		c := b[i]
		var d uint16
		switch {
		case c >= '0' && c <= '9':
			d = uint16(c - '0')
		case c >= 'a' && c <= 'f':
			d = uint16(c - 'a' + 10)
		case c >= 'A' && c <= 'F':
			d = uint16(c - 'A' + 10)
		default:
			return 0, false
		}
		v = (v << 4) | d
	}
	return v, true
}
