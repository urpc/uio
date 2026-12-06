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

package blockio

import (
	"context"
	"errors"
	"net"

	"github.com/urpc/uio"
)

// driver is the zero-allocation [uio.Handler] stored in raw.Userdata so hosts
// that forward callbacks to a Handler in userdata (such as uhttp after Hijack
// or SwitchProtocols) drive Conn unchanged without exposing callback methods
// on *Conn.
type driver Conn

func (d *driver) OnOpen(raw uio.Conn)           { _ = (*Conn)(d).bind(raw) }
func (d *driver) OnRead(raw uio.Conn) error     { (*Conn)(d).onRead(raw); return nil }
func (d *driver) OnTimer(uio.Conn) error        { return nil }
func (d *driver) OnClose(_ uio.Conn, err error) { (*Conn)(d).onClose(err) }

// Handler adapts every connection on the [uio.Events] it is installed on.
// Connections dialed via [Dial] are returned to Dial's caller; accepted or
// adopted connections are dispatched to Accept on a new goroutine when Accept
// is non-nil. Connections whose userdata already holds another [uio.Handler]
// (such as a ubridge relay leg) skip wrapping in OnOpen and have their
// subsequent OnRead, OnTimer, and OnClose callbacks forwarded unchanged.
type Handler struct {
	Accept func(*Conn)
}

// Of returns the [*Conn] installed on raw, or nil if none is installed.
func Of(raw uio.Conn) *Conn {
	if raw == nil {
		return nil
	}
	if d, ok := raw.Userdata().(*driver); ok {
		return (*Conn)(d)
	}
	return nil
}

// Wrap installs a blocking [*Conn] over an existing stream [uio.Conn] — for
// example an accepted or opened umux.Stream or a hijacked uhttp connection.
// raw's callbacks must reach the [uio.Handler] stored in raw.Userdata() (either
// through [Handler] or a host forwarding to userdata). Calling Wrap again on
// an already-wrapped connection returns the existing [*Conn].
func Wrap(raw uio.Conn) (*Conn, error) {
	if raw == nil {
		return nil, uio.ErrUnsupported
	}
	if c := Of(raw); c != nil {
		return c, nil
	}
	c := newConn()
	if err := c.bind(raw); err != nil {
		return nil, err
	}
	raw.SetUserdata((*driver)(c))
	if rawClosed(raw) {
		c.onClose(net.ErrClosed)
		return c, nil
	}
	if err := raw.Wake(); errors.Is(err, net.ErrClosed) && rawClosed(raw) {
		c.onClose(net.ErrClosed)
	}
	return c, nil
}

// Dial dials addr through ev, whose Handler must dispatch to this package's
// userdata driver (typically [&Handler{}]), and returns a bound [*Conn].
func Dial(ctx context.Context, ev *uio.Events, addr string, opts ...uio.DialOption) (*Conn, error) {
	if ev == nil {
		return nil, uio.ErrUnsupported
	}
	c := newConn()
	dialOpts := make([]uio.DialOption, 0, len(opts)+1)
	dialOpts = append(dialOpts, opts...)
	dialOpts = append(dialOpts, uio.WithUserdata((*driver)(c)))
	raw, err := ev.DialContext(ctx, addr, dialOpts...)
	if err != nil {
		return nil, err
	}
	if err := c.bind(raw); err != nil {
		_ = raw.Close()
		return nil, err
	}
	return c, nil
}

func (h *Handler) OnOpen(raw uio.Conn) {
	switch v := raw.Userdata().(type) {
	case *driver:
		v.OnOpen(raw) // dialed via Dial; caller owns the *Conn
		return
	case uio.Handler:
		return // owned by another driver (e.g. ubridge leg)
	}
	c := newConn()
	if err := c.bind(raw); err != nil {
		_ = raw.Close()
		return
	}
	raw.SetUserdata((*driver)(c))
	if h.Accept != nil {
		go h.Accept(c)
	}
}

func (h *Handler) OnRead(raw uio.Conn) error {
	if d, ok := raw.Userdata().(uio.Handler); ok {
		return d.OnRead(raw)
	}
	return nil
}

func (h *Handler) OnTimer(raw uio.Conn) error {
	if d, ok := raw.Userdata().(uio.Handler); ok {
		return d.OnTimer(raw)
	}
	return nil
}

func (h *Handler) OnClose(raw uio.Conn, err error) {
	if d, ok := raw.Userdata().(uio.Handler); ok {
		d.OnClose(raw, err)
	}
}

var _ uio.Handler = (*Handler)(nil)
