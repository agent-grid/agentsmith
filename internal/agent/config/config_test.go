package config

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestUpdateAtomicAndPrivate(t *testing.T) {
	home := filepath.Join(t.TempDir(), "agent")
	if err := Update(home, func(cfg *Config) error {
		cfg.AgentToken = "asa_TESTTOKEN"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "agent.json")
	for name, mode := range map[string]os.FileMode{home: 0700, path: 0600} {
		info, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != mode {
			t.Fatalf("mode = %o, want %o", info.Mode().Perm(), mode)
		}
	}
	old, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if err := Update(home, func(cfg *Config) error {
		cfg.AgentToken = "asa_REPLACEMENT"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	oldInfo, _ := old.Stat()
	newInfo, _ := os.Stat(path)
	if os.SameFile(oldInfo, newInfo) {
		t.Fatal("agent.json was changed in place")
	}

	abort := errors.New("abort write")
	if err := Update(home, func(cfg *Config) error {
		cfg.AgentToken = ""
		return abort
	}); !errors.Is(err, abort) {
		t.Fatalf("update error = %v", err)
	}
	cfg, err := Load(home)
	if err != nil || cfg.AgentToken != "asa_REPLACEMENT" {
		t.Fatal("failed update changed saved state")
	}
	matches, err := filepath.Glob(filepath.Join(home, ".agent-*.json"))
	if err != nil || len(matches) != 0 {
		t.Fatal("unexpected temporary file after update")
	}
}

func TestConcurrentUpdates(t *testing.T) {
	home := filepath.Join(t.TempDir(), "agent")
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() {
			if err := Update(home, func(cfg *Config) error {
				cfg.Managed = append(cfg.Managed, Managed{Name: "build-1-abcd"})
				return nil
			}); err != nil {
				t.Error(err)
			}
		})
	}
	group.Wait()
	cfg, err := Load(home)
	if err != nil || len(cfg.Managed) != 8 {
		t.Fatal("concurrent config update lost a record")
	}
}
