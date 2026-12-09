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

package uio

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

// isDatagramServerRecvRetry reports per-peer or transient receive errors that
// must not tear down a shared datagram listener serving other peers (most
// notably Windows WSAECONNRESET after an ICMP Port Unreachable from one peer).
func isDatagramServerRecvRetry(err error) bool {
	return errors.Is(err, syscall.EINTR) ||
		errors.Is(err, windows.WSAECONNRESET) ||
		errors.Is(err, windows.WSAECONNREFUSED) ||
		errors.Is(err, windows.WSAEHOSTUNREACH) ||
		errors.Is(err, windows.WSAENETUNREACH) ||
		errors.Is(err, windows.WSAEMSGSIZE)
}
