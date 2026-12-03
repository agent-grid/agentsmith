//go:build !windows

package upgrade

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

var (
	oldBin = fakeBinary("v0.3.0", false, false) // legacy: predates version --features
	newBin = fakeBinary("v0.4.0", false, true)
)

func TestUpgradeHappyPath(t *testing.T) {
	h := newHarness(t, oldBin, "v0.4.0", newBin)
	before, _ := os.ReadFile(filepath.Join(h.home, "agent.json"))
	if code := h.run(); code != ExitOK {
		t.Fatalf("exit %d", code)
	}
	if h.digest("agentsmith") != sum(newBin) || h.digest("agentsmith.prev") != sum(oldBin) {
		t.Fatal("binary or .prev wrong")
	}
	if h.mgr.restarts != 1 {
		t.Fatalf("restarts = %d", h.mgr.restarts)
	}
	after, _ := os.ReadFile(filepath.Join(h.home, "agent.json"))
	if !bytes.Equal(before, after) {
		t.Fatal("agent.json changed")
	}
	info, _ := os.Stat(h.binary)
	if info.Mode().Perm() != 0755 {
		t.Fatalf("mode %v", info.Mode())
	}
	if len(h.leftovers()) != 0 || h.srv.authSeen {
		t.Fatalf("leftovers %v auth %v", h.leftovers(), h.srv.authSeen)
	}
}

func TestNothingReplaced(t *testing.T) {
	for name, setup := range map[string]func(h *harness) []string{
		"checksum mismatch": func(h *harness) []string { h.srv.manifest.Files[0].SHA256 = sum([]byte("x")); return nil },
		"short body":        func(h *harness) []string { h.srv.manifest.Files[0].Size++; return nil },
		"long body":         func(h *harness) []string { h.srv.manifest.Files[0].Size--; return nil },
		"redirect":          func(h *harness) []string { h.srv.redirect = true; return nil },
		"manifest too big":  func(h *harness) []string { h.srv.raw = bytes.Repeat([]byte(" "), 65<<10); return nil },
		"dist stale":        func(h *harness) []string { h.srv.manifest.Dist = "stale"; return nil },
		"no os/arch":        func(h *harness) []string { h.srv.manifest.Files[0].Name = "agentsmith-plan9-mips"; return nil },
		"sha256 mismatch":   func(h *harness) []string { return []string{"--sha256", strings.Repeat("ab", 32)} },
		"version mismatch":  func(h *harness) []string { h.srv.manifest.Version = "v0.5.0"; return nil },
		"preflight (F3)":    func(h *harness) []string { h.mgr.preflight = errPreflight; return nil },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, oldBin, "v0.4.0", newBin)
			args := setup(h)
			if code := h.run(args...); code != ExitRefused {
				t.Fatalf("exit %d", code)
			}
			if h.digest("agentsmith") != sum(oldBin) || h.digest("agentsmith.prev") != "" || h.mgr.restarts != 0 || len(h.leftovers()) != 0 {
				t.Fatalf("something changed: %v", h.leftovers())
			}
		})
	}
}

func TestSHA256MismatchWhenBytesIdentical(t *testing.T) {
	h := newHarness(t, newBin, "v0.4.0", newBin)
	if code := h.run("--sha256", strings.Repeat("cd", 32)); code != ExitRefused || h.mgr.restarts != 0 {
		t.Fatalf("exit %d restarts %d", code, h.mgr.restarts)
	}
}

// TestDowngrade: only a server build older than the installed one needs
// --allow-downgrade.
func TestDowngrade(t *testing.T) {
	served := fakeBinary("v0.4.0", false, true)
	h := newHarness(t, fakeBinary("v0.5.0", false, false), "v0.4.0", served)
	if code := h.run(); code != ExitRefused || h.digest("agentsmith") == sum(served) {
		t.Fatalf("downgrade not refused: %d", code)
	}
	if code := h.run("--allow-downgrade"); code != ExitOK || h.digest("agentsmith") != sum(served) {
		t.Fatalf("--allow-downgrade: %d", code)
	}
}

// TestR2UnorderableVersionsProceedPinnedByDigest: different, unknown and
// equal strings with different bytes need no flag; the manifest's SHA-256
// proves the download, and one line says the order is unknown.
func TestR2UnorderableVersionsProceedPinnedByDigest(t *testing.T) {
	for _, tc := range []struct{ installed, server string }{
		{"v0.4.0-dirty", "v0.4.0"},                 // different
		{"0.0.0-dev", "v0.4.0"},                    // unknown
		{"v0.4.0", "v0.4.0"},                       // same string, different bytes
		{"v0.4.0-3-gabc1234", "v0.4.0-3-gdef5678"}, // different
		{"abc1234", "def5678"},                     // deploys stamp a bare short SHA
	} {
		t.Run(tc.installed, func(t *testing.T) {
			served := fakeBinary(tc.server, false, true)
			h := newHarness(t, fakeBinary(tc.installed, false, false), tc.server, served)
			if code := h.run(); code != ExitOK || h.digest("agentsmith") != sum(served) || h.digest("agentsmith.prev") != sum(fakeBinary(tc.installed, false, false)) {
				t.Fatalf("exit %d", code)
			}
			if tc.installed != "v0.4.0" && !strings.Contains(h.out.String(), "integrity is proven by its SHA-256") {
				t.Fatal(h.out.String())
			}
		})
	}
}

// TestR2BareSHAToBareSHA: a deploy-stamped agent upgrades to another
// deploy-stamped build without flags, and a wrong --sha256 still stops it.
func TestR2BareSHAToBareSHA(t *testing.T) {
	installed, served := fakeBinary("abc1234", false, false), fakeBinary("def5678", false, true)
	h := newHarness(t, installed, "def5678", served)
	if code := h.run("--sha256", strings.Repeat("ab", 32)); code != ExitRefused || h.digest("agentsmith") != sum(installed) {
		t.Fatalf("--sha256 mismatch: %d", code)
	}
	if code := h.run("--sha256", sum(served)); code != ExitOK || h.digest("agentsmith") != sum(served) {
		t.Fatalf("bare SHA upgrade: %d", code)
	}
}

// TestR2InstalledFileThatDoesNotAnswerVersionNeedsForce: an installed file
// that does not answer `version` is still refused without --force.
func TestR2InstalledFileThatDoesNotAnswerVersionNeedsForce(t *testing.T) {
	notAgent := []byte("#!/bin/sh\nexit 3\n")
	h := newHarness(t, notAgent, "v0.4.0", newBin)
	if code := h.run(); code != ExitRefused || h.digest("agentsmith") != sum(notAgent) {
		t.Fatalf("exit %d", code)
	}
	if code := h.run("--force"); code != ExitOK || h.digest("agentsmith") != sum(newBin) {
		t.Fatalf("--force: %d", code)
	}
}

// TestR2F6PackageOwnedRestartOnlyProceeds: the package guard blocks only
// binary mutations. A package-owned file already at the manifest's digest is
// restarted; a replace on it is still refused.
func TestR2F6PackageOwnedRestartOnlyProceeds(t *testing.T) {
	h := newHarness(t, newBin, "v0.4.0", newBin)
	owned := h.binary
	h.env.PackageOwned = func(p string) bool { return p == owned }
	if code := h.run(); code != ExitOK || h.mgr.restarts != 1 || h.digest("agentsmith.prev") != "" {
		t.Fatalf("restart-only on a package-owned file: exit %d restarts %d", code, h.mgr.restarts)
	}
	h = newHarness(t, oldBin, "v0.4.0", newBin)
	owned = h.binary
	h.env.PackageOwned = func(p string) bool { return p == owned }
	if code := h.run(); code != ExitRefused || h.digest("agentsmith") != sum(oldBin) || h.mgr.restarts != 0 || len(h.leftovers()) != 0 {
		t.Fatalf("replace on a package-owned file: exit %d", code)
	}
	writeExec(t, filepath.Join(filepath.Dir(h.binary), "agentsmith.prev"), fakeBinary("v0.2.0", false, false), 0o755)
	if code := h.run("--rollback"); code != ExitRefused || h.digest("agentsmith") != sum(oldBin) {
		t.Fatalf("rollback on a package-owned file: exit %d", code)
	}
}

func TestCheckChangesNothing(t *testing.T) {
	h := newHarness(t, oldBin, "v0.4.0", newBin)
	if code := h.run("--check"); code != ExitOK || h.digest("agentsmith") != sum(oldBin) || h.mgr.restarts != 0 {
		t.Fatal("--check changed something")
	}
	h = newHarness(t, newBin, "v0.4.0", newBin) // pending restart
	if code := h.run("--check"); code != ExitOK || h.mgr.restarts != 0 {
		t.Fatal("--check restarted")
	}
}

func TestRestartOnly(t *testing.T) {
	h := newHarness(t, newBin, "v0.4.0", newBin)
	if code := h.run(); code != ExitOK || h.mgr.restarts != 1 || h.digest("agentsmith.prev") != "" {
		t.Fatalf("restart only: %d", code)
	}
	// A failed restart restores nothing and leaves a stale .prev alone.
	h = newHarness(t, newBin, "v0.4.0", newBin)
	writeExec(t, filepath.Join(filepath.Dir(h.binary), "agentsmith.prev"), oldBin, 0755)
	h.mgr.failN = 99
	if code := h.run(); code != ExitUnconfirmed || h.digest("agentsmith") != sum(newBin) || h.digest("agentsmith.prev") != sum(oldBin) {
		t.Fatalf("restart only failure: %d", code)
	}
}

func TestNoUnit(t *testing.T) {
	h := newHarness(t, oldBin, "v0.4.0", newBin)
	h.noUnit = true
	h.env.Executable = h.binary
	if code := h.run("--server", h.srv.URL); code != ExitOK || h.digest("agentsmith") != sum(newBin) || h.mgr.restarts != 0 {
		t.Fatalf("no unit: %d", code)
	}
}

// TestNoUnitNeverGuessesTheBinary: the installer runs the downloaded
// agentsmith-<os>-<arch> from a temp dir. Without a unit and without --binary
// that file is not the installed one, so upgrade must not report success.
// With --binary the installed file is replaced from the downloaded copy.
func TestNoUnitNeverGuessesTheBinary(t *testing.T) {
	h := newHarness(t, oldBin, "v0.4.0", newBin)
	h.noUnit = true
	downloaded := filepath.Join(trustedTempDir(t), "agentsmith-"+runtime.GOOS+"-"+runtime.GOARCH)
	writeExec(t, downloaded, newBin, 0o755)
	h.env.Executable = downloaded
	if code := h.run("--server", h.srv.URL); code != ExitUsage || h.digest("agentsmith") != sum(oldBin) {
		t.Fatalf("guessed the binary: exit %d, %s", code, h.out.String())
	}
	if code := h.run("--server", h.srv.URL, "--binary", h.binary); code != ExitOK || h.digest("agentsmith") != sum(newBin) || h.digest("agentsmith.prev") != sum(oldBin) {
		t.Fatalf("--binary: exit %d, %s", code, h.out.String())
	}
}

func TestRestoreAfterNewAgentNeverStarts(t *testing.T) {
	h := newHarness(t, oldBin, "v0.4.0", newBin)
	h.mgr.failN = 1 // the new agent never starts; the restored one does
	if code := h.run(); code != ExitRestored {
		t.Fatalf("exit %d", code)
	}
	if h.digest("agentsmith") != sum(oldBin) || !strings.Contains(h.out.String(), "OLD version v0.3.0") {
		t.Fatalf("old binary not restored: %s", h.out.String())
	}
	if len(h.leftovers()) != 0 {
		t.Fatal(h.leftovers())
	}
	// A restore that cannot be confirmed: exit 4.
	h = newHarness(t, oldBin, "v0.4.0", newBin)
	h.mgr.failN = 99
	if code := h.run(); code != ExitUnconfirmed {
		t.Fatalf("exit %d", code)
	}
}

func TestConfirmRejectsStaleAgentState(t *testing.T) {
	h := newHarness(t, oldBin, "v0.4.0", newBin)
	h.mgr.stateWrong = true
	if code := h.run(); code == ExitOK {
		t.Fatal("confirmed with agent.state of another pid")
	}
}

func TestRollback(t *testing.T) {
	h := newHarness(t, oldBin, "v0.4.0", newBin)
	if code := h.run(); code != ExitOK {
		t.Fatal(code)
	}
	// Offline rollback to a legacy binary is confirmed by the manager alone.
	if code := h.run("--rollback"); code != ExitOK {
		t.Fatal(code)
	}
	if h.digest("agentsmith") != sum(oldBin) || h.digest("agentsmith.prev") != sum(newBin) {
		t.Fatal("rollback did not swap")
	}
	if !strings.Contains(h.out.String(), "manager alone") {
		t.Fatal(h.out.String())
	}
	// .prev with the wrong mode is refused.
	os.Chmod(filepath.Join(filepath.Dir(h.binary), "agentsmith.prev"), 0700)
	if code := h.run("--rollback"); code != ExitRefused {
		t.Fatal(code)
	}
}

func TestTwoUpgradersAtOnce(t *testing.T) {
	h := newHarness(t, oldBin, "v0.4.0", newBin)
	held, err := openProtected(filepath.Dir(h.binary), h.env.Trust, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if code := h.run(); code != ExitRefused || !strings.Contains(h.out.String(), "another agentsmith upgrade") {
		t.Fatalf("second upgrader ran: %d", code)
	}
	if code := h.run("--rollback"); code != ExitRefused {
		t.Fatal("rollback ran against a held lock")
	}
}

func TestPlainHTTPNeedsAllowHTTP(t *testing.T) {
	if _, err := serverBase("http://ci.example.com:7878", false); err == nil {
		t.Fatal("plain http accepted")
	}
	if _, err := serverBase("http://ci.example.com:7878", true); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"https://user@ci.example.com", "https://ci.example.com/?q=1", "https://ci.example.com/#x", "ftp://ci.example.com"} {
		if _, err := serverBase(bad, true); err == nil {
			t.Fatalf("%s accepted", bad)
		}
	}
	a, _ := serverBase("https://CI.example.com:443/base/", false)
	b, _ := serverBase("https://ci.example.com/base", false)
	if !sameServer(a, b) {
		t.Fatal("same server not recognised")
	}
}

func TestServerMustBeTheEnrolledOne(t *testing.T) {
	h := newHarness(t, oldBin, "v0.4.0", newBin)
	if code := h.run("--server", "https://other.example.com"); code != ExitRefused {
		t.Fatal(code)
	}
}

func TestRootNeedsServerFlag(t *testing.T) {
	h := newHarness(t, oldBin, "v0.4.0", newBin)
	h.env.Euid = 0
	// As root with a user unit the path comes from --binary (SEC M1), so
	// name the installed file and reach the --server check.
	if code := h.run("--binary", h.binary); code != ExitUsage {
		t.Fatal(code)
	}
}

func TestPackageOwnedPaths(t *testing.T) {
	for path, want := range map[string]bool{
		"/usr/bin/agentsmith":                               true,
		"/opt/homebrew/bin/agentsmith":                      true,
		"/usr/local/Cellar/agentsmith/0.4.0/bin/agentsmith": true,
		"/nix/store/abc-agentsmith/bin/agentsmith":          true,
		"/home/linuxbrew/.linuxbrew/bin/agentsmith":         true,
		"/usr/local/bin/agentsmith":                         false,
		"/home/runner/.local/bin/agentsmith":                false,
		"/usr/binaries/agentsmith":                          false,
	} {
		if packagePath(path) != want {
			t.Errorf("packagePath(%s) != %v", path, want)
		}
	}
	h := newHarness(t, oldBin, "v0.4.0", newBin)
	h.env.PackageOwned = func(string) bool { return true }
	if code := h.run(); code != ExitRefused || h.digest("agentsmith") != sum(oldBin) {
		t.Fatal(code)
	}
}

func TestStagedVersionRunIsClean(t *testing.T) {
	dir := trustedTempDir(t)
	script := filepath.Join(dir, "probe")
	writeExec(t, script, []byte("#!/bin/sh\npwd\nenv | sort\n"), 0755)
	t.Setenv("AGENTSMITH_SECRET_PROBE", "asa_TESTTOKEN")
	out, err := runBinary(t.Context(), script, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "/\n") || strings.Contains(out, "AGENTSMITH_SECRET_PROBE") {
		t.Fatalf("not clean:\n%s", out)
	}
	writeExec(t, script, []byte("#!/bin/sh\nexec sleep 30\n"), 0755)
	old := runTimeout
	runTimeout = 300 * 1e6
	defer func() { runTimeout = old }()
	if _, err := runBinary(t.Context(), script, nil, nil); err == nil {
		t.Fatal("no timeout")
	}
}
