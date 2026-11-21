package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestLinuxPosixACLOnRealFiles(t *testing.T) {
	setfacl, err := exec.LookPath("setfacl")
	if err != nil {
		t.Skip("setfacl is not installed")
	}
	dir := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	owner, err := lstatOwner(dir)
	if err != nil || owner.ACLWrite != "" {
		t.Fatalf("plain dir: owner=%+v err=%v", owner, err)
	}
	if out, err := exec.Command(setfacl, "-m", "u:65534:rwx,m::rx", dir).CombinedOutput(); err != nil {
		t.Skipf("setfacl unsupported here: %v: %s", err, out)
	}
	owner, err = lstatOwner(dir)
	if err != nil || !strings.Contains(owner.ACLWrite, "user:65534 allow write") {
		t.Fatalf("named-user write ACL: owner=%+v err=%v, want it reported", owner, err)
	}
}
