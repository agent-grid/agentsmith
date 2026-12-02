package provision

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// useTempAllowlist points Path at a temp file, trusts it, and runs as root.
func useTempAllowlist(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agentsmith", "provision.json")
	oldPath, oldCheck, oldEUID := Path, checkPath, euid
	Path, checkPath, euid = path, func(string) error {
		_, err := os.Stat(path)
		return err
	}, func() int { return 0 }
	t.Cleanup(func() { Path, checkPath, euid = oldPath, oldCheck, oldEUID })
	oldEnable := enableRunnerHost
	enableRunnerHost = func(string) error { return nil }
	t.Cleanup(func() { enableRunnerHost = oldEnable })
	if runtime.GOOS == "windows" {
		// Parser and CLI tests use an ordinary temporary file. The Windows
		// integration tests exercise the real NT opens and ACL decisions.
		oldRead, oldSave := readPolicy, savePolicy
		t.Cleanup(func() { readPolicy, savePolicy = oldRead, oldSave })
		readPolicy = func() (*os.File, error) {
			if err := checkPath(path); err != nil {
				return nil, err
			}
			return os.Open(path)
		}
		savePolicy = func(entries []string, roles map[string][]string) error {
			if len(entries) == 0 {
				return os.Remove(path)
			}
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				return err
			}
			b, err := json.Marshal(file{Allow: entries, Roles: roles})
			if err != nil {
				return err
			}
			return os.WriteFile(path, b, 0600)
		}
	}
	return path
}

func TestAllowlist(t *testing.T) {
	useTempAllowlist(t)
	if _, err := Load(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file: %v", err)
	}
	if err := Write([]string{"Acme/Web", "other-org", "acme/web"}, nil); err != nil {
		t.Fatal(err)
	}
	got, err := Load()
	if err != nil || len(got) != 2 || got[0] != "acme/web" || got[1] != "other-org" {
		t.Fatalf("load = %v, %v", got, err)
	}
	for repo, want := range map[string]bool{
		"acme/web": true, "ACME/WEB": true, "acme/api": false, "other-org/x": true, "acme": false, "evil/web": false, "acme/web/x": false,
	} {
		if Allows(got, repo) != want {
			t.Errorf("Allows(%q) = %v", repo, !want)
		}
	}
	for _, bad := range []string{"", "-acme", "acme/", "acme/..", "acme/a b", "a/b/c", "acme/web;rm"} {
		if ValidEntry(bad) {
			t.Errorf("%q accepted", bad)
		}
		if err := Write([]string{bad}, nil); err == nil {
			t.Errorf("Write(%q) accepted", bad)
		}
	}
	if err := Write(nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cleared: %v", err)
	}
}

func TestAllowlistRefusesUntrustedOrBadFiles(t *testing.T) {
	path := useTempAllowlist(t)
	euid = func() int { return 501 }
	if err := Write([]string{"acme"}, nil); !errors.Is(err, ErrNotRoot) {
		t.Fatalf("non-root write: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{`{"allow":["acme"],"extra":1}`, `{"allow":["bad owner"]}`, `not json`, `{"allow":["acme"]} garbage`, `{"allow":["acme"]} {}`} {
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(); err == nil {
			t.Errorf("%s accepted", body)
		}
	}
	if err := os.WriteFile(path, []byte(`{"allow":["acme"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	checkPath = func(string) error { return errors.New("owned by uid 501") }
	if _, err := Load(); err == nil {
		t.Fatal("untrusted file accepted")
	}
}

func TestCommand(t *testing.T) {
	useTempAllowlist(t)
	run := func(args ...string) (string, error) {
		var b strings.Builder
		err := Command(args, &b)
		return b.String(), err
	}
	out, err := run("list")
	if err != nil || !strings.Contains(out, "accepts no runner orders") {
		t.Fatalf("%q %v", out, err)
	}
	out, err = run("allow", "acme/web")
	if err != nil || strings.Contains(out, "note:") || !strings.Contains(out, "will accept runner orders for: acme/web") {
		t.Fatalf("%q %v", out, err)
	}
	out, err = run("allow", "Acme")
	if err != nil || !strings.Contains(out, "note: allowing acme trusts every repo admin in acme") || !strings.Contains(out, "acme, acme/web") {
		t.Fatalf("%q %v", out, err)
	}
	if out, err = run("deny", "acme"); err != nil || !strings.Contains(out, "for: acme/web\n  acme/web: roles ci") {
		t.Fatalf("%q %v", out, err)
	}
	if _, err := run("allow", "bad owner"); err == nil {
		t.Fatal("bad entry accepted")
	}
	// Roles per entry (SPEC.md §3.5): ci unless --labels names others.
	out, err = run("allow", "acme/web", "--labels", "ci,overflow-ci")
	if err != nil || !strings.Contains(out, "acme/web: roles ci, overflow-ci") {
		t.Fatalf("%q %v", out, err)
	}
	roles, err := LoadRoles()
	if err != nil || !reflect.DeepEqual(roles["acme/web"], []string{"ci", "overflow-ci"}) {
		t.Fatalf("roles %v %v", roles, err)
	}
	// allow again without --labels keeps the roles; list shows them.
	if out, err = run("allow", "acme/web"); err != nil || !strings.Contains(out, "roles ci, overflow-ci") {
		t.Fatalf("%q %v", out, err)
	}
	if out, err = run("list"); err != nil || !strings.Contains(out, "acme/web: roles ci, overflow-ci") {
		t.Fatalf("%q %v", out, err)
	}
	for _, bad := range [][]string{{"allow", "acme/web", "--labels", "release-mac"}, {"allow", "acme/web", "--labels", "prod-ci"},
		{"allow", "acme/web", "--labels", ""}, {"deny", "acme/web", "--labels", "ci"}, {"allow", "acme/web", "--labels", "as-x"}} {
		if _, err := run(bad...); err == nil {
			t.Fatalf("%v accepted", bad)
		}
	}
	if out, err = run("allow", "acme/web", "--labels", "ci"); err != nil || !strings.Contains(out, "acme/web: roles ci\n") {
		t.Fatalf("%q %v", out, err)
	}
	euid = func() int { return 501 }
	if _, err := run("allow", "acme"); err == nil || !strings.Contains(err.Error(), privilegeHint) {
		t.Fatalf("non-root: %v", err)
	}
}

func TestFailedRunnerHostEnableLeavesPolicyUnchanged(t *testing.T) {
	path := useTempAllowlist(t)
	enableRunnerHost = func(string) error { return errors.New("runner installation refused") }
	if err := Command([]string{"allow", "acme/web"}, new(strings.Builder)); err == nil {
		t.Fatal("accepted incomplete installation")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failed enable wrote a policy")
	}
}
