//go:build !windows

package reporter

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestReporterModesAndLinks(t *testing.T) {
	c, _ := mockCLI(t)
	s, err := openStore(c.dir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	if err := s.save(pairedConfig()); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(c.dir, credentialFile)
	if os.Chmod(path, 0644) != nil {
		t.Fatal("set mode")
	}
	if _, err := s.load(); !errors.Is(err, errState) {
		t.Fatal("overbroad file mode accepted")
	}
	if os.Chmod(path, 0600) != nil || os.Rename(path, path+".other") != nil || os.Symlink(path+".other", path) != nil {
		t.Fatal("set up symlink")
	}
	if _, err := s.load(); !errors.Is(err, errState) {
		t.Fatal("symlink accepted")
	}
	if s.forget() == nil {
		t.Fatal("symlink removed")
	}
	if os.Chmod(c.dir, 0755) != nil {
		t.Fatal("set mode")
	}
	if _, err := openStore(c.dir, false); !errors.Is(err, errState) {
		t.Fatal("overbroad directory accepted")
	}
	if os.Chmod(c.dir, 0700) != nil || os.Symlink(c.dir, c.dir+"-link") != nil {
		t.Fatal("set up symlink")
	}
	if _, err := openStore(c.dir+"-link", true); !errors.Is(err, errState) {
		t.Fatal("symlink directory accepted")
	}
}

func TestReporterRequiresPrivateParent(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0770); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(parent, "report")
	if _, err := privateDir(path, true); !errors.Is(err, errState) {
		t.Fatal("accepted shared parent")
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created state before trust check")
	}
}
