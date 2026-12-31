//go:build !go1.27 || !goexperiment.jsonv2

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

import "reflect"

// Legacy Go 1.26 encoding/json (and Go 1.27 with GOEXPERIMENT=nojsonv2) escapes
// invalid UTF-8 bytes as the 6-byte ASCII sequence \ufffd even when EscapeHTML
// is false, and has no encoding/json/v2 MarshalerTo interface.
const v1InvalidUTF8Replacement = `\ufffd`

func hasCodecMarshaler(reflect.Type) bool { return false }
