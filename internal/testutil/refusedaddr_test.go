package testutil

import (
	"net"
	"runtime"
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
