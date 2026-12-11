package service

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// These two tests need an elevated process and a fixture an elevated shell
// prepares, because a file that shuts Administrators out cannot be made, or
// cleaned up, without changing owners:
//
//	AGENTSMITH_TEST_SEALED  a directory holding sealed.log and agent.log, each
//	                        owned by AGENTSMITH_TEST_OWNER with a protected
//	                        DACL for SYSTEM and that owner only
//	AGENTSMITH_TEST_OWNER   that owner's SID, standing in for the agent account
//
// Without them they skip.
func sealedFixture(t *testing.T) (dir, owner string) {
	t.Helper()
	dir, owner = os.Getenv("AGENTSMITH_TEST_SEALED"), os.Getenv("AGENTSMITH_TEST_OWNER")
	if dir == "" || owner == "" {
		t.Skip("needs an elevated run with AGENTSMITH_TEST_SEALED and AGENTSMITH_TEST_OWNER")
	}
	return dir, owner
}

func backupPrivilegesDisabled(t *testing.T, when string) {
	t.Helper()
	for _, name := range scmBackupPrivileges {
		on, err := scmPrivilegeEnabled(name)
		if err != nil || on {
			t.Errorf("%s: %s enabled = %v, %v; want disabled", when, name, on, err)
		}
	}
}

// The backup and restore privileges are enabled for the one open and read
// "disabled" again afterwards, when the open succeeds and when it fails.
func TestSCMBackupOpenLeavesThePrivilegesDisabled(t *testing.T) {
	dir, owner := sealedFixture(t)
	parent, err := openSCMFile(dir, windows.FILE_LIST_DIRECTORY, true)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(parent)
	backupPrivilegesDisabled(t, "before")

	// The fixture is what #365 found: Administrators cannot open it.
	if h, err := scopedSCMEntry(parent, "sealed.log", windows.DELETE, windows.FILE_OPEN, false, nil); err == nil {
		windows.CloseHandle(h)
		t.Fatal("the fixture is not sealed: an ordinary open for delete succeeded")
	} else if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("ordinary open of the sealed file: %v, want access denied", err)
	}
	backupPrivilegesDisabled(t, "after an ordinary open that was denied")

	h, err := openSCMEntryBackup(parent, "sealed.log", windows.DELETE, false)
	if err != nil {
		t.Fatalf("backup open of the sealed file: %v (is this process elevated?)", err)
	}
	agentOwns := func(sid string) bool { return sid == owner }
	trusted := func(sid string) bool { return sid == owner || adminOwnsSCMFile(sid) }
	if err := inspectSCMFileACL(h, agentOwns, trusted, fileMutation); err != nil {
		t.Errorf("the sealed file fails the checks uninstall applies: %v", err)
	}
	windows.CloseHandle(h)
	backupPrivilegesDisabled(t, "after a backup open that succeeded")

	if h, err := openSCMEntryBackup(parent, "missing.log", windows.DELETE, false); err == nil {
		windows.CloseHandle(h)
		t.Error("backup open of a missing file succeeded")
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("backup open of a missing file: %v, want not found", err)
	}
	backupPrivilegesDisabled(t, "after a backup open that failed")

	// The sealed file is still there: nothing above deleted it.
	if _, err := os.Lstat(filepath.Join(dir, "sealed.log")); err != nil {
		t.Errorf("the sealed file is gone: %v", err)
	}
}

// An elevated token that does not hold the two privileges leaves a file that
// Administrators cannot open, and names it. The privileges are removed from
// this process for good, so the test runs only when asked to, alone.
func TestSCMHomeRemovalWithoutTheBackupPrivileges(t *testing.T) {
	dir, owner := sealedFixture(t)
	if os.Getenv("AGENTSMITH_TEST_DROP_PRIVILEGES") != "1" {
		t.Skip("removes the backup and restore privileges from this process: run it alone with AGENTSMITH_TEST_DROP_PRIVILEGES=1")
	}
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, &token); err != nil {
		t.Fatal(err)
	}
	defer token.Close()
	for _, name := range scmBackupPrivileges {
		const removed = 0x4 // SE_PRIVILEGE_REMOVED
		drop := windows.Tokenprivileges{PrivilegeCount: 1}
		drop.Privileges[0].Attributes = removed
		privilege, err := windows.UTF16PtrFromString(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := windows.LookupPrivilegeValue(nil, privilege, &drop.Privileges[0].Luid); err != nil {
			t.Fatal(err)
		}
		if err := windows.AdjustTokenPrivileges(token, false, &drop, 0, nil, nil); err != nil {
			t.Fatalf("remove %s from the token: %v", name, err)
		}
	}

	h, err := openSCMFile(dir, windows.FILE_LIST_DIRECTORY, true)
	if err != nil {
		t.Fatal(err)
	}
	home := os.NewFile(uintptr(h), dir)
	defer home.Close()
	err = removeSCMState(home, owner)
	if err == nil || !errors.Is(err, windows.ERROR_ACCESS_DENIED) || !strings.Contains(err.Error(), "left service data entry") {
		t.Fatalf("removal without the privileges: %v, want an entry left with access denied", err)
	}
	t.Logf("uninstall would report: %v", err)
	for _, name := range []string{"agent.log", "sealed.log"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s is gone: %v", name, err)
		}
	}
	backupPrivilegesDisabled(t, "after the removal")
}
