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

// Package blockio adapts stream [uio.Conn] connections to blocking [net.Conn]
// and [io.Writer] semantics without changing the pure non-blocking uio kernel.
//
// A [Conn] sits on top of [uio.Handler] as an ordinary consumer built solely on
// uio's existing delivery, read-pause, and write-progress contracts. Blocking
// calls park only the caller's goroutine; the underlying connection's turn
// never blocks. Any stream uio connection works unchanged: plain TCP or Unix
// sockets, protocol layer stacks (such as utls or ukcp), and multiplexed
// streams (such as umux.Stream). Datagram connections and custom connections
// without read/write flow-control capabilities report [uio.ErrUnsupported].
//
// # When to use blockio
//
// Use blockio when a connection integrates with standard-library or third-party
// code that expects a [net.Conn] (such as net/http, bufio, gRPC, or RPC
// libraries), or when a callback-driven server wants blocking backpressure on
// the write side only (via [Writer]). For high-fanout, low-memory protocols
// where a goroutine per connection is undesired, stay on [uio.Handler].
//
// # Half-open connections and deadlines
//
// Set [uio.Events.AllowHalfOpen] to true when peers need to continue writing
// after receiving [io.EOF] or reading after calling [Conn.CloseWrite].
//
// [Conn.SetReadDeadline], [Conn.SetWriteDeadline], and [Conn.SetDeadline]
// follow [net.Conn] semantics: an expired deadline unblocks pending and future
// calls with [os.ErrDeadlineExceeded] without closing the underlying
// connection, so clearing or extending the deadline lets I/O continue.
//
// # File transfers and handoff
//
// [Conn.ReadFrom] fast-paths regular [*os.File] and [*io.LimitedReader] sources
// through [uio.SendFile] (zero-copy sendfile(2) on plain native streams),
// falling back automatically to backpressure-controlled chunked writes on
// layered, multiplexed, or portable stdio connections.
//
// [Conn.Detach] hands the underlying [uio.Conn] and any unread bytes already
// pulled into the adapter's window back to a non-blocking consumer such as
// ubridge.Bridge after a blocking handshake phase.
package blockio
