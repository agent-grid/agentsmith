//go:build !windows

package platform

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// The wrappers behave as the calls they replaced: a symlink as the last
// component is refused, the owner is the process's uid, and a second
// nonblocking exclusive lock fails with EWOULDBLOCK.
func TestUnixWrappersKeepTheirSemantics(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "l")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	if f, err := OpenNoFollow(link, os.O_RDONLY, 0); err == nil || !errors.Is(err, syscall.ELOOP) {
		if f != nil {
			f.Close()
		}
		t.Fatalf("OpenNoFollow on a symlink: %v, want ELOOP", err)
	}
	f, err := OpenNoFollow(file, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if uid, ok := FileUID(info); !ok || int(uid) != os.Getuid() {
		t.Fatalf("FileUID = %d, %v; want %d", uid, ok, os.Getuid())
	}
	if _, _, ok := FileID(info); !ok {
		t.Fatal("FileID not reported")
	}
	if err := Lock(f, false, true); err != nil {
		t.Fatal(err)
	}
	g, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if err := Lock(g, false, true); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("second lock: %v, want EWOULDBLOCK", err)
	}
	if err := Unlock(f); err != nil {
		t.Fatal(err)
	}
	if err := Lock(g, true, true); err != nil {
		t.Fatalf("shared lock after unlock: %v", err)
	}
	if !errors.Is(ErrNotOnWindows, errors.ErrUnsupported) {
		t.Fatal("ErrNotOnWindows should match errors.ErrUnsupported")
	}
}
