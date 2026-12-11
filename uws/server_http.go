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

package uws

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/internal/writecontrol"
	"github.com/urpc/uio/uhttp"
	"github.com/urpc/uio/uws/internal/compress"
	"github.com/urpc/uio/uws/internal/extension"
	"github.com/urpc/uio/uws/internal/handshake"
)

var _ http.Handler = (*Server)(nil)

const (
	httpErrorInvalidUpgrade   = "invalid WebSocket upgrade request"
	httpErrorServerNotServing = "server is not serving"
	httpErrorUnsupportedHTTP  = "only plain HTTP/1.1 TCP is supported"
	httpErrorCannotHijack     = "HTTP connection cannot be hijacked"
	httpErrorEarlyData        = "unexpected data before WebSocket upgrade"
)

// UpgradeOption configures a Server.UpgradeConn or Server.UpgradeUHTTP handoff.
type UpgradeOption func(*upgradeOptions)

type upgradeOptions struct {
	userdata any
}

func applyUpgradeOptions(opts []UpgradeOption) upgradeOptions {
	var o upgradeOptions
	for _, fn := range opts {
		if fn != nil {
			fn(&o)
		}
	}
	return o
}

// WithUpgradeUserdata attaches initial userdata to the upgraded Conn before
// Handler.OnOpen runs and before the owning server's event loops start
// delivering frames. When Server.Authorize is also configured and returns a
// non-nil userdata value, Authorize's value takes precedence.
func WithUpgradeUserdata(value any) UpgradeOption {
	return func(o *upgradeOptions) {
		o.userdata = value
	}
}

// httpUpgrade freezes the validated HTTP request and negotiated response until
// the upgraded socket reaches its UIO OnOpen callback.
type httpUpgrade struct {
	request      handshake.Request
	uhttpReq     *uhttp.Request // non-nil for UpgradeUHTTP; cleared when OnOpen returns
	protocol     string
	extensions   string
	extraHeaders [][2]string
	compression  compress.Params
}

// ServeHTTP upgrades a plain HTTP/1.1 TCP connection and transfers it from
// net/http to the Server's UIO event loops. Serve must already be running. TLS
// and HTTP/2 are not supported.
func (s *Server) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if request == nil {
		writeHTTPError(writer, http.StatusBadRequest, httpErrorInvalidUpgrade)
		return
	}
	if !s.ready.Load() {
		writeHTTPError(writer, http.StatusInternalServerError, httpErrorServerNotServing)
		return
	}
	if request.TLS != nil || request.ProtoMajor != 1 {
		writeHTTPError(writer, http.StatusNotImplemented, httpErrorUnsupportedHTTP)
		return
	}

	config := s.config
	parsed, err := handshake.ValidateServerRequest(request, handshake.ServerOptions{
		CheckOrigin: config.checkOrigin,
	})
	if err != nil {
		config.stats.noteRejectedUpgrade()
		writeHTTPError(writer, http.StatusBadRequest, httpErrorInvalidUpgrade)
		return
	}
	var userdata any
	if authorize := config.authorize; authorize != nil {
		if userdata, err = authorize(request); err != nil {
			config.stats.noteRejectedUpgrade()
			writeRejection(writer, &authorizeError{err})
			return
		}
	}
	upgrade, err := prepareHTTPUpgrade(parsed, config)
	if err != nil {
		config.stats.noteRejectedUpgrade()
		writeHTTPError(writer, http.StatusBadRequest, httpErrorInvalidUpgrade)
		return
	}
	if !s.ready.Load() {
		writeHTTPError(writer, http.StatusInternalServerError, httpErrorServerNotServing)
		return
	}

	conn, buffered, err := http.NewResponseController(writer).Hijack()
	if err != nil {
		writeHTTPError(writer, http.StatusInternalServerError, httpErrorCannotHijack)
		return
	}
	if buffered == nil || buffered.Reader.Buffered() != 0 || buffered.Writer.Buffered() != 0 {
		rejectHijacked(conn, buffered, httpErrorEarlyData)
		return
	}
	tcpConn, ok := conn.(*net.TCPConn)
	if !ok {
		rejectHijacked(conn, buffered, httpErrorUnsupportedHTTP)
		return
	}

	wsConn := s.newConnection(nil)
	wsConn.userData = userdata
	wsConn.handshake.Store(&handshakeState{upgrade: upgrade})
	// A handoff is HTTP/1.1 plaintext (ServeHTTP refuses TLS requests):
	// when the Server's own accepts speak TLS, this connection's chain
	// leaves it out.
	var opts []uio.AdoptOption
	if s.opts.TLSConfig != nil {
		opts = append(opts, uio.WithLayers(uio.PassThroughLayer))
	}
	_, err = s.events.Adopt(tcpConn, append(opts, uio.WithUserdata(wsConn))...)
	if err != nil {
		return
	}
}

func prepareHTTPUpgrade(request handshake.Request, config *connConfig) (*httpUpgrade, error) {
	protocol := handshake.SelectSubprotocol(request.Subprotocols, config.subprotocols)
	params, extensions, err := extension.NegotiateServerWithPolicy(
		request.Extensions,
		config.compressionEnabled,
		!config.compressionContextTakeover,
	)
	if err != nil {
		return nil, err
	}
	params.Level = config.compressionLevel
	return &httpUpgrade{
		request:     request,
		protocol:    protocol,
		extensions:  extensions,
		compression: params,
	}, nil
}

// openHTTPConnection completes an already validated hijacked upgrade after UIO
// owns the descriptor. handshakeState remains published through notifyOpen so
// Conn.Request is valid for that callback, then the whole state is released.
func (s *Server) openHTTPConnection(conn *Conn, state *handshakeState, startHeartbeat bool) error {
	raw := conn.raw
	upgrade := state.upgrade
	if upgrade.compression.Enabled {
		params := upgrade.compression
		conn.state.And(^stateFastSend)
		conn.compression = &compressionState{
			encoder: compress.NewEncoderWithWindow(params.Level, params.ServerNoContextTakeover, params.ServerMaxWindowBits),
			decoder: compress.NewDecoderWithWindow(params.ClientNoContextTakeover, params.ClientMaxWindowBits),
		}
	}

	response := uio.AcquireBuffer(handshake.ServerResponseSizeWithHeaders(upgrade.protocol, upgrade.extensions, upgrade.extraHeaders))
	wire := handshake.AppendServerResponseWithHeaders(response.AvailableBuffer()[:0], upgrade.request, upgrade.protocol, upgrade.extensions, upgrade.extraHeaders)
	response.CommitWrite(len(wire))
	if err := conn.writeTransportOwned(response); err != nil {
		_ = conn.requestClose(err)
		return err
	}
	if err := raw.Flush(); err != nil {
		_ = conn.requestClose(err)
		return err
	}
	conn.setSubprotocol(upgrade.protocol)
	if !conn.markOpened() {
		_ = conn.requestClose(ErrClosed)
		return ErrClosed
	}
	if startHeartbeat && conn.heartbeat != nil {
		conn.beginHeartbeat()
	}
	conn.notifyOpen()
	return nil
}

// writeRejection answers an upgrade Authorize refused, through net/http, with
// the response rejectResponse would send.
func writeRejection(writer http.ResponseWriter, err error) {
	status, reason := http.StatusForbidden, ""
	if reject := asRejectError(err); reject != nil {
		status, reason = reject.status(), reject.Reason
		reason = handshake.LimitBody(reason)
		if handshake.CheckRejectHeader(reject.Header) == nil {
			for name, values := range reject.Header {
				writer.Header()[http.CanonicalHeaderKey(name)] = values
			}
		}
	}
	header := writer.Header()
	header.Set("Connection", "close")
	if header.Get("Content-Type") == "" {
		header.Set("Content-Type", "text/plain; charset=utf-8")
	}
	header.Set("Content-Length", strconv.Itoa(len(reason)))
	writer.WriteHeader(status)
	_, _ = io.WriteString(writer, reason)
}

func writeHTTPError(writer http.ResponseWriter, status int, message string) {
	writer.Header().Set("Connection", "close")
	http.Error(writer, message, status)
}

func rejectHijacked(conn net.Conn, buffered *bufio.ReadWriter, message string) {
	if conn == nil {
		return
	}
	if buffered != nil && buffered.Writer.Buffered() == 0 {
		body := message + "\n"
		_, _ = buffered.WriteString("HTTP/1.1 400 Bad Request\r\nConnection: close\r\nContent-Type: text/plain; charset=utf-8\r\nX-Content-Type-Options: nosniff\r\nContent-Length: ")
		_, _ = buffered.WriteString(strconv.Itoa(len(body)))
		_, _ = buffered.WriteString("\r\n\r\n")
		_, _ = buffered.WriteString(body)
		_ = buffered.Flush()
	}
	_ = conn.Close()
}

// UpgradeConn completes a WebSocket upgrade on a connection another server
// already accepted, and arranges for that server's event loops to drive it.
// The caller hijacks the connection from its current owner (so that owner
// stops driving it) and passes it here with the raw request head block (request
// line + headers ending CRLFCRLF). uws parses head natively — zero-allocation
// for a regular upgrade, building a net/http request lazily only when Authorize
// or CheckOrigin needs one — so custom TCP/HTTP servers need not convert their
// own parsed request into a net/http one. For uhttp handlers, prefer
// [Server.UpgradeUHTTP], which validates directly from the post-middleware
// *uhttp.Request without re-parsing raw bytes or hijacking failed upgrades.
// head must stay alive for the call. On success the returned Conn speaks
// WebSocket, and the connection's userdata becomes a [uio.Handler] driver: the
// owning Events must route the connection's OnRead, OnTimer and OnClose to it
// (uhttp does this for a hijacked connection), and forward byte counts to it as
// a [uio.TrafficObserver] for heartbeat and graceful-close progress. No Serve
// is required: the handoff resolves the configuration on demand and runs on the
// owning server's loops, so a Server built with NewServer is ready for
// UpgradeConn immediately. On failure UpgradeConn answers the request with an
// error response and closes raw, so the caller must not use or close it again.
func (s *Server) UpgradeConn(raw uio.Conn, head []byte, opts ...UpgradeOption) (*Conn, error) {
	uopt := applyUpgradeOptions(opts)
	s.closeMu.Lock()
	closed := s.closed
	config, err := s.resolveConfigLocked()
	s.closeMu.Unlock()
	if closed || config == nil {
		upgradeRejectStatus(raw, http.StatusInternalServerError, httpErrorServerNotServing)
		if err != nil {
			return nil, err
		}
		return nil, ErrClosed
	}
	parsed, _, err := handshake.ParseServerRequest(head, handshake.ServerOptions{
		MaxHeaderBytes: config.maxHeaderBytes,
		CheckOrigin:    config.checkOrigin,
	})
	if err != nil {
		config.stats.noteRejectedUpgrade()
		upgradeReject(raw, err)
		return nil, err
	}
	userdata := uopt.userdata
	if authorize := config.authorize; authorize != nil {
		request, err := parsed.BuildHTTP()
		if err != nil {
			config.stats.noteRejectedUpgrade()
			upgradeReject(raw, err)
			return nil, err
		}
		populateHTTPRequest(raw, request)
		parsed.HTTP = request
		authData, err := authorize(request)
		if err != nil {
			config.stats.noteRejectedUpgrade()
			upgradeReject(raw, &authorizeError{err})
			return nil, err
		}
		if authData != nil {
			userdata = authData
		}
	}
	upgrade, err := prepareHTTPUpgrade(parsed, config)
	if err != nil {
		config.stats.noteRejectedUpgrade()
		upgradeReject(raw, err)
		return nil, err
	}
	return s.finishUpgradeConn(raw, config, upgrade, userdata)
}

// finishUpgradeConn completes an already-validated UpgradeConn or UpgradeUHTTP
// handoff after raw has been hijacked from its owning server.
func (s *Server) finishUpgradeConn(raw uio.Conn, config *connConfig, upgrade *httpUpgrade, userdata any) (*Conn, error) {
	s.closeMu.Lock()
	closed := s.closed
	s.closeMu.Unlock()
	if closed {
		upgradeRejectStatus(raw, http.StatusInternalServerError, httpErrorServerNotServing)
		return nil, ErrClosed
	}
	conn := s.newConnection(raw)
	// Ensure raw is closed and uws accounting is reclaimed if Handler.OnOpen
	// panics (or openHTTPConnection fails) before upgradeDriver takes over raw.
	handedOff := false
	defer func() {
		if !handedOff {
			s.closeConn(conn, net.ErrClosed)
			_ = raw.Close()
		}
	}()
	// An upgraded connection stays on the owning server's Events (e.g. uhttp),
	// whose MaxOutboundBuffered may differ from uws's; enforce the tighter
	// limit locally in uws so neither uws nor the host's cap is violated.
	if config.maxOutbound > 0 || writecontrol.ControlOf(raw).OutboundLimit() > 0 {
		conn.state.And(^stateFastSend)
		conn.state.Or(stateEnforceOutbound)
	}
	conn.userData = userdata
	state := &handshakeState{upgrade: upgrade}
	conn.handshake.Store(state)
	// Defer beginHeartbeat until upgradeDriver is installed on raw so a short
	// heartbeat firing during a slow OnOpen is never routed to the old driver
	// (e.g. uhttp's *httpConn) and silently dropped.
	if err := s.openHTTPConnection(conn, state, false); err != nil {
		return nil, err
	}
	raw.SetUserdata(&upgradeDriver{s: s, c: conn})
	handedOff = true
	if isRawClosed(raw) {
		// Peer closed between Flush(101)/OnOpen and driver handoff: the owning
		// server's OnClose saw the previous userdata instead of upgradeDriver.
		s.closeConn(conn, net.ErrClosed)
		return conn, nil
	}
	if conn.heartbeat != nil {
		conn.beginHeartbeat()
	}
	// Wake the loop so any early WebSocket frame buffered during OnOpen is
	// drained by upgradeDriver.OnRead; also catches a close racing with Wake.
	if err := raw.Wake(); errors.Is(err, net.ErrClosed) && isRawClosed(raw) {
		s.closeConn(conn, net.ErrClosed)
	}
	return conn, nil
}

// isRawClosed reports whether raw has finished closing without touching
// turn-owned inbound state on built-in connections.
func isRawClosed(raw uio.Conn) bool {
	if st, ok := writecontrol.StateOf(raw); ok {
		return st&writecontrol.StateClosed != 0
	}
	return raw.State()&uio.StateClosed != 0
}

// upgradeDriver drives an UpgradeConn connection from the owning server's
// loops: it holds the Conn directly (the userdata slot carries the driver, not
// the Conn), so it calls the Conn's protocol methods rather than looking them
// up through userdata.
type upgradeDriver struct {
	s *Server
	c *Conn
}

var _ uio.Handler = (*upgradeDriver)(nil)
var _ uio.TrafficObserver = (*upgradeDriver)(nil)

func (d *upgradeDriver) OnOpen(uio.Conn) {}

func (d *upgradeDriver) OnRead(uio.Conn) error {
	err := d.c.readAvailable()
	if err != nil && protocolCloseOwnsTransport(err) {
		return nil
	}
	return err
}

func (d *upgradeDriver) OnTimer(raw uio.Conn) error {
	d.c.timerTick(time.Now(), raw.InboundBuffered() > 0)
	return nil
}

func (d *upgradeDriver) OnClose(_ uio.Conn, err error) {
	d.s.closeConn(d.c, err)
}

func (d *upgradeDriver) OnBytesRead(_ uio.Conn, n int) {
	if observer, ok := d.c.handler.(TrafficObserver); ok {
		observer.OnBytesRead(d.c, n)
	}
}

func (d *upgradeDriver) OnBytesWritten(_ uio.Conn, n int) {
	d.c.onTransportProgress(n)
	d.c.observeOutbound(n)
}

// upgradeReject answers a failed UpgradeConn with err's rejection response and
// closes the connection.
func upgradeReject(raw uio.Conn, err error) {
	_, _ = raw.Write(rejectResponse(err))
	_ = raw.Close()
}

// upgradeRejectStatus answers a failed UpgradeConn with a plain status/reason.
func upgradeRejectStatus(raw uio.Conn, status int, reason string) {
	_, _ = raw.Write(handshake.BuildRejectResponse(status, nil, reason))
	_ = raw.Close()
}
