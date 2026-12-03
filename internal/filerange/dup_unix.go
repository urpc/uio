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

package filerange

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// Dup returns an independent *os.File referring to the same open file
// description as f, marked close-on-exec, so callers may close f while a
// queued file range continues reading from the duplicate.
//
// SyscallConn keeps f's fd alive under Go's fd reference lock and avoids
// f.Fd()'s side effect of switching the descriptor into blocking mode.
func Dup(f *os.File) (*os.File, error) {
	if f == nil {
		return nil, os.ErrInvalid
	}
	sc, err := f.SyscallConn()
	if err != nil {
		return nil, err
	}
	var (
		dupFD  int
		dupErr error
	)
	if err := sc.Control(func(fd uintptr) {
		dupFD, dupErr = unix.FcntlInt(fd, unix.F_DUPFD_CLOEXEC, 0)
		if dupErr == unix.EINVAL || dupErr == unix.ENOSYS {
			dupFD, dupErr = syscall.Dup(int(fd))
			if dupErr == nil {
				syscall.CloseOnExec(dupFD)
			}
		}
	}); err != nil {
		return nil, err
	}
	if dupErr != nil {
		return nil, dupErr
	}
	return os.NewFile(uintptr(dupFD), f.Name()), nil
}
