package testutil

import (
	"net"
	"testing"
)

// RefusedAddr returns a loopback host:port that refuses connections until the
// test ends. The port stays in use, as the local end of an open connection, so
// the system does not give it to another process that asks for a free port, as
// it may with a port that was picked and then closed. (On macOS a process that
// names this very port and sets SO_REUSEADDR can still listen on it.)
//
// The connection names its local address, so the port is bound before it
// connects. Linux may use a port that connect chose as the source of another
// connection too, and a client given this one would connect to itself (#560);
// it never does that with a port that was bound.
func RefusedAddr(t testing.TB) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}}
	conn, err := d.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn.LocalAddr().String()
}
