package testutil

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/agent-grid/agentsmith/internal/agent/config"
)

// A private TMPDIR under /tmp is itself 0700, but /tmp is world-writable, so
// the agent's trust rule refuses everything below it. The isolated HOME must
// then come from somewhere the rule accepts, or every test that resolves the
// agent home fails on such a machine (#127, PR #130 review).
func TestIsolatedHomeIsTrustedUnderAPrivateTMPDIRInTmp(t *testing.T) {
	if _, err := os.Stat("/tmp"); err != nil {
		t.Skip("no /tmp")
	}
	check := config.SystemTrust().CheckPath
	tmp, err := os.MkdirTemp("/tmp", "agentsmith-tmpdir-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	if check(tmp) == nil {
		t.Skip("/tmp passes the trust rule here; nothing to fall back from")
	}
	t.Setenv("TMPDIR", tmp)

	home, err := isolatedHome(check)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	if err := check(home); err != nil {
		t.Fatalf("isolated home %s is not trusted: %v", home, err)
	}
	if rel, err := filepath.Rel(tmp, home); err == nil && filepath.IsLocal(rel) {
		t.Fatalf("isolated home %s is under the untrusted TMPDIR %s", home, tmp)
	}
	if info, err := os.Stat(home); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("isolated home: %v, mode %v", err, info.Mode().Perm())
	}
}
