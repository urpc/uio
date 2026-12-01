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
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"
)

// Dup returns an independent *os.File referring to the same open file
// description as f, marked close-on-exec, so callers may close f while a
// queued file range continues reading from the duplicate.
func Dup(f *os.File) (*os.File, error) {
	if f == nil {
		return nil, os.ErrInvalid
	}
	fd, err := unix.FcntlInt(f.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	runtime.KeepAlive(f)
	if err != nil {
		if err == unix.EINVAL || err == unix.ENOSYS {
			fd, err = syscall.Dup(int(f.Fd()))
			runtime.KeepAlive(f)
			if err != nil {
				return nil, err
			}
			syscall.CloseOnExec(fd)
		} else {
			return nil, err
		}
	}
	return os.NewFile(uintptr(fd), f.Name()), nil
}
