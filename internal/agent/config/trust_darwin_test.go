package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func chmodACL(t *testing.T, args ...string) {
	t.Helper()
	if out, err := exec.Command("/bin/chmod", args...).CombinedOutput(); err != nil {
		t.Fatalf("chmod %s: %v: %s", strings.Join(args, " "), err, out)
	}
}

// The default macOS home carries "group:everyone deny delete"; deny-only
// entries must pass, and an allow entry granting write must not.
func TestDarwinACLOnRealFiles(t *testing.T) {
	home := filepath.Join(trustedTempDir(t), "home")
	if err := os.Mkdir(home, 0750); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = exec.Command("/bin/chmod", "-N", home).Run() })
	chmodACL(t, "+a", "group:everyone deny delete", home)
	owner, err := lstatOwner(home)
	if err != nil || owner.ACLWrite != "" {
		t.Fatalf("deny-only ACL: owner=%+v err=%v, want trusted", owner, err)
	}
	chmodACL(t, "+a", "group:everyone allow add_file,delete_child", home)
	owner, err = lstatOwner(home)
	if err != nil || owner.ACLWrite != "group:everyone allow add_file" {
		t.Fatalf("allow ACL: owner=%+v err=%v, want the add_file grant reported", owner, err)
	}
	err = SystemTrust().CheckPath(home)
	if err == nil || !strings.Contains(err.Error(), home+" has an ACL entry") {
		t.Fatalf("CheckPath accepted a home with a write grant: %v", err)
	}

	// "delete" on the item itself lets its holder remove it, whatever the
	// parent allows; only deny delete is harmless.
	deletable := filepath.Join(trustedTempDir(t), "deletable")
	if err := os.Mkdir(deletable, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = exec.Command("/bin/chmod", "-N", deletable).Run() })
	chmodACL(t, "+a", "group:everyone deny delete", deletable)
	if err := SystemTrust().CheckPath(deletable); err != nil {
		t.Fatalf("deny delete was refused: %v", err)
	}
	chmodACL(t, "+a", "group:staff allow delete", deletable)
	if err := SystemTrust().CheckPath(deletable); err == nil || !strings.Contains(err.Error(), "group:staff allow delete") {
		t.Fatalf("an ancestor with a foreign allow delete was accepted: %v", err)
	}
	script := filepath.Join(trustedTempDir(t), "run.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	chmodACL(t, "+a", "user:nobody allow delete", script)
	if err := SystemTrust().CheckPath(script); err == nil || !strings.Contains(err.Error(), "user:nobody allow delete") {
		t.Fatalf("a run.sh with a foreign allow delete was accepted: %v", err)
	}

	// A symlink has its own ACL; a foreign allow delete on the link lets
	// that account remove and recreate it, so it must be refused too.
	linkDir := trustedTempDir(t)
	if err := os.Mkdir(filepath.Join(linkDir, "target"), 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(linkDir, "link")
	if err := os.Symlink("target", link); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = exec.Command("/bin/chmod", "-h", "-N", link).Run() })
	chmodACL(t, "-h", "+a", "group:everyone deny delete", link)
	if err := SystemTrust().CheckPath(link); err != nil {
		t.Fatalf("deny delete on a symlink was refused: %v", err)
	}
	chmodACL(t, "-h", "+a", "group:staff allow delete", link)
	if err := SystemTrust().CheckPath(filepath.Join(link, ".")); err == nil || !strings.Contains(err.Error(), link+" has an ACL entry") ||
		!strings.Contains(err.Error(), "group:staff allow delete") {
		t.Fatalf("a symlink with a foreign allow delete was accepted: %v", err)
	}

	file := filepath.Join(t.TempDir(), "agent.json")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	chmodACL(t, "+a", "group:staff allow write", file)
	info, err := os.Lstat(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := SystemTrust().CheckInfo(file, info); err == nil || !strings.Contains(err.Error(), "group:staff allow write") {
		t.Fatalf("CheckInfo accepted a file with a write grant: %v", err)
	}
}

// /tmp, /var and /etc are root-owned links into /private on macOS.
func TestDarwinSystemSymlinks(t *testing.T) {
	for _, path := range []string{"/var", "/etc", "/tmp"} {
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Skipf("%s is not a symlink here", path)
		}
	}
	if err := SystemTrust().CheckPath("/etc/hosts"); err != nil {
		t.Fatalf("/etc/hosts via the /etc link was refused: %v", err)
	}
	if err := SystemTrust().CheckPath("/var/db"); err != nil {
		t.Fatalf("/var/db via the /var link was refused: %v", err)
	}
	err := SystemTrust().CheckPath("/tmp")
	if err == nil || !strings.Contains(err.Error(), "/private/tmp is writable by group or others") {
		t.Fatalf("/tmp error = %v, want /private/tmp refused", err)
	}
	if dir := t.TempDir(); strings.HasPrefix(dir, "/var/folders/") {
		if err := SystemTrust().CheckPath(dir); err != nil {
			t.Fatalf("a per-user temp dir under /var/folders was refused: %v", err)
		}
	}
}
