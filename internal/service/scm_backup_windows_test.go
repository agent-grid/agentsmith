package service

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// Tests of the backup-semantics open on a real token. They need an elevated
// process. Those that use files need a fixture an elevated shell prepares,
// because a file that shuts Administrators out cannot be made, or cleaned
// up, without changing owners:
//
//	AGENTSMITH_TEST_SEALED  a directory holding sealed.log and agent.log, each
//	                        owned by AGENTSMITH_TEST_OWNER with a protected
//	                        DACL for SYSTEM and that owner only
//	AGENTSMITH_TEST_OWNER   that owner's SID, standing in for the agent account
//	AGENTSMITH_TEST_SEALED_BY_ADMINS
//	                        a directory holding one file owned by
//	                        Administrators with a protected DACL for SYSTEM
//	                        only (optional)
//
// Without what they need they skip.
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

// holdsBackupPrivileges reports whether this process can enable both
// privileges at all (an elevated administrator can), leaving them disabled.
func holdsBackupPrivileges(t *testing.T) bool {
	t.Helper()
	held := true
	for _, name := range scmBackupPrivileges {
		if err := setSCMPrivilege(name, true); err != nil {
			t.Fatal(err)
		}
		if on, err := scmPrivilegeEnabled(name); err != nil || !on {
			held = false
		}
		if err := setSCMPrivilege(name, false); err != nil {
			t.Fatal(err)
		}
	}
	return held
}

// A process can start with both privileges enabled (measured in an SSH
// session) or with both disabled. The test logs which it found. Either way
// uninstall begins by disabling both in its own process, and the backup open
// leaves both disabled, also when one was enabled before the call.
func TestSCMBackupPrivilegesOnARealToken(t *testing.T) {
	for _, name := range scmBackupPrivileges {
		on, err := scmPrivilegeEnabled(name)
		t.Logf("at the start of this process: %s enabled = %v (%v)", name, on, err)
	}
	if err := scmProcessPrivileges.startDisabled(scmBackupPrivileges); err != nil {
		t.Fatal(err)
	}
	backupPrivilegesDisabled(t, "after the start rule")
	if !holdsBackupPrivileges(t) {
		t.Skip("this token does not hold the backup and restore privileges: run elevated")
	}
	backupPrivilegesDisabled(t, "after probing")

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "plain.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	parent, err := openSCMFile(dir, windows.FILE_LIST_DIRECTORY, true)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(parent)

	for _, before := range [][]string{{"SeBackupPrivilege"}, {"SeRestorePrivilege"}, scmBackupPrivileges} {
		// The start rule, with these already enabled.
		for _, name := range before {
			if err := setSCMPrivilege(name, true); err != nil {
				t.Fatal(err)
			}
		}
		if err := scmProcessPrivileges.startDisabled(scmBackupPrivileges); err != nil {
			t.Errorf("start with %v enabled: %v", before, err)
		}
		backupPrivilegesDisabled(t, "after the start rule with "+strings.Join(before, " and ")+" enabled")

		// The backup open itself, entered with these already enabled, for an
		// open that succeeds and one that fails.
		for _, entry := range []string{"plain.txt", "missing.txt"} {
			for _, name := range before {
				if err := setSCMPrivilege(name, true); err != nil {
					t.Fatal(err)
				}
			}
			h, err := openSCMEntryBackup(parent, entry, windows.DELETE, false)
			if err == nil {
				windows.CloseHandle(h)
			}
			if (err == nil) != (entry == "plain.txt") || errors.Is(err, errSCMStopUninstall) {
				t.Errorf("backup open of %s with %v enabled before: %v", entry, before, err)
			}
			backupPrivilegesDisabled(t, "after a backup open of "+entry+" entered with "+strings.Join(before, " and ")+" enabled")
		}
	}
}

// The backup and restore privileges are enabled for the one open and read
// "disabled" again afterwards, when the open succeeds and when it fails, on
// a file that Administrators cannot open the ordinary way.
func TestSCMBackupOpenLeavesThePrivilegesDisabled(t *testing.T) {
	dir, owner := sealedFixture(t)
	if err := scmProcessPrivileges.startDisabled(scmBackupPrivileges); err != nil {
		t.Fatal(err)
	}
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
	// The checks uninstall applies behind backup semantics, with the
	// production owner rule.
	agentOwns := func(sid string) bool { return scmHomeEntryOwner(sid, owner, true) }
	trusted := func(sid string) bool { return scmHomeEntryOwner(sid, owner, false) }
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

// A file that Administrators own and that shuts Administrators out is
// opened with backup semantics, fails the production owner rule, and stays.
func TestSCMHomeRemovalLeavesAFileSealedByAdministrators(t *testing.T) {
	_, owner := sealedFixture(t)
	dir := os.Getenv("AGENTSMITH_TEST_SEALED_BY_ADMINS")
	if dir == "" {
		t.Skip("needs AGENTSMITH_TEST_SEALED_BY_ADMINS")
	}
	before, err := os.ReadDir(dir)
	if err != nil || len(before) == 0 {
		t.Fatalf("the fixture directory: %v, %d entries", err, len(before))
	}
	if err := scmProcessPrivileges.startDisabled(scmBackupPrivileges); err != nil {
		t.Fatal(err)
	}
	h, err := openSCMFile(dir, windows.FILE_LIST_DIRECTORY, true)
	if err != nil {
		t.Fatal(err)
	}
	home := os.NewFile(uintptr(h), dir)
	defer home.Close()
	err = removeSCMState(home, owner)
	if err == nil || !strings.Contains(err.Error(), "left service data entry") || !strings.Contains(err.Error(), "unexpected file owner") {
		t.Fatalf("removal: %v, want the entry left for its owner", err)
	}
	t.Logf("uninstall would report: %v", err)
	after, err := os.ReadDir(dir)
	if err != nil || len(after) != len(before) {
		t.Errorf("the directory held %d entries, now %d (%v)", len(before), len(after), err)
	}
	backupPrivilegesDisabled(t, "after the removal")
}

// An elevated token that does not hold the two privileges leaves a file that
// Administrators cannot open, and names it. On the way there the token holds
// only one of the two: the backup open then enables that one alone, and both
// still read disabled after it. The privileges are removed from this process
// for good, so the test runs only when asked to, alone.
func TestSCMHomeRemovalWithoutTheBackupPrivileges(t *testing.T) {
	dir, owner := sealedFixture(t)
	if os.Getenv("AGENTSMITH_TEST_DROP_PRIVILEGES") != "1" {
		t.Skip("removes the backup and restore privileges from this process: run it alone with AGENTSMITH_TEST_DROP_PRIVILEGES=1")
	}
	if err := scmProcessPrivileges.startDisabled(scmBackupPrivileges); err != nil {
		t.Fatal(err)
	}
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, &token); err != nil {
		t.Fatal(err)
	}
	defer token.Close()
	remove := func(name string) {
		t.Helper()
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

	// Only one of the two is held: the backup open is a partial enable.
	remove("SeRestorePrivilege")
	parent, err := openSCMFile(dir, windows.FILE_LIST_DIRECTORY, true)
	if err != nil {
		t.Fatal(err)
	}
	partial, err := openSCMEntryBackup(parent, "sealed.log", windows.DELETE, false)
	if err == nil {
		windows.CloseHandle(partial)
	}
	windows.CloseHandle(parent)
	t.Logf("backup open of the sealed file with the backup privilege only: %v", err)
	if errors.Is(err, errSCMStopUninstall) {
		t.Errorf("a backup open with one privilege held stopped uninstall: %v", err)
	}
	backupPrivilegesDisabled(t, "after a backup open with one of the two privileges held")

	remove("SeBackupPrivilege")
	if holdsBackupPrivileges(t) {
		t.Fatal("the privileges are still held after removing them")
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
