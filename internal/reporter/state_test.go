package reporter

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestReporterStore(t *testing.T) {
	c, _ := mockCLI(t)
	s, err := openStore(c.dir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	lock, err := s.lock()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := s.save(pairedConfig()); err != nil {
		t.Fatal(err)
	}
	if s.save(pairedConfig()) == nil {
		t.Fatal("credential replaced")
	}
	if err := c.execute(t.Context(), []string{"forget"}); !errors.Is(err, errLocked) {
		t.Fatal("forget while active", err)
	}
	if err := c.execute(t.Context(), []string{"status"}); err != nil {
		t.Fatal("status while active", err)
	}
	if runtime.GOOS != "windows" {
		for path, want := range map[string]os.FileMode{c.dir: 0700, filepath.Join(c.dir, credentialFile): 0600, filepath.Join(c.dir, lockFile): 0600} {
			if info, err := os.Lstat(path); err != nil || info.Mode().Perm() != want {
				t.Fatal("incorrect mode")
			}
		}
	}
	if os.Link(filepath.Join(c.dir, credentialFile), filepath.Join(c.dir, "link")) != nil {
		t.Fatal("create hard link")
	}
	if _, err := s.load(); !errors.Is(err, errState) {
		t.Fatal("linked file accepted")
	}
	if s.forget() == nil {
		t.Fatal("linked file removed")
	}
}

func TestReporterCorruptState(t *testing.T) {
	c, _ := mockCLI(t)
	s, err := openStore(c.dir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	cfg := pairedConfig()
	cfg.Origin = "http://example.com"
	if err := s.save(cfg); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"status", "run"} {
		if err := c.execute(t.Context(), []string{sub}); !errors.Is(err, errInvalid) {
			t.Fatal("tampered state accepted")
		}
	}
	if err := s.forget(); err != nil {
		t.Fatal(err)
	}
	f, err := s.create(credentialFile)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, err := s.load(); !errors.Is(err, errInvalid) {
		t.Fatal("partial write accepted")
	}
	if err := s.forget(); err != nil {
		t.Fatal(err)
	}
}
