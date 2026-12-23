package testutil

import (
	"errors"
	"net"
	"runtime"
	"syscall"
	"testing"
	"time"
)

func TestRefusedAddrIsHeldAndRefuses(t *testing.T) {
	addr := RefusedAddr(t)
	if c, err := net.DialTimeout("tcp", addr, 10*time.Second); err == nil {
		_ = c.Close()
		t.Fatalf("%s accepted a connection", addr)
	}
	if runtime.GOOS == "darwin" {
		return // naming the port with SO_REUSEADDR, as net.Listen does, still works there
	}
	if ln, err := net.Listen("tcp", addr); err == nil {
		_ = ln.Close()
		t.Fatalf("%s could be taken by another listener", addr)
	}
}

// Every connect is refused, none meets itself (#560). Linux steps through its
// source ports, about 14,000 for one address by default, so 30,000 connects
// pass the held port if it can be a source at all. net.Dial hides a connection
// that met itself: it closes it and tries again on a new socket. So the test
// counts sockets, one per connect.
func TestRefusedAddrNeverAnswersItself(t *testing.T) {
	n := 200
	if runtime.GOOS == "linux" {
		n = 30000
	}
	refused := syscall.ECONNREFUSED
	if runtime.GOOS == "windows" {
		n = 2                          // each takes seconds: Windows tries a refused connect again
		refused = syscall.Errno(10061) // WSAECONNREFUSED
	}
	addr := RefusedAddr(t)
	t.Logf("%d connects to %s", n, PortFacts(addr))
	sockets := 0
	d := net.Dialer{Timeout: 10 * time.Second, Control: func(string, string, syscall.RawConn) error {
		sockets++
		return nil
	}}
	for i := range n {
		c, err := d.Dial("tcp", addr)
		if err == nil {
			local := c.LocalAddr()
			_ = c.Close()
			t.Fatalf("connect %d to %s was accepted, from %s", i, addr, local)
		}
		if !errors.Is(err, refused) {
			t.Fatalf("connect %d to %s: %v, want refused", i, addr, err)
		}
		if sockets != i+1 {
			t.Fatalf("connect %d to %s took %d sockets, want 1: it met itself", i, addr, sockets-i)
		}
	}
}
