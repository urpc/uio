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

package uio

import "testing"

// startServing starts ev serving and returns a stop function.
func startServing(t *testing.T, ev *Events) func() {
	t.Helper()
	started := make(chan struct{})
	ev.Hooks = FuncHandler{
		Start: func(*Events) { close(started) },
	}
	done := make(chan error, 1)
	go func() { done <- ev.Serve() }()
	<-started
	return func() {
		_ = ev.Close(nil)
		<-done
	}
}
