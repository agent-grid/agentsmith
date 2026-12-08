package service

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSCMAgentConfig(t *testing.T) {
	for _, binary := range []string{`C:\Program Files\agentsmith\agentsmith.exe`, `D:\Apps\agentsmith\agentsmith.exe`} {
		settings := scmAgentConfig{binary: binary, account: "ci-agent", home: `C:\ProgramData\agentsmith\agent`}
		if got, want := settings.commandLine(), `"`+binary+`" agent run`; got != want {
			t.Errorf("SCM command = %q, want %q", got, want)
		}
		if !slices.Equal(settings.args(), []string{"agent", "run"}) ||
			settings.startName() != `.\ci-agent` ||
			!slices.Equal(settings.environment(), []string{`AGENTSMITH_HOME=C:\ProgramData\agentsmith\agent`}) {
			t.Fatalf("unexpected SCM agent configuration: %+v", settings)
		}
	}
}

func TestWindowsServiceAccountRefusals(t *testing.T) {
	lookupFailed := errors.New("lookup failed")
	for _, tt := range []struct {
		name       string
		admin, rdp bool
		groupErr   error
		runners    []string
		runnerErr  error
		want       string
	}{
		{name: "dedicated", runners: []string{"S-1-5-21-2"}},
		{name: "administrator", admin: true, want: "Administrators"},
		{name: "remote desktop", rdp: true, want: "Remote Desktop Users"},
		{name: "observed runner", runners: []string{"s-1-5-21-1"}, want: "observed runner"},
		{name: "unknown groups", groupErr: lookupFailed, want: "group memberships"},
		{name: "unknown runner accounts", runnerErr: lookupFailed, want: "accounts of observed runners"},
		{name: "stale runner service named", runnerErr: runnerServiceError("actions.runner.acme-web.build-1", "cannot be opened", lookupFailed),
			want: `could not verify the accounts of observed runners: runner service "actions.runner.acme-web.build-1" cannot be opened`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := checkSCMAccount("S-1-5-21-1", func() (bool, bool, error) {
				return tt.admin, tt.rdp, tt.groupErr
			}, func() ([]string, error) {
				return tt.runners, tt.runnerErr
			})
			if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Fatalf("account check returned %v, want %q", err, tt.want)
			}
		})
	}
}

// Uninstall runs only the observed-runner half of the account check: a
// runner moved onto the recorded SID, or runner accounts that cannot be
// listed, must stop it before it removes anything.
func TestObservedRunnerCheckFailsClosed(t *testing.T) {
	lookupFailed := errors.New("lookup failed")
	for _, tt := range []struct {
		name    string
		runners []string
		err     error
		want    string
	}{
		{name: "no runners"},
		{name: "other accounts", runners: []string{"S-1-5-21-2", "S-1-5-18"}},
		{name: "runner service on the recorded SID", runners: []string{"S-1-5-21-2", "s-1-5-21-1"}, want: "owns an observed runner"},
		{name: "runner accounts unknown", err: lookupFailed, want: "accounts of observed runners"},
		{name: "stale runner service named", err: runnerServiceError("actions.runner.acme-web.build-1",
			"logs on as an account that does not resolve (deleted?)", lookupFailed), want: `runner service "actions.runner.acme-web.build-1" logs on as an account that does not resolve`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := checkObservedRunners("S-1-5-21-1", func() ([]string, error) { return tt.runners, tt.err })
			if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Fatalf("observed runner check returned %v, want %q", err, tt.want)
			}
		})
	}
}

func TestInstallRecordIdentifiesOnlyItsOwnAccount(t *testing.T) {
	record := installAccount{Role: "agent", Name: "ci-agent", SID: "S-1-5-21-1001"}
	if !record.matches("Ci-Agent", "S-1-5-21-1001") {
		t.Fatal("the same local Windows account should match the installation record")
	}
	if record.matches("ci-agent", "S-1-5-21-1002") || record.matches("other", "S-1-5-21-1001") {
		t.Fatal("a replaced or renamed account must not match the installation record")
	}
	record.Role = "runner"
	if record.matches("ci-agent", "S-1-5-21-1001") {
		t.Fatal("a runner account cannot authorize agent setup or removal")
	}
}

func TestLocalSCMAccount(t *testing.T) {
	for _, principal := range []string{`.\ci-agent`, `BUILD-1\ci-agent`} {
		if name, ok := localSCMAccount(principal, "build-1"); !ok || name != "ci-agent" {
			t.Errorf("local principal %q resolved to %q, %t", principal, name, ok)
		}
	}
	for _, principal := range []string{`DOMAIN\ci-agent`, `ci-agent`, `NT AUTHORITY\SYSTEM`, `.\ci-agent\extra`} {
		if _, ok := localSCMAccount(principal, "build-1"); ok {
			t.Errorf("accepted foreign or invalid principal %q", principal)
		}
	}
}

func TestUninstallRefusesTheInstalledExecutable(t *testing.T) {
	root := t.TempDir()
	install := filepath.Join(root, "agentsmith")
	elsewhere := filepath.Join(root, "saved")
	for _, dir := range []string{install, elsewhere} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	installed := filepath.Join(install, "agentsmith.exe")
	copied := filepath.Join(elsewhere, "agentsmith.exe")
	linked := filepath.Join(elsewhere, "linked.exe")
	for _, p := range []string{installed, copied} {
		if err := os.WriteFile(p, []byte("binary"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(installed, linked); err != nil {
		t.Fatal(err)
	}
	// Another name for the installation directory, as an 8.3 short name or a
	// \\?\ path would be on Windows.
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(install, alias); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, executable string
		refuse           bool
	}{
		{"installed binary", installed, true},
		{"another file in the installation directory", filepath.Join(install, "agentsmith.prev.exe"), true},
		{"same directory under another name", filepath.Join(alias, "other.exe"), true},
		{"directory that cannot be read", filepath.Join(root, "missing", "agentsmith.exe"), true},
		{"hard link to the installed binary", linked, true},
		{"verified copy elsewhere", copied, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := checkUninstallExecutable(tt.executable, installed)
			if tt.refuse != (err != nil) {
				t.Fatalf("checkUninstallExecutable(%q) = %v, want refuse=%t", tt.executable, err, tt.refuse)
			}
			if err != nil && !strings.Contains(err.Error(), "Nothing was removed") {
				t.Fatalf("refusal does not say nothing was removed: %v", err)
			}
		})
	}
}

// After install → upgrade the installation directory holds the previous
// binary, the upgrade lock and possibly the journal and swap temps: all of
// them are uninstall's to remove. Anything else stops uninstall.
func TestInstallDirEntriesAfterUpgrade(t *testing.T) {
	owned := []string{
		"agentsmith.exe", "AgentSmith.EXE", "agentsmith.prev.exe", ".agentsmith-upgrade.lock",
		".agentsmith-upgrade.journal", ".agentsmith-upgrade-0123abcd.exe", ".agentsmith-journal-0123abcd",
		".agentsmith-versions.json",
	}
	if err := checkInstallDirEntries(owned); err != nil {
		t.Fatalf("an upgraded installation is refused: %v", err)
	}
	for _, name := range []string{"notes.txt", "agentsmith.old.exe", ".agentsmith-upgrade-", ".agentsmith-journal-", "agentsmith.exe:stream"} {
		if err := checkInstallDirEntries(append(owned[:2:2], name)); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("entry %q was taken as uninstall's to remove: %v", name, err)
		}
	}
}

func TestVersionRecord(t *testing.T) {
	a, b, c := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	data, err := VersionRecord(map[string]string{a: "v1.0.0", b: "v0.9.0"}, map[string]bool{a: true}, c, "v1.1.0")
	if err != nil {
		t.Fatal(err)
	}
	rec, err := ParseVersionRecord(data)
	if err != nil || len(rec) != 2 || rec[a] != "v1.0.0" || rec[c] != "v1.1.0" {
		t.Fatalf("record %v, %v (b must be dropped)", rec, err)
	}
	for _, bad := range []string{`{"versions":{"ABC":"v1"}}`, `{"versions":{"` + strings.Repeat("A", 64) + `":"v1"}}`, `not json`} {
		if _, err := ParseVersionRecord([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if _, err := ParseVersionRecord([]byte(strings.Repeat(" ", maxVersionRecord+1))); err == nil {
		t.Error("accepted an oversized record")
	}
	if _, err := VersionRecord(nil, nil, "short", "v1"); err == nil {
		t.Error("recorded an invalid digest")
	}
}
