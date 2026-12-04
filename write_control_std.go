//go:build windows || stdio

package uio

import "github.com/urpc/uio/internal/writecontrol"

func (conn *fdConn) currentWriteControl() *writecontrol.Control {
	return conn.writeControl.Load()
}

func (conn *fdConn) ensureWriteControl() *writecontrol.Control {
	if c := conn.writeControl.Load(); c != nil {
		return c
	}
	c := writecontrol.NewWithLimit(false, conn.payloadLimit())
	if conn.writeControl.CompareAndSwap(nil, c) {
		return c
	}
	return conn.writeControl.Load()
}

func (conn *fdConn) writeSideClosed() bool {
	if conn.isClosing() || conn.draining.Load() {
		return true
	}
	conn.mux.Lock()
	shut := conn.writeShut
	conn.mux.Unlock()
	return shut
}

func (conn *fdConn) closingOrDraining() bool {
	return conn.isClosing() || conn.draining.Load()
}

// notifyWriteSpace reports write progress to the connection's write-progress
// watchers (writecontrol), used by backpressure.
func (conn *fdConn) notifyWriteSpace() {
	if ctrl := conn.writeControl.Load(); ctrl != nil {
		ctrl.Notify(0)
	}
}

func (conn *fdConn) connDirectSender() writecontrol.DirectSender { return nil }

func directSocketOf(Conn) writecontrol.DirectSocket { return nil }
