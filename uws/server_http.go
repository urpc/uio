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

// httpUpgrade freezes the validated net/http request and negotiated response
// until the adopted socket reaches its UIO OnOpen callback.
type httpUpgrade struct {
	request     handshake.Request
	protocol    string
	extensions  string
	compression compress.Params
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
func (s *Server) openHTTPConnection(conn *Conn, state *handshakeState) error {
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

	response := uio.AcquireBuffer(handshake.ServerResponseSize(upgrade.protocol, upgrade.extensions))
	wire := handshake.AppendServerResponse(response.AvailableBuffer()[:0], upgrade.request, upgrade.protocol, upgrade.extensions)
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
	if conn.heartbeat != nil {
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
// or CheckOrigin needs one — so the caller need not convert its own parsed
// request into a net/http one. head must stay alive for the call. On success the
// returned Conn speaks WebSocket, and the connection's userdata becomes a
// [uio.Handler] driver: the owning Events must route the connection's OnRead,
// OnTimer and OnClose to it (uhttp does this for a hijacked connection), and
// forward byte counts to it as a [uio.TrafficObserver] for heartbeat and
// graceful-close progress. No Serve is required: the handoff resolves the
// configuration on demand and runs on the owning server's loops, so a Server
// built with NewServer is ready for UpgradeConn immediately. On failure
// UpgradeConn answers the request with an error response and closes raw, so the
// caller must not use or close it again.
func (s *Server) UpgradeConn(raw uio.Conn, head []byte) (*Conn, error) {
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
	var userdata any
	if authorize := config.authorize; authorize != nil {
		request, err := parsed.BuildHTTP()
		if err != nil {
			config.stats.noteRejectedUpgrade()
			upgradeReject(raw, err)
			return nil, err
		}
		populateHTTPRequest(raw, request)
		parsed.HTTP = request
		if userdata, err = authorize(request); err != nil {
			config.stats.noteRejectedUpgrade()
			upgradeReject(raw, &authorizeError{err})
			return nil, err
		}
	}
	upgrade, err := prepareHTTPUpgrade(parsed, config)
	if err != nil {
		config.stats.noteRejectedUpgrade()
		upgradeReject(raw, err)
		return nil, err
	}
	conn := s.newConnection(raw)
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
	if err := s.openHTTPConnection(conn, state); err != nil {
		// The handshake response failed; conn is already closing. Leave the
		// userdata with the owning server so it releases the connection.
		return nil, err
	}
	raw.SetUserdata(&upgradeDriver{s: s, c: conn})
	rawClosed := false
	if st, ok := writecontrol.StateOf(raw); ok {
		rawClosed = st&writecontrol.StateClosed != 0
	} else {
		rawClosed = raw.State()&uio.StateClosed != 0
	}
	if rawClosed {
		// Peer closed between Flush(101)/OnOpen and driver handoff: the owning
		// server's OnClose saw the previous userdata instead of upgradeDriver.
		s.closeConn(conn, net.ErrClosed)
		return conn, nil
	}
	// Wake the loop so any early WebSocket frame buffered during OnOpen is
	// drained by upgradeDriver.OnRead; also catches a close racing with Wake.
	if err := raw.Wake(); errors.Is(err, net.ErrClosed) && raw.State()&uio.StateClosed != 0 {
		s.closeConn(conn, net.ErrClosed)
	}
	return conn, nil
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
