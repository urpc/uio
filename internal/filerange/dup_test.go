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
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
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

// TestDupReadAtDoesNotDisturbOriginalOffset verifies that concurrent ReadAt on
// a duplicated handle never perturbs Read/Seek on the original *os.File (which
// on Windows regresses if Dup shares a kernel FILE_OBJECT via DuplicateHandle),
// for both read-only and read-write handles.
func TestDupReadAtDoesNotDisturbOriginalOffset(t *testing.T) {
	const fileSize = 256 << 10
	payload := make([]byte, fileSize)
	for off := 0; off < fileSize; off += 4 {
		binary.LittleEndian.PutUint32(payload[off:off+4], uint32(off))
	}

	for _, tc := range []struct {
		name string
		flag int
	}{
		{"rdonly", os.O_RDONLY},
		{"rdwr", os.O_RDWR},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), tc.name+".bin")
			if err := os.WriteFile(path, payload, 0o600); err != nil {
				t.Fatal(err)
			}
			f, err := os.OpenFile(path, tc.flag, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()

			dup, err := Dup(f)
			if err != nil {
				t.Fatalf("Dup: %v", err)
			}
			defer dup.Close()

			stop := make(chan struct{})
			errCh := make(chan error, 1)
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				buf := make([]byte, 32<<10)
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					default:
					}
					off := int64((i * (16 << 10)) % (fileSize - len(buf)))
					n, rerr := dup.ReadAt(buf, off)
					if rerr != nil || n != len(buf) || !bytes.Equal(buf, payload[off:off+int64(len(buf))]) {
						if rerr == nil {
							rerr = fmt.Errorf("ReadAt(off=%d) returned n=%d with mismatched bytes", off, n)
						}
						select {
						case errCh <- rerr:
						default:
						}
						return
					}
				}
			}()

			chunk := make([]byte, 8<<10)
			for round := range 20 {
				if _, err := f.Seek(0, io.SeekStart); err != nil {
					close(stop)
					wg.Wait()
					t.Fatalf("round %d Seek(0): %v", round, err)
				}
				var pos int64
				for pos < fileSize {
					n, rerr := f.Read(chunk)
					if rerr != nil {
						close(stop)
						wg.Wait()
						t.Fatalf("round %d Read at %d: n=%d err=%v", round, pos, n, rerr)
					}
					if !bytes.Equal(chunk[:n], payload[pos:pos+int64(n)]) {
						close(stop)
						wg.Wait()
						t.Fatalf("round %d Read at %d returned mismatched data (concurrent dup.ReadAt corrupted offset)", round, pos)
					}
					pos += int64(n)
					cur, serr := f.Seek(0, io.SeekCurrent)
					if serr != nil || cur != pos {
						close(stop)
						wg.Wait()
						t.Fatalf("round %d Seek(Cur) = (%d, %v), want %d", round, cur, serr, pos)
					}
				}
			}

			close(stop)
			wg.Wait()
			select {
			case rerr := <-errCh:
				t.Fatalf("concurrent dup.ReadAt failed: %v", rerr)
			default:
			}
		})
	}
}
