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

// Package peeraddr exposes a zero-allocation netip.AddrPort lookup for
// module-internal protocol subpackages without widening the public uio.Conn
// interface.
package peeraddr

import "net/netip"

// Getter is the package-private capability backing Access.
type Getter interface {
	GetPeerAddrPort(source any) (netip.AddrPort, bool)
}

// Access is embedded as a zero-sized field on connection implementations to
// promote the module-internal RemoteAddrPort capability.
type Access[T Getter] struct{}

func (Access[T]) peerAddrBoundary(source any) (netip.AddrPort, bool) {
	var getter T
	return getter.GetPeerAddrPort(source)
}

// RemoteAddrPort returns source's peer address as a value netip.AddrPort
// without allocating a *net.TCPAddr or IP slice, when supported by source.
func RemoteAddrPort(source any) (netip.AddrPort, bool) {
	if access, ok := source.(interface {
		peerAddrBoundary(any) (netip.AddrPort, bool)
	}); ok {
		return access.peerAddrBoundary(source)
	}
	return netip.AddrPort{}, false
}
