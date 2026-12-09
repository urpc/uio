//go:build !windows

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

import (
	"errors"
	"syscall"
)

// isDatagramServerRecvRetry reports per-peer or transient receive errors that
// must not tear down a shared datagram listener serving other peers (for
// example, macOS/BSD ECONNRESET when a connected AF_UNIX SOCK_DGRAM peer
// closes, or ICMP-induced ECONNREFUSED/EHOSTUNREACH/ENETUNREACH on UDP).
func isDatagramServerRecvRetry(err error) bool {
	if errno, ok := err.(syscall.Errno); ok {
		switch errno {
		case syscall.EINTR,
			syscall.ECONNRESET,
			syscall.ECONNREFUSED,
			syscall.EHOSTUNREACH,
			syscall.ENETUNREACH,
			syscall.EMSGSIZE:
			return true
		}
		return false
	}
	return errors.Is(err, syscall.EINTR) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ENETUNREACH) ||
		errors.Is(err, syscall.EMSGSIZE)
}
