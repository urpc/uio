//go:build go1.27 && goexperiment.jsonv2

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

package ujson_test

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/urpc/uio/uhttp"
	"github.com/urpc/uio/uhttp/ujson"
)

type onlyV2MarshalerStruct struct {
	X int `json:"x"`
}

func (m onlyV2MarshalerStruct) MarshalJSONTo(enc *jsontext.Encoder) error {
	return enc.WriteToken(jsontext.String("custom-v2-marshaler-to"))
}

func TestV2MarshalerToParityAcrossModes(t *testing.T) {
	v := &onlyV2MarshalerStruct{X: 42}
	var cwFast, cwStd captureResponseWriter
	if err := ujson.Write(&cwFast, uhttp.StatusOK, v); err != nil {
		t.Fatalf("fast Write error: %v", err)
	}
	if err := ujson.Write(&cwStd, uhttp.StatusOK, map[string]any{"v": v}); err != nil {
		t.Fatalf("stdlib Write error: %v", err)
	}
	stdOut := cwStd.buf.String()
	want := stdOut[len(`{"v":`) : len(stdOut)-1]
	if cwFast.buf.String() != want || want != `"custom-v2-marshaler-to"` {
		t.Fatalf("MarshalerTo parity mismatch: got=%s want=%s", cwFast.buf.String(), want)
	}
}
