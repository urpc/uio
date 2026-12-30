//go:build amd64 && !purego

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
	"unsafe"

	"golang.org/x/sys/cpu"
)

var useHardwareSHA1 = cpu.X86.HasSSSE3 && cpu.X86.HasSSE41 && cpuidHasSHANI()

func cpuidHasSHANI() bool

// sha1Accept24SHANI computes SHA-1(key[:24] || webSocketGUID) using x86 SHA-NI
// instructions without copying into a temporary padded message buffer.
//
//go:noescape
func sha1Accept24SHANI(h *[5]uint32, key *byte)

func sha1Accept24(h *[5]uint32, key string) {
	_ = key[23]
	if useHardwareSHA1 {
		sha1Accept24SHANI(h, unsafe.StringData(key))
		return
	}
	sha1Accept24Generic(h, key)
}
