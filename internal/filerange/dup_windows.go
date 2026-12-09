//go:build windows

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
	"os"
	"syscall"
)

// Dup returns an independent *os.File referring to the same open file handle
// as f, non-inheritable, so callers may close f while a queued file range
// continues reading from the duplicate.
//
// SyscallConn keeps f's handle alive under Go's fd reference lock and refuses
// closed files instead of passing f.Fd()'s ^uintptr(0) (-1), which aliases
// GetCurrentProcess()'s pseudo-handle in DuplicateHandle.
func Dup(f *os.File) (*os.File, error) {
	if f == nil {
		return nil, os.ErrInvalid
	}
	sc, err := f.SyscallConn()
	if err != nil {
		return nil, err
	}
	proc, err := syscall.GetCurrentProcess()
	if err != nil {
		return nil, err
	}
	var (
		dup    syscall.Handle
		dupErr error
	)
	if err := sc.Control(func(fd uintptr) {
		h := syscall.Handle(fd)
		if h == syscall.InvalidHandle {
			dupErr = os.ErrClosed
			return
		}
		dupErr = syscall.DuplicateHandle(proc, h, proc, &dup, 0, false, syscall.DUPLICATE_SAME_ACCESS)
	}); err != nil {
		return nil, err
	}
	if dupErr != nil {
		return nil, dupErr
	}
	return os.NewFile(uintptr(dup), f.Name()), nil
}
