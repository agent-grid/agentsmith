package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/agent-grid/agentsmith/cmd/cloud-bootstrap/internal/startup"
	"golang.org/x/sys/unix"
)

func TestMountPermissions(t *testing.T) {
	for _, tc := range []struct {
		uid  uint32
		mode uint16
		want bool
	}{
		{0, 0755, true}, {0, 0711, true}, {0, 0700, false}, {0, 0777, false},
		{serviceID, 0700, true}, {serviceID, 0600, false}, {serviceID, 0770, false},
		{serviceID + 1, 0755, false},
	} {
		st := unix.Statx_t{Uid: tc.uid, Mode: unix.S_IFDIR | tc.mode, Attributes: unix.STATX_ATTR_MOUNT_ROOT}
		if safeMount(st) != tc.want {
			t.Fatal("unexpected mount permission decision")
		}
	}
}

func TestInterruptedStartup(t *testing.T) {
	tmp := t.TempDir()
	if os.Chmod(tmp, 0777) != nil || cleanTemp(tmp) == nil || os.Chmod(tmp, 0700) != nil {
		t.Fatal("accepted unsafe temporary storage")
	}
	dir := filepath.Join(tmp, startup.TempName)
	if os.Mkdir(dir, 0700) != nil || os.WriteFile(filepath.Join(dir, "app.pem"), []byte("fake"), 0600) != nil {
		t.Fatal("failed to prepare partial credentials")
	}
	if cleanTemp(tmp) != nil || cleanTemp(tmp) != nil {
		t.Fatal("failed to clean stale files")
	}
	outside := t.TempDir()
	canary := filepath.Join(outside, "agentgrid")
	if os.WriteFile(canary, nil, 0600) != nil || os.Symlink(outside, dir) != nil || cleanTemp(tmp) == nil {
		t.Fatal("accepted linked credentials")
	}
	if _, err := os.Stat(canary); err != nil {
		t.Fatal("followed credential symlink")
	}
	if os.Remove(dir) != nil || os.Mkdir(dir, 0700) != nil || os.WriteFile(filepath.Join(dir, "other"), nil, 0600) != nil || cleanTemp(tmp) == nil {
		t.Fatal("removed unrelated files")
	}
}

func TestVolumeRequired(t *testing.T) {
	dir := t.TempDir()
	if prepareVolume(dir) == nil {
		t.Fatal("accepted unmounted data")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) > 0 {
		t.Fatal("wrote into image layer")
	}
	link := filepath.Join(dir, "link")
	if os.Symlink(dir, link) != nil || prepareVolume(link) == nil {
		t.Fatal("accepted linked mount")
	}
}

func TestPrivateData(t *testing.T) {
	root := t.TempDir()
	parent, err := os.Open(root)
	if err != nil {
		t.Fatal("missing test directory")
	}
	defer parent.Close()
	fd, uid, gid := int(parent.Fd()), os.Geteuid(), os.Getegid()
	child := filepath.Join(root, "private")
	if prepareData(fd, uid, gid) != nil || prepareData(fd, uid, gid) != nil {
		t.Fatal("could not create and reuse private directory")
	}
	if prepareData(fd, uid+1, gid) == nil || prepareData(fd, uid, gid+1) == nil || prepareData(fd, uid, gid) != nil {
		t.Fatal("adopted an existing directory")
	}
	if os.Chmod(child, 0755) != nil || prepareData(fd, uid, gid) == nil {
		t.Fatal("accepted unsafe permissions")
	}
	if os.Remove(child) != nil || os.WriteFile(child, nil, 0600) != nil || prepareData(fd, uid, gid) == nil {
		t.Fatal("accepted file")
	}
	if os.Remove(child) != nil || os.Symlink(root, child) != nil || prepareData(fd, uid, gid) == nil {
		t.Fatal("accepted symlink")
	}
}

// Use a subprocess so the test runner's credentials never change.
func TestDropPrivileges(t *testing.T) {
	if os.Getenv("TEST_CLOUD_DROP") != "child" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestDropPrivileges$")
		cmd.Env = []string{"TEST_CLOUD_DROP=child"}
		if cmd.Run() != nil {
			t.Fatal("privilege checks failed")
		}
		return
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	root := os.Geteuid() == 0
	if root {
		if unix.Setgroups([]int{0}) != nil {
			t.Skip("requires setgroups")
		}
	}
	if !root && os.Geteuid() != serviceID {
		if dropPrivileges() == nil {
			t.Fatal("accepted unexpected user")
		}
		return
	}
	if dropPrivileges() != nil {
		t.Fatal("failed to drop privileges")
	}
	nnp, err := unix.PrctlRetInt(unix.PR_GET_NO_NEW_PRIVS, 0, 0, 0, 0)
	groups, groupErr := os.Getgroups()
	if err != nil || nnp != 1 || groupErr != nil || len(groups) != 0 || os.Geteuid() != serviceID || os.Getegid() != serviceID {
		t.Fatal("retained privileges")
	}
	if unix.Setresuid(0, 0, 0) == nil || unix.Setresgid(0, 0, 0) == nil || unix.Setgroups([]int{0}) == nil {
		t.Fatal("could regain privileges")
	}
}
