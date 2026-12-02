//go:build windows

package config

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsPathComponents(t *testing.T) {
	paths, err := windowsPathComponents(`C:/state/runner/agent.json`)
	if err != nil || strings.Join(paths, ";") != `C:\;C:\state;C:\state\runner;C:\state\runner\agent.json` {
		t.Fatalf("components = %q, %v", paths, err)
	}
	for _, path := range []string{
		`state\agent.json`, `C:state`, `\\example.com\share\state`, `\\?\C:\state`,
		`C:\state\..\agent.json`, `C:\state.\agent.json`, `C:\state\agent.json:stream`, `C:\state\NUL.txt`,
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

	dir := filepath.Join(parent, "private")
	if _, err := createPrivateWindows(dir, true, windowsStateIdentity{agent, agent}); err != nil {
		t.Fatal(err)
	}
	filePath := filepath.Join(parent, "private.json")
	file, err := createPrivateWindows(filePath, false, windowsStateIdentity{agent, agent})
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{dir, filePath} {
		entry, err := inspectWindowsPath(path, false, nil, windowsACLPolicy{agent: agent, private: true})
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
	if _, err := inspectWindowsPath(filePath, false, info, windowsACLPolicy{agent: agent, private: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := inspectWindowsPath(dir, false, info, windowsACLPolicy{agent: agent, private: true}); err == nil {
		t.Fatal("different file accepted as the original open file")
	}
	if other, err := createPrivateWindows(filePath, false, windowsStateIdentity{agent, agent}); !errors.Is(err, fs.ErrExist) {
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
	entry, err := inspectWindowsPath(parent, false, nil, windowsACLPolicy{agent: agent})
	if err != nil || entry.writeGrant != "" {
		t.Fatalf("inherit-only grant applied to its parent: %v", err)
	}
	child := filepath.Join(parent, "inherited")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	entry, err = inspectWindowsPath(child, false, nil, windowsACLPolicy{agent: agent})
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
	base := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, "target"), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("cmd.exe", "/d", "/c", "mklink", "/j", "junction", "target")
	cmd.Dir = base
	if err := cmd.Run(); err != nil {
		t.Fatalf("create test junction: %v", err)
	}
	junction := filepath.Join(base, "junction")
	entry, err := inspectWindowsPath(junction, false, nil, windowsACLPolicy{})
	if err != nil || !entry.reparse {
		t.Fatalf("junction did not report a reparse point: %v", err)
	}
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
	base := t.TempDir()
	home := filepath.Join(base, "agent")
	t.Setenv("AGENTSMITH_HOME", home)
	if err := SystemTrust().CheckPath(base); err != nil {
		t.Skip("temporary directory does not have a trusted ancestry")
	}
	if err := Update(home, func(cfg *Config) error {
		cfg.AgentToken = "asa_TESTTOKEN"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := Update(home, func(cfg *Config) error {
		cfg.DisplayName = "build-1"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(home)
	if err != nil || cfg.AgentToken != "asa_TESTTOKEN" || cfg.DisplayName != "build-1" {
		t.Fatalf("config round trip failed: %v", err)
	}
	lock, err := Lock(home, "config", false)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Lock(home, "config", false)
	lock.Close()
	if !errors.Is(err, syscall.EWOULDBLOCK) {
		if second != nil {
			second.Close()
		}
		t.Fatalf("contended Windows lock returned %v", err)
	}
	if err := WriteState(home, AgentState{PID: 123}); err != nil {
		t.Fatal(err)
	}
	state, _, err := ReadState(home)
	if err != nil || state.PID != 123 {
		t.Fatalf("agent state round trip failed: %v", err)
	}
}
