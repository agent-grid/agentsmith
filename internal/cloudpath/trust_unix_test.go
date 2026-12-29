//go:build !windows

package cloudpath

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParents(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "private")
	if !Parents(path) {
		t.Fatal("rejected private path")
	}
	if err := os.Symlink(home, home+"-link"); err != nil {
		t.Fatal(err)
	}
	if Parents(filepath.Join(home+"-link", "private")) {
		t.Fatal("accepted symbolic link")
	}
	if err := os.Chmod(base, 0770); err != nil {
		t.Fatal(err)
	}
	if Parents(path) || Parents(filepath.Join(path, "missing")) {
		t.Fatal("accepted writable ancestor")
	}
}
