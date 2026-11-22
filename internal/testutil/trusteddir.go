// Package testutil holds helpers shared by tests. Production code never
// imports it.
package testutil

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TrustedTempDir returns a fresh 0700 directory whose whole path passes
// check (the agent's trust rule, config.SystemTrust().CheckPath). Go's default
// temp dir passes on macOS (/var/folders/…) but is the sticky, world-writable
// /tmp on Ubuntu, which the rule rightly refuses; then a private directory
// under the user's cache or home directory is used. check is a parameter so
// package config's own tests can use this without an import cycle.
func TrustedTempDir(t testing.TB, check func(string) error) string {
	t.Helper()
	if dir := t.TempDir(); check(dir) == nil {
		return dir
	}
	parent, err := privateDir(check, "agentsmith-test-*", userDirs()...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(parent) })
	dir := filepath.Join(parent, "t")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := check(dir); err != nil {
		t.Fatalf("private test directory is not trusted: %v", err)
	}
	return dir
}

// userDirs are the fallbacks to a temp dir the trust rule refuses: the
// user's cache directory, then their home directory.
func userDirs() []string {
	var dirs []string
	if cache, err := os.UserCacheDir(); err == nil {
		dirs = append(dirs, cache)
	}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, home)
	}
	return dirs
}

// privateDir makes a fresh 0700 directory under the first of bases whose
// whole path, the new directory included, passes check. The caller removes it.
func privateDir(check func(string) error, pattern string, bases ...string) (string, error) {
	for _, base := range bases {
		if base == "" || check(base) != nil {
			continue
		}
		dir, err := os.MkdirTemp(base, pattern)
		if err != nil {
			continue
		}
		if check(dir) != nil {
			_ = os.RemoveAll(dir)
			continue
		}
		return dir, nil
	}
	return "", errors.New("no temp, cache or home directory passes the agent trust check")
}
