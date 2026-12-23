package testutil

import (
	"errors"
	"net"
	"strconv"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// With the held port as a client's only choice of source port, one connect
// settles it: Linux has no port to give, so the client cannot meet itself.
func TestRefusedAddrIsNeverASourcePort(t *testing.T) {
	addr := RefusedAddr(t)
	_, p, _ := net.SplitHostPort(addr)
	port, err := strconv.Atoi(p)
	if err != nil {
		t.Fatal(err)
	}
	d := net.Dialer{Control: func(_, _ string, c syscall.RawConn) (err error) {
		cerr := c.Control(func(fd uintptr) {
			err = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_LOCAL_PORT_RANGE, port<<16|port)
		})
		return errors.Join(cerr, err)
	}}
	c, err := d.Dial("tcp4", addr)
	if err == nil {
		_ = c.Close()
	}
	if errors.Is(err, unix.ENOPROTOOPT) {
		t.Skip("IP_LOCAL_PORT_RANGE needs Linux 6.3")
	}
	if !errors.Is(err, unix.EADDRNOTAVAIL) {
		t.Fatalf("connect from the held port: %v, want no address available; %s", err, PortFacts(addr))
	}
}
