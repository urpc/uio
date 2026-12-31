//go:build !go1.27 || !goexperiment.jsonv2 || ujson_force_v1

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
	"bytes"
	"encoding/json"
	"io"
	"unicode/utf8"
)

func appendNilSliceJSON(dst []byte) []byte {
	return append(dst, "null"...)
}

func stepStructNonASCII(dst []byte, s string, start, i int) ([]byte, int, int, error) {
	r, width := utf8.DecodeRuneInString(s[i:])
	if r == utf8.RuneError && width == 1 {
		if i > start {
			dst = append(dst, s[start:i]...)
		}
		dst = append(dst, v1InvalidUTF8Replacement...)
		return dst, i + 1, i + 1, nil
	}
	if r == '\u2028' || r == '\u2029' {
		if i > start {
			dst = append(dst, s[start:i]...)
		}
		dst = append(dst, `\u202`...)
		dst = append(dst, hexDigits[r&0x0f])
		return dst, i + width, i + width, nil
	}
	return dst, start, i + width, nil
}

func unmarshalBytes(raw []byte, v any) error {
	if doc, ok := v.(*Doc); ok {
		if doc == nil {
			return errNilDoc
		}
		return doc.unmarshalRawBytes(raw)
	}
	if !utf8.Valid(raw) {
		return errInvalidUTF8
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return io.ErrUnexpectedEOF
	}
	return mapCodecErr(json.Unmarshal(raw, v))
}

func marshalToBuffer(buf *bytes.Buffer, v any) error {
	switch doc := v.(type) {
	case *Doc:
		return writeDocToBuffer(buf, doc)
	case Doc:
		return writeDocToBuffer(buf, &doc)
	}
	if handled, err := tryFastMarshalToBuffer(buf, v); handled {
		return err
	}
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return mapCodecErr(err)
	}
	if b := buf.Bytes(); len(b) > 0 && b[len(b)-1] == '\n' {
		buf.Truncate(len(b) - 1)
	}
	return nil
}
