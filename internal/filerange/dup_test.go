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

package filerange

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestDupIndependentOfOriginalClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dup.bin")
	want := []byte("hello duplicated file descriptor")
	if err := os.WriteFile(path, want, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	dup, err := Dup(f)
	if err != nil {
		_ = f.Close()
		t.Fatalf("Dup: %v", err)
	}
	defer dup.Close()
	if err := f.Close(); err != nil {
		t.Fatalf("close original: %v", err)
	}
	got := make([]byte, len(want))
	n, err := dup.ReadAt(got, 0)
	if err != nil || n != len(want) || !bytes.Equal(got, want) {
		t.Fatalf("ReadAt = (%d, %q, %v), want %q", n, got[:n], err, want)
	}
	if _, err := Dup(nil); err == nil {
		t.Fatal("Dup(nil) succeeded")
	}
	if _, err := Dup(f); err == nil {
		t.Fatal("Dup(closed file) succeeded")
	}
}
