//go:build windows

package config

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestWindowsPathComponents(t *testing.T) {
	paths, err := windowsPathComponents(`C:/state/runner/agent.json`)
	if err != nil || strings.Join(paths, ";") != `C:\;C:\state;C:\state\runner;C:\state\runner\agent.json` {
		t.Fatalf("components = %q, %v", paths, err)
	}
	for _, path := range []string{
		`state\agent.json`, `C:state`, `\\example.com\share\state`, `\\?\C:\state`,
		`C:\state\..\agent.json`, `C:\state.\agent.json`, `C:\state\agent.json:stream`, `C:\state\NUL.txt`, `C:\cOn.tar.gz\agent.json`, `C:\state\COM9.txt`, `C:\lPt1 .txt\state`,
	} {
		if _, err := windowsPathComponents(path); err == nil {
			t.Errorf("accepted %q", path)
		}
	}
}

func TestWindowsProtectedCreation(t *testing.T) {
	agent, err := windowsAgentSID()
	if err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	setWindowsTestDACL(t, parent, "D:P(A;OICI;FA;;;"+agent+")(A;OICI;GR;;;WD)")

	handle := windowsTestDirectory(t, parent)
	dir := filepath.Join(parent, "private")
	created, err := newPrivateWindows(handle, "private", true, windowsMetadataAccess, windowsStateIdentity{agent, agent})
	if err != nil {
		t.Fatal(err)
	}
	created.Close()
	filePath := filepath.Join(parent, "private.json")
	file, err := newPrivateWindows(handle, "private.json", false, windows.GENERIC_READ|windows.GENERIC_WRITE, windowsStateIdentity{agent, agent})
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{dir, filePath} {
		entry, err := inspectWindowsFixture(path, nil, windowsACLPolicy{agent: agent, private: true})
		if err != nil || entry.owner != agent || entry.writeGrant != "" {
			t.Fatalf("protected state inspection failed: %v", err)
		}
		sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatal(err)
		}
		acl, _, err := sd.DACL()
		if err != nil || acl == nil {
			t.Fatalf("reading protected DACL: %v", err)
		}
		want := map[string]bool{agent: true, windowsSystemSID: true, windowsAdministratorsSID: true}
		for i := uint32(0); i < uint32(acl.AceCount); i++ {
			ace, err := readWindowsACE(acl, i)
			if err != nil {
				t.Fatal(err)
			}
			if !want[ace.sid] || ace.mask != 0x1f01ff {
				t.Fatal("unexpected trustee or access mask in private DACL")
			}
			delete(want, ace.sid)
		}
		if len(want) != 0 {
			t.Fatal("missing trustee in private DACL")
		}
	}
	if _, err := inspectWindowsFixture(filePath, info, windowsACLPolicy{agent: agent, private: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := inspectWindowsFixture(dir, info, windowsACLPolicy{agent: agent, private: true}); err == nil {
		t.Fatal("different file accepted as the original open file")
	}
	if other, err := newPrivateWindows(handle, "private.json", false, windows.GENERIC_READ, windowsStateIdentity{agent, agent}); !errors.Is(err, fs.ErrExist) {
		if other != nil {
			other.Close()
		}
		t.Fatalf("duplicate file creation returned %v", err)
	}
}

func TestWindowsInheritedWriteGrant(t *testing.T) {
	agent, err := windowsAgentSID()
	if err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	setWindowsTestDACL(t, parent, "D:P(A;OICI;FA;;;"+agent+")(A;OICIIO;GW;;;WD)")
	entry, err := inspectWindowsFixture(parent, nil, windowsACLPolicy{agent: agent})
	if err != nil || entry.writeGrant != "" {
		t.Fatalf("inherit-only grant applied to its parent: %v", err)
	}
	child := filepath.Join(parent, "inherited")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	entry, err = inspectWindowsFixture(child, nil, windowsACLPolicy{agent: agent})
	if err != nil || !strings.Contains(entry.writeGrant, "S-1-1-0") {
		t.Fatalf("effective inherited grant was not recognized: %v", err)
	}
}

func TestWindowsMissingAndNullDACL(t *testing.T) {
	agent, err := windowsAgentSID()
	if err != nil {
		t.Fatal(err)
	}
	for _, dacl := range []string{"", "D:NO_ACCESS_CONTROL"} {
		sd, err := windows.SecurityDescriptorFromString("O:" + agent + dacl)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := windowsACLWrite(sd, windowsACLPolicy{agent: agent}); err == nil {
			t.Error("accepted a missing or null DACL")
		}
	}
}

func TestWindowsJunctionRefused(t *testing.T) {
	base := windowsProgramDataFixture(t)
	t.Setenv("AGENTSMITH_HOME", base)
	agent, err := windowsAgentSID()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(base, "target", "child"), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("cmd.exe", "/d", "/c", "mklink", "/j", "junction", "target")
	cmd.Dir = base
	if err := cmd.Run(); err != nil {
		t.Fatalf("create test junction: %v", err)
	}
	identity := windowsStateIdentity{agent, agent}
	target := filepath.Join(base, "target", "child")
	control, err := walkWindowsHandles(target, identity, windowsWalk{directory: true})
	if err != nil {
		t.Fatalf("normal directory did not pass the walk: %v", err)
	}
	control.Close()
	junction := filepath.Join(base, "junction")
	throughJunction := filepath.Join(junction, "child")
	if file, err := walkWindowsHandles(throughJunction, identity, windowsWalk{directory: true}); err == nil {
		file.Close()
		t.Fatal("trust walk accepted a junction")
	}
	elevated, err := ElevatedWindows()
	if err != nil {
		t.Fatal(err)
	}
	if !elevated {
		if err := SystemTrust().CheckPath(target); err != nil {
			t.Fatal(err)
		}
		if err := SystemTrust().CheckPath(throughJunction); err == nil {
			t.Fatal("CheckPath accepted a junction")
		}
	}
	dir := &stateDir{file: windowsTestDirectory(t, base), identity: identity}
	controlFile, err := newPrivateWindows(dir.file, "plain.json", false, windows.GENERIC_READ, identity)
	if err != nil {
		t.Fatal(err)
	}
	controlFile.Close()
	controlFile, err = dir.openFile("plain.json")
	if err != nil {
		t.Fatalf("state open rejected a regular file: %v", err)
	}
	controlFile.Close()
	if file, err := dir.openFile("junction"); err == nil {
		file.Close()
		t.Fatal("state open accepted a junction")
	}
}

func inspectWindowsFixture(path string, expected fs.FileInfo, policy windowsACLPolicy) (windowsTrustEntry, error) {
	file, err := openWindowsRoot(path)
	if err != nil {
		return windowsTrustEntry{}, err
	}
	defer file.Close()
	return inspectWindowsHandle(file, false, expected, policy)
}

func windowsTestDirectory(t *testing.T, path string) *os.File {
	t.Helper()
	file, err := openWindowsRoot(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { file.Close() })
	return file
}

func setWindowsTestDACL(t *testing.T, path, sddl string) {
	t.Helper()
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		t.Fatal(err)
	}
}

func TestWindowsStateRoundTrip(t *testing.T) {
	agent, err := windowsAgentSID()
	if err != nil {
		t.Fatal(err)
	}
	identity := windowsStateIdentity{agent: agent, owner: agent}
	parent := windowsTestDirectory(t, t.TempDir())
	file, err := newPrivateWindows(parent, "agent", true, windowsMetadataAccess|windows.FILE_TRAVERSE, identity)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	entry, err := inspectWindowsHandle(file, false, nil, windowsACLPolicy{agent: agent, private: true})
	if err != nil || !entry.dir || entry.reparse || entry.owner != agent {
		t.Fatalf("round-trip root is not private: %v", err)
	}
	// Bind the scratch home to the test account explicitly so this also
	// exercises the state I/O on VMs running tests from an elevated shell.
	dir := &stateDir{file: file, identity: identity}
	if err := dir.locked(func(tx *Tx) error {
		return tx.Save(Config{AgentToken: "asa_TESTTOKEN"})
	}); err != nil {
		t.Fatal(err)
	}
	if err := dir.locked(func(tx *Tx) error {
		cfg, err := tx.Load()
		if err != nil {
			return err
		}
		cfg.DisplayName = "build-1"
		return tx.Save(cfg)
	}); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := dir.loadVersion()
	if err != nil || cfg.AgentToken != "asa_TESTTOKEN" || cfg.DisplayName != "build-1" {
		t.Fatalf("config round trip failed: %v", err)
	}
	if err := dir.writeState(AgentState{PID: 123}); err != nil {
		t.Fatal(err)
	}
	state, _, err := dir.readState()
	if err != nil || state.PID != 123 {
		t.Fatalf("agent state round trip failed: %v", err)
	}
}

func TestWindowsStateUsesPinnedDirectoryAfterSwap(t *testing.T) {
	agent, err := windowsAgentSID()
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	home := filepath.Join(base, "home")
	moved := filepath.Join(base, "original")
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	parent := windowsTestDirectory(t, home)
	entry, err := inspectWindowsHandle(parent, false, nil, windowsACLPolicy{agent: agent})
	if err != nil || !windowsTrustedSID(entry.owner, agent) || !entry.dir {
		t.Fatalf("could not inspect original directory: %v", err)
	}
	dir := &stateDir{file: parent, identity: windowsStateIdentity{agent, agent}}

	if err := os.Rename(home, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	// Place duplicate temporary and target names at the original pathname.
	// Replacement and abort cleanup must leave both alone.
	for _, name := range []string{"agent.json", "staging.json"} {
		if err := os.WriteFile(filepath.Join(home, name), []byte("decoy"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, body := range []string{"first", "replacement"} {
		if err := dir.replace("agent.json", "staging-*.json", func(f *os.File) error {
			_, err := f.WriteString(body)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(moved, "agent.json"))
		if err != nil || string(data) != body {
			t.Fatalf("write did not land in the pinned directory: %v", err)
		}
	}

	file, err := newPrivateWindows(parent, "staging.json", false, windows.GENERIC_WRITE|windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES|windows.DELETE, dir.identity)
	if err != nil {
		t.Fatal(err)
	}
	abort := errors.New("abort state write")
	if err := dir.finishReplacement(file, "agent.json", func(*os.File) error { return abort }); !errors.Is(err, abort) {
		t.Fatalf("abort returned %v", err)
	}
	if _, err := os.Stat(filepath.Join(moved, "staging.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("pinned staging file survived cleanup: %v", err)
	}
	for _, name := range []string{"agent.json", "staging.json"} {
		data, err := os.ReadFile(filepath.Join(home, name))
		if err != nil || string(data) != "decoy" {
			t.Fatalf("decoy %s changed: %v", name, err)
		}
	}
}

func TestWindowsStateRejectsHardLinks(t *testing.T) {
	agent, err := windowsAgentSID()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	dir := &stateDir{file: windowsTestDirectory(t, home), identity: windowsStateIdentity{agent, agent}}
	write := func(file *os.File) error {
		_, err := file.WriteString("single link")
		return err
	}
	if err := dir.replace("agent.json", "state-*", write); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(home, "other.json")
	if err := os.Link(filepath.Join(home, "agent.json"), other); err != nil {
		t.Fatal(err)
	}
	file, err := dir.openFile("agent.json")
	if file != nil {
		file.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "exactly one hard link") {
		t.Fatalf("read of linked file returned %v", err)
	}
	err = dir.replace("agent.json", "state-*", func(*os.File) error {
		t.Error("writer ran for a linked replacement target")
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "exactly one hard link") {
		t.Fatalf("replacement of linked file returned %v", err)
	}
	if _, err := dir.openLock("agent.json"); err == nil || !strings.Contains(err.Error(), "exactly one hard link") {
		t.Fatalf("lock open of linked file returned %v", err)
	}
	if err := os.Remove(other); err != nil {
		t.Fatal(err)
	}
	file, err = dir.openFile("agent.json")
	if err != nil {
		t.Fatal(err)
	}
	file.Close()
}

func TestWindowsDefaultHomeAncestors(t *testing.T) {
	t.Setenv("AGENTSMITH_HOME", "")
	home, err := Home()
	if err != nil {
		t.Fatal(err)
	}
	programData, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, windows.KF_FLAG_DONT_VERIFY)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(programData, "agentsmith", "agent"); !strings.EqualFold(home, want) {
		t.Fatalf("default agent home = %q, want %q", home, want)
	}
	agent, err := windowsAgentSID()
	if err != nil {
		t.Fatal(err)
	}
	identity := windowsStateIdentity{agent, agent}
	parent, err := walkWindowsHandles(programData, identity, windowsWalk{directory: true})
	if err != nil {
		t.Fatalf("default home walk rejected ProgramData: %v", err)
	}
	parent.Close()

	// Exercise the same creation path below the real ProgramData without
	// touching the installed machine directory or agent state.
	scratch := filepath.Join(windowsProgramDataFixture(t), "agent")
	t.Setenv("AGENTSMITH_HOME", scratch)
	dir, err := walkWindowsHandles(scratch, identity, windowsWalk{directory: true, create: true, private: true})
	if err != nil {
		t.Fatalf("create isolated agent home under ProgramData: %v", err)
	}
	dir.Close()
}

func windowsProgramDataFixture(t *testing.T) string {
	t.Helper()
	data, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, windows.KF_FLAG_DONT_VERIFY)
	if err != nil {
		t.Fatal(err)
	}
	agent, err := windowsAgentSID()
	if err != nil {
		t.Fatal(err)
	}
	identity := windowsStateIdentity{agent: agent, owner: agent}
	var random [16]byte
	rand.Read(random[:])
	name := "agentsmith-trust-test-" + hex.EncodeToString(random[:])
	path := filepath.Join(data, name)
	t.Setenv("AGENTSMITH_HOME", path)
	parent, err := walkWindowsHandles(data, identity, windowsWalk{directory: true})
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	dir, err := newPrivateWindows(parent, name, true, windowsMetadataAccess, identity)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(path); err != nil {
			t.Error(err)
		}
	})
	defer dir.Close()
	entry, err := inspectWindowsHandle(dir, false, nil, windowsACLPolicy{agent: agent, private: true})
	if err != nil || !entry.dir || entry.reparse || entry.owner != agent {
		t.Fatalf("test directory is not private: %v", err)
	}
	return path
}

func TestWindowsPrivateDACLRefusals(t *testing.T) {
	agent, err := windowsAgentSID()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, descriptor, want string }{
		{"unprotected", "O:" + agent + "D:(A;;FA;;;" + agent + ")", "protected from inheritance"},
		{"inherited ACE", "O:" + agent + "D:P(A;ID;FA;;;" + agent + ")", "only explicit entries"},
		{"foreign ACE", "O:" + agent + "D:P(A;;FA;;;" + agent + ")(A;;GR;;;WD)", "only explicit entries"},
		{"wrong owner", "O:" + testForeignSID + "D:P(A;;FA;;;" + agent + ")", "owned by the agent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sd, err := windows.SecurityDescriptorFromString(tc.descriptor)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := windowsACLWrite(sd, windowsACLPolicy{agent: agent, private: true}); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("private state check returned %v", err)
			}
		})
	}

	// Also verify that a foreign read ACE on a real file is refused,
	// although the general ancestry check permits foreign readers.
	dir := &stateDir{file: windowsTestDirectory(t, t.TempDir()), identity: windowsStateIdentity{agent, agent}}
	file, err := newPrivateWindows(dir.file, "private.json", false, windows.GENERIC_READ, dir.identity)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	setWindowsTestDACL(t, file.Name(), "D:P(A;;FA;;;"+agent+")(A;;GR;;;WD)")
	if err := dir.checkOpenFile(file); err == nil || !strings.Contains(err.Error(), "only explicit entries") {
		t.Fatalf("real file with foreign access returned %v", err)
	}
}

func TestWindowsLocksHonorWait(t *testing.T) {
	agent, err := windowsAgentSID()
	if err != nil {
		t.Fatal(err)
	}
	dir := &stateDir{file: windowsTestDirectory(t, t.TempDir()), identity: windowsStateIdentity{agent, agent}}
	first, err := dir.lock("config", false)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if second, err := dir.lock("config", true); !errors.Is(err, syscall.EWOULDBLOCK) {
		if second != nil {
			second.Close()
		}
		t.Fatalf("nonblocking lock returned %v", err)
	}
	ready := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		file, err := dir.openLock(".config.lock")
		close(ready)
		if err == nil {
			defer file.Close()
			err = lockStateFile(file, false)
		}
		result <- err
	}()
	<-ready
	select {
	case err := <-result:
		t.Fatalf("blocking lock returned before release: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocking lock did not acquire after release")
	}
}
