//go:build go1.27 && goexperiment.jsonv2 && !ujson_force_v1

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
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"reflect"
	"unicode/utf8"
)

var v2MarshalerToType = reflect.TypeFor[jsonv2.MarshalerTo]()

func hasCodecMarshaler(t reflect.Type) bool {
	return t.Implements(v2MarshalerToType)
}

func appendNilSliceJSON(dst []byte) []byte {
	return append(dst, '[', ']')
}

func stepStructNonASCII(dst []byte, s string, start, i int) ([]byte, int, int, error) {
	r, width := utf8.DecodeRuneInString(s[i:])
	if r == utf8.RuneError && width == 1 {
		return dst, 0, 0, errInvalidUTF8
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
	return mapCodecErr(jsonv2.Unmarshal(raw, v, jsontext.AllowDuplicateNames(true)))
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
	return mapCodecErr(jsonv2.MarshalWrite(buf, v, jsontext.AllowDuplicateNames(true)))
}

// UnmarshalJSONFrom implements encoding/json/v2.UnmarshalerFrom so a *Doc
// decoded directly via json/v2 or embedded inside a struct enforces the same
// arena invariants and ErrTooDeep mapping as Read.
func (d *Doc) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	val, err := dec.ReadValue()
	if err != nil {
		d.Reset()
		return mapCodecErr(err)
	}
	return d.unmarshalRawBytes(val)
}

// MarshalJSONTo implements encoding/json/v2.MarshalerTo on a value receiver so
// both *Doc and value Doc embedded inside structs, slices, or maps serialize
// directly into enc.
func (d Doc) MarshalJSONTo(enc *jsontext.Encoder) error {
	out, err := (&d).appendJSON(enc.AvailableBuffer())
	if err != nil {
		return err
	}
	return enc.WriteValue(jsontext.Value(out))
}
