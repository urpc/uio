package socket

import (
	"context"
	"errors"
	"net"
	"testing"
)

type badRawConn struct {
	fd  uintptr
	err error
}

func (c badRawConn) Control(f func(uintptr)) error {
	if c.err != nil {
		return c.err
	}
	f(c.fd)
	return nil
}
func (badRawConn) Read(func(uintptr) bool) error  { return nil }
func (badRawConn) Write(func(uintptr) bool) error { return nil }

func TestReusePortControl(t *testing.T) {
	lc := net.ListenConfig{Control: ReusePortControl}
	ln1, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln1.Close()

	ln2, err := lc.Listen(context.Background(), "tcp", ln1.Addr().String())
	if err != nil {
		t.Fatalf("second ReusePort listen on %s failed: %v", ln1.Addr(), err)
	}
	defer ln2.Close()

	cause := errors.New("raw control error")
	if err := ReusePortControl("tcp", "127.0.0.1:0", badRawConn{err: cause}); !errors.Is(err, cause) {
		t.Fatalf("control error = %v, want %v", err, cause)
	}
	if err := ReusePortControl("tcp", "127.0.0.1:0", badRawConn{fd: ^uintptr(0)}); err == nil {
		t.Fatal("ReusePortControl accepted invalid fd")
	}
}
