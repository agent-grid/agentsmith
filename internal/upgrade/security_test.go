//go:build !windows

package upgrade

import (
	"context"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/service"
)

// TestSecRootNeverTakesTheTargetFromAUserUnit (security review M1): as root
// with only a user unit, which the CI account can write, the unit names a
// root-owned file that is not agentsmith. Root must replace nothing, with or
// without --allow-downgrade, and the refusal must not suggest that flag.
func TestSecRootNeverTakesTheTargetFromAUserUnit(t *testing.T) {
	newBin := fakeBinary("v1.3.0", false, true)
	h := newHarness(t, fakeBinary("v1.2.0", false, true), "v1.3.0", newBin)
	victim := filepath.Join(filepath.Dir(h.binary), "sudoers")
	orig := []byte("root ALL=(ALL) ALL\n")
	if err := os.WriteFile(victim, orig, 0o440); err != nil {
		t.Fatal(err)
	}
	me, _ := user.Current()
	uid, _ := strconv.ParseUint(me.Uid, 10, 32)
	unit := &service.AgentUnit{Manager: "launchd", Binary: victim, Account: me.Username, AccountUID: uint32(uid), AccountHome: me.HomeDir, Home: h.home}
	h.env.Find = func(*user.User) (*service.AgentUnit, error) { return unit, nil }
	h.mgr.binary = victim
	h.env.Euid = 0
	h.env.SudoUser = me.Username
	for _, args := range [][]string{
		{"--server", h.srv.URL},
		{"--server", h.srv.URL, "--allow-downgrade"},
		{"--server", h.srv.URL, "--allow-downgrade", "--binary", victim},
		{"--server", h.srv.URL, "--allow-downgrade", "--binary", h.binary}, // the unit does not name it
	} {
		h.out.Reset()
		code := h.run(args...)
		got, _ := os.ReadFile(victim)
		if code == ExitOK || string(got) != string(orig) || fileExists(victim+".prev") {
			t.Fatalf("%v: root replaced a file named only by a user unit (exit %d)", args, code)
		}
		if strings.Contains(h.out.String(), "pass --allow-downgrade") {
			t.Fatalf("%v: refusal nudges toward --allow-downgrade: %s", args, h.out.String())
		}
		if h.digest("agentsmith") != sum(fakeBinary("v1.2.0", false, true)) {
			t.Fatalf("%v: the installed agentsmith changed", args)
		}
	}
	// The same unit naming the installed agentsmith, given with --binary, works.
	unit.Binary, h.mgr.binary = h.binary, h.binary
	if code := h.run("--server", h.srv.URL, "--binary", h.binary); code != ExitOK || h.digest("agentsmith") != sum(newBin) {
		t.Fatalf("root with --binary matching the user unit: exit %d: %s", code, h.out.String())
	}
}

// TestSecInstalledFileThatIsNotAgentsmithNeedsForce: a live file that does
// not answer `version` like agentsmith is never replaced on --allow-downgrade.
func TestSecInstalledFileThatIsNotAgentsmithNeedsForce(t *testing.T) {
	h := newHarness(t, []byte("#!/bin/sh\necho hello\n"), "v0.4.0", newBin)
	if code := h.run("--allow-downgrade"); code != ExitRefused || h.digest("agentsmith") == sum(newBin) {
		t.Fatalf("exit %d: %s", code, h.out.String())
	}
	if strings.Contains(h.out.String(), "--allow-downgrade") {
		t.Fatalf("refusal names --allow-downgrade: %s", h.out.String())
	}
}

// TestSecRunBinaryTimeoutKillsTheGroup (security review L1): a binary whose
// child keeps stdout open cannot hold the upgrade past the timeout.
func TestSecRunBinaryTimeoutKillsTheGroup(t *testing.T) {
	old := runTimeout
	runTimeout = 500 * time.Millisecond
	defer func() { runTimeout = old }()
	dir := trustedTempDir(t)
	bin := filepath.Join(dir, "agentsmith")
	marker := filepath.Join(dir, "child-alive")
	writeExec(t, bin, []byte("#!/bin/sh\n(sleep 5; touch '"+marker+"') &\necho agentsmith v1.0.0\nwait\n"), 0o755)
	start := time.Now()
	_, _ = runBinary(context.Background(), bin, []string{"version"}, nil)
	if el := time.Since(start); el > 2500*time.Millisecond {
		t.Fatalf("runBinary took %v with a %v timeout", el, runTimeout)
	}
	time.Sleep(5500 * time.Millisecond)
	if fileExists(marker) {
		t.Fatal("the background child outlived the timeout: the process group was not killed")
	}
}

// TestSecACLOnBinaryIsNotTrusted (security review L2): an ACL entry that
// grants another account write access makes the binary untrusted, whatever
// its mode bits say. macOS only (chmod +a needs no root there).
func TestSecACLOnBinaryIsNotTrusted(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("chmod +a is macOS")
	}
	h := newHarness(t, oldBin, "v0.4.0", newBin)
	if out, err := exec.Command("/bin/chmod", "+a", "group:everyone allow write", h.binary).CombinedOutput(); err != nil {
		t.Skipf("chmod +a: %v %s", err, out)
	}
	if code := h.run(); code != ExitRefused || h.digest("agentsmith") != sum(oldBin) {
		t.Fatalf("an ACL-writable binary was trusted: exit %d: %s", code, h.out.String())
	}
	if !strings.Contains(h.out.String(), "ACL") {
		t.Fatalf("refusal does not name the ACL: %s", h.out.String())
	}
}

// TestSecACLOnAncestorIsRefused: the ancestry check is config.Trust, so an
// ACL grant on a directory with clean mode bits fails it.
func TestSecACLOnAncestorIsRefused(t *testing.T) {
	dir, err := filepath.EvalSymlinks(trustedTempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	tr := trustAs(os.Geteuid())
	lstat := tr.Lstat
	tr.Lstat = func(p string) (config.FileOwner, error) {
		o, err := lstat(p)
		if p == dir {
			o.ACLWrite = "group:staff allow add_file"
		}
		return o, err
	}
	if _, _, err := checkAncestry(dir, tr); err == nil || !strings.Contains(err.Error(), "ACL") {
		t.Fatalf("ACL on the binary's directory accepted: %v", err)
	}
}

func fileExists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}
