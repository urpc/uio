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
	"testing"
	"time"
)

func TestOptionsDefaults(t *testing.T) {
	var o Options
	if o.maxHeaderBytes() != defaultMaxHeaderBytes {
		t.Errorf("maxHeaderBytes = %d", o.maxHeaderBytes())
	}
	if o.maxHeaderCount() != defaultMaxHeaderCount {
		t.Errorf("maxHeaderCount = %d", o.maxHeaderCount())
	}
	if o.maxBodyBytes() != defaultMaxBodyBytes {
		t.Errorf("maxBodyBytes = %d", o.maxBodyBytes())
	}
	if o.headerTimeout() != defaultHeaderTimeout {
		t.Errorf("headerTimeout = %v", o.headerTimeout())
	}
	if o.bodyTimeout() != defaultBodyTimeout {
		t.Errorf("bodyTimeout = %v", o.bodyTimeout())
	}
	if o.idleTimeout() != defaultIdleTimeout {
		t.Errorf("idleTimeout = %v", o.idleTimeout())
	}
	if o.writeTimeout() != defaultWriteTimeout {
		t.Errorf("writeTimeout = %v", o.writeTimeout())
	}
	lim := o.limits()
	if lim.maxHeaderBytes != defaultMaxHeaderBytes || lim.maxHeaderCount != defaultMaxHeaderCount || lim.maxURILen != defaultMaxURILen {
		t.Errorf("limits = %+v", lim)
	}
}

func TestOptionsCustom(t *testing.T) {
	o := Options{
		MaxHeaderBytes: 1024,
		MaxHeaderCount: 10,
		MaxBodyBytes:   2048,
		HeaderTimeout:  time.Second,
		BodyTimeout:    2 * time.Second,
		IdleTimeout:    3 * time.Second,
		WriteTimeout:   4 * time.Second,
	}
	if o.maxHeaderBytes() != 1024 || o.maxHeaderCount() != 10 || o.maxBodyBytes() != 2048 {
		t.Errorf("custom limits not respected: %+v", o)
	}
	if o.headerTimeout() != time.Second || o.bodyTimeout() != 2*time.Second || o.idleTimeout() != 3*time.Second || o.writeTimeout() != 4*time.Second {
		t.Errorf("custom timeouts not respected")
	}
}

func TestHandlerFunc(t *testing.T) {
	called := false
	var h Handler = HandlerFunc(func(w ResponseWriter, r *Request) { called = true })
	h.ServeHTTP(nil, nil)
	if !called {
		t.Fatal("HandlerFunc not invoked")
	}
}
