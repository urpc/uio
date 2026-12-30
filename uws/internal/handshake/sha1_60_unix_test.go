//go:build unix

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
	"os"
	"syscall"
	"testing"
	"unsafe"
)

// TestWriteAcceptKey24GuardPageBoundary places the 24-byte Sec-WebSocket-Key
// flush against an unmapped PROT_NONE page (unaligned by 8 bytes: pageSize-24)
// so any 1-byte overread beyond key[23] or beyond out[27] immediately faults.
func TestWriteAcceptKey24GuardPageBoundary(t *testing.T) {
	pageSize := os.Getpagesize()
	mem, err := syscall.Mmap(-1, 0, 2*pageSize, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		t.Skipf("mmap unavailable: %v", err)
	}
	defer func() { _ = syscall.Munmap(mem) }()

	if err := syscall.Mprotect(mem[pageSize:], syscall.PROT_NONE); err != nil {
		t.Fatalf("mprotect: %v", err)
	}

	const rfcKey = "dGhlIHNhbXBsZSBub25jZQ=="
	const rfcWant = "s3pPLMBiTxaQ9kYGzzhZRbK+xOo="

	keyStart := pageSize - 24
	copy(mem[keyStart:pageSize], rfcKey)
	keyView := unsafe.String(&mem[keyStart], 24)

	outMem, err := syscall.Mmap(-1, 0, 2*pageSize, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		t.Skipf("mmap out unavailable: %v", err)
	}
	defer func() { _ = syscall.Munmap(outMem) }()
	if err := syscall.Mprotect(outMem[pageSize:], syscall.PROT_NONE); err != nil {
		t.Fatalf("mprotect out: %v", err)
	}
	outSlice := outMem[pageSize-sha1Base64Size : pageSize]

	writeAcceptKey24(outSlice, keyView)
	if string(outSlice) != rfcWant {
		t.Fatalf("guard page result: got %q, want %q", outSlice, rfcWant)
	}
}
