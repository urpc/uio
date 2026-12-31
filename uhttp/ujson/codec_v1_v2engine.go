//go:build go1.27 && goexperiment.jsonv2 && ujson_force_v1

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
	jsonv2 "encoding/json/v2"
	"reflect"
)

// Under Go 1.27 with goexperiment.jsonv2 active, encoding/json is backed by the
// v2 engine: it dispatches jsonv2.MarshalerTo and replaces invalid UTF-8 bytes
// with raw UTF-8 U+FFFD ("\ufffd") when EscapeHTML is false.
const v1InvalidUTF8Replacement = "\ufffd"

var v2MarshalerToType = reflect.TypeFor[jsonv2.MarshalerTo]()

func hasCodecMarshaler(t reflect.Type) bool {
	return t.Implements(v2MarshalerToType)
}
