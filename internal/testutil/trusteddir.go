// Package testutil holds helpers shared by tests. Production code never
// imports it.
package testutil

import (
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
	var bases []string
	if cache, err := os.UserCacheDir(); err == nil {
		bases = append(bases, cache)
	}
	if home, err := os.UserHomeDir(); err == nil {
		bases = append(bases, home)
	}
	for _, base := range bases {
		if check(base) != nil {
			continue
		}
		parent, err := os.MkdirTemp(base, "agentsmith-test-*")
		if err != nil {
			continue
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
	t.Fatal("no temp, cache or home directory passes the agent trust check")
	return ""
}
