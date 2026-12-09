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

	"golang.org/x/sys/windows"
)

var (
	modkernel32    = windows.NewLazySystemDLL("kernel32.dll")
	procReOpenFile = modkernel32.NewProc("ReOpenFile")
)

// Dup returns an independent non-inheritable *os.File referring to the same
// underlying file as f, with its own kernel file pointer, so callers may close
// f or continue reading/seeking f concurrently while a queued file range reads
// from the duplicate via ReadAt.
//
// ReOpenFile is used instead of DuplicateHandle because DuplicateHandle shares
// a single kernel FILE_OBJECT (and CurrentByteOffset) between both handles:
// Go's blocking os.File.ReadAt on Windows emulates pread via Seek+ReadFile+Seek
// under each *os.File's private lock, which races with concurrent Read/Seek on
// f when both handles share one FILE_OBJECT.
//
// SyscallConn keeps f's handle alive under Go's fd reference lock and refuses
// closed files instead of passing f.Fd()'s ^uintptr(0) (-1).
func Dup(f *os.File) (*os.File, error) {
	if f == nil {
		return nil, os.ErrInvalid
	}
	if err := procReOpenFile.Find(); err != nil {
		return nil, err
	}
	sc, err := f.SyscallConn()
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
		r0, _, e1 := syscall.SyscallN(
			procReOpenFile.Addr(),
			uintptr(h),
			uintptr(windows.GENERIC_READ),
			uintptr(windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE),
			0,
		)
		dup = syscall.Handle(r0)
		if dup == syscall.InvalidHandle {
			if e1 != 0 {
				dupErr = e1
			} else {
				dupErr = syscall.EINVAL
			}
		}
	}); err != nil {
		return nil, err
	}
	if dupErr != nil {
		return nil, dupErr
	}
	return os.NewFile(uintptr(dup), f.Name()), nil
}
