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
	"net/netip"

	"github.com/urpc/uio/internal/peeraddr"
)

type peerAddrGetter struct{}

type peerAddrAccess = peeraddr.Access[peerAddrGetter]

func (peerAddrGetter) GetPeerAddrPort(source any) (netip.AddrPort, bool) {
	if boundary, ok := source.(interface {
		connRemoteAddrPort() (netip.AddrPort, bool)
	}); ok {
		return boundary.connRemoteAddrPort()
	}
	return netip.AddrPort{}, false
}

func (l *layerNode) connRemoteAddrPort() (netip.AddrPort, bool) {
	if l == nil || l.stack == nil {
		return netip.AddrPort{}, false
	}
	return peeraddr.RemoteAddrPort(l.stack.socket)
}

func (s socketLower) connRemoteAddrPort() (netip.AddrPort, bool) {
	return peeraddr.RemoteAddrPort(s.Conn)
}
