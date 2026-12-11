//go:build windows

package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/agent-grid/agentsmith/internal/platform"
	"golang.org/x/sys/windows"
)

// windowsTestGrants returns each trustee's allow mask on path itself, and
// whether the DACL is protected.
func windowsTestGrants(t *testing.T, path string) (map[string]uint32, bool) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	control, _, err := sd.Control()
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil {
		t.Fatalf("%s: reading the DACL: %v", path, err)
	}
	grants := map[string]uint32{}
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		ace, err := readWindowsACE(acl, i)
		if err != nil {
			t.Fatal(err)
		}
		if ace.kind == windowsAllowACE && ace.flags&windowsInheritOnly == 0 {
			grants[ace.sid] |= ace.mask
		}
	}
	return grants, control&windows.SE_DACL_PROTECTED != 0
}

// #365: the service created logs\agent.log under its token's default DACL,
// which has no entry for Administrators, so an elevated uninstall could not
// open it. Whatever the service creates in its home must carry the home's
// DACL: the log through its own descriptor, also in a logs directory an
// earlier build made without inheritable entries, and any other file through
// the entries a directory of this build hands down.
func TestWindowsServiceFilesKeepTheHomeDACL(t *testing.T) {
	agent, err := windowsAgentSID()
	if err != nil {
		t.Fatal(err)
	}
	identity := windowsStateIdentity{agent: agent, owner: agent}
	base := t.TempDir()
	parent := windowsTestDirectory(t, base)
	const full = 0x1f01ff
	wantHomeDACL := func(path string) {
		t.Helper()
		grants, _ := windowsTestGrants(t, path)
		for _, sid := range []string{agent, windowsSystemSID, windowsAdministratorsSID} {
			if grants[sid] != full {
				t.Errorf("%s: %s has access %#x, want full control", path, sid, grants[sid])
			}
			delete(grants, sid)
		}
		if len(grants) != 0 {
			t.Errorf("%s: entries for other accounts: %v", path, grants)
		}
	}

	oldSD, err := platform.WindowsPrivateSecurity(agent, agent)
	if err != nil {
		t.Fatal(err)
	}
	const dirAccess = windowsMetadataAccess | windows.FILE_TRAVERSE
	oldLogs, err := openRelativeWindows(parent, "old-logs", dirAccess, windows.FILE_CREATE, windows.FILE_DIRECTORY_FILE, oldSD)
	if err != nil {
		t.Fatal(err)
	}
	defer oldLogs.Close()
	logs, err := newPrivateWindows(parent, "logs", true, dirAccess, identity)
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()

	for _, dir := range []*os.File{oldLogs, logs} {
		path := filepath.Join(dir.Name(), "agent.log")
		for _, entry := range []string{"first\n", "second\n"} {
			file, err := openPrivateAppendIn(dir, "agent.log", identity)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := file.WriteString(entry); err != nil {
				t.Fatal(err)
			}
			if err := file.Close(); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != "first\nsecond\n" {
			t.Fatalf("%s holds %q (%v), want both entries in order", path, got, err)
		}
		wantHomeDACL(path)
		if _, protected := windowsTestGrants(t, path); !protected {
			t.Errorf("%s: the log's DACL is not protected", path)
		}
	}

	// A file created the ordinary way in a directory of this build.
	plain := filepath.Join(logs.Name(), "plain.tmp")
	if err := os.WriteFile(plain, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	wantHomeDACL(plain)
	nested := filepath.Join(logs.Name(), "nested")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	wantHomeDACL(nested)

	// The trust walk still accepts the new directory as private state.
	if entry, err := inspectWindowsHandle(logs, false, nil, windowsACLPolicy{agent: agent, private: true}); err != nil || entry.writeGrant != "" {
		t.Fatalf("a directory with inheritable entries is refused as private state: %v %q", err, entry.writeGrant)
	}
}

// A log an earlier build left behind was created under the service token's
// default DACL: not protected, the account and SYSTEM in full, the logon
// session to read, no Administrators. An upgraded agent appends to it and
// leaves its owner and DACL exactly as they are.
func TestWindowsAppendsToALogAnEarlierBuildLeft(t *testing.T) {
	agent, err := windowsAgentSID()
	if err != nil {
		t.Fatal(err)
	}
	identity := windowsStateIdentity{agent: agent, owner: agent}
	parent := windowsTestDirectory(t, t.TempDir())
	oldSD, err := platform.WindowsPrivateSecurity(agent, agent)
	if err != nil {
		t.Fatal(err)
	}
	logs, err := openRelativeWindows(parent, "logs", windowsMetadataAccess|windows.FILE_TRAVERSE, windows.FILE_CREATE, windows.FILE_DIRECTORY_FILE, oldSD)
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	path := filepath.Join(logs.Name(), "agent.log")
	// As the earlier build did: an ordinary create in a directory without
	// inheritable entries, so the file takes this token's default DACL.
	if err := os.WriteFile(path, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sddl := func() string {
		t.Helper()
		sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatal(err)
		}
		return sd.String()
	}
	before := sddl()
	if _, protected := windowsTestGrants(t, path); protected {
		t.Fatalf("the fixture is not an earlier build's log: its DACL is protected (%s)", before)
	}
	file, err := openPrivateAppendIn(logs, "agent.log", identity)
	if err != nil {
		t.Fatalf("append to the earlier build's log (%s): %v", before, err)
	}
	if _, err := file.WriteString("new\n"); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "old\nnew\n" {
		t.Fatalf("the log holds %q (%v), want the old entry and the new one", got, err)
	}
	if after := sddl(); after != before {
		t.Fatalf("the log's owner or DACL changed:\n before %s\n after  %s", before, after)
	}
}
