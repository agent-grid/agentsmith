package config

import (
	"errors"
	"io/fs"
	"strings"
	"testing"
)

const testAgentSID = "S-1-5-21-1-2-3-1000"
const testForeignSID = "S-1-5-21-1-2-3-1001"

func TestWindowsDACLWritePolicy(t *testing.T) {
	for _, tt := range []struct {
		name  string
		entry windowsACE
		bad   bool
	}{
		{"owner", windowsACE{testAgentSID, 0, 0, 0x10000000}, false},
		{"administrators", windowsACE{windowsAdministratorsSID, 0, 0, 0x10000000}, false},
		{"system", windowsACE{windowsSystemSID, 0, 0, 0x10000000}, false},
		{"foreign read and traverse", windowsACE{testForeignSID, 0, 0, 0xa0000000}, false},
		{"everyone full control", windowsACE{"S-1-1-0", 0, 0, 0x1f01ff}, true},
		{"owner rights is a distinct SID", windowsACE{"S-1-3-4", 0, 0, 0x40000}, true},
		{"foreign generic write", windowsACE{testForeignSID, 0, 0, 0x40000000}, true},
		{"foreign append", windowsACE{testForeignSID, 0, 0, 0x4}, true},
		{"foreign change extended attributes", windowsACE{testForeignSID, 0, 0, 0x10}, true},
		{"ProgramData mask inside the home", windowsACE{testForeignSID, 0, 0x02, 0x116}, true},
		{"foreign change attributes", windowsACE{testForeignSID, 0, 0, 0x100}, true},
		{"foreign delete child", windowsACE{testForeignSID, 0, 0, 0x40}, true},
		{"foreign delete", windowsACE{testForeignSID, 0, 0, 0x10000}, true},
		{"foreign change owner", windowsACE{testForeignSID, 0, 0, 0x80000}, true},
		{"foreign deny", windowsACE{testForeignSID, 1, 0, 0x10000000}, false},
		{"inherited foreign write", windowsACE{testForeignSID, 0, 0x10, 0x2}, true},
		{"inheritable foreign write", windowsACE{testForeignSID, 0, 0x3, 0x2}, true},
		{"inherit only foreign write", windowsACE{testForeignSID, 0, 0xb, 0x2}, false},
		{"unknown ACE type", windowsACE{testAgentSID, 9, 0, 0x2}, true},
		{"unknown ACE flags", windowsACE{testAgentSID, 0, 0x20, 0x2}, true},
		{"missing SID", windowsACE{"", 0, 0, 0x2}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			grant, err := tt.entry.foreignWrite(testAgentSID, false)
			if got := grant != "" || err != nil; got != tt.bad {
				t.Fatalf("foreignWrite returned %q, %v", grant, err)
			}
		})
	}
}

func TestWindowsTrustAncestorWalk(t *testing.T) {
	paths := []string{`C:\`, `C:\state`, `C:\state\agent.json`}
	for _, tt := range []struct {
		name string
		at   int
		edit func(*windowsTrustEntry)
		err  error
		want string
	}{
		{"trusted", 0, func(*windowsTrustEntry) {}, nil, ""},
		{"foreign root owner", 0, func(e *windowsTrustEntry) { e.owner = testForeignSID }, nil, "owner"},
		{"foreign ancestor write", 1, func(e *windowsTrustEntry) { e.writeGrant = "foreign grant" }, nil, "write"},
		{"ancestor reparse", 1, func(e *windowsTrustEntry) { e.reparse = true }, nil, "reparse"},
		{"leaf reparse", 2, func(e *windowsTrustEntry) { e.reparse = true }, nil, "reparse"},
		{"ancestor is file", 1, func(e *windowsTrustEntry) { e.dir = false }, nil, "directory"},
		{"inspection denied", 1, func(*windowsTrustEntry) {}, fs.ErrPermission, "inspect"},
		{"missing leaf", 2, func(*windowsTrustEntry) {}, fs.ErrNotExist, "inspect"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			visits := 0
			err := walkWindowsTrust(paths, testAgentSID, func(path string, root bool) (windowsTrustEntry, error) {
				i := visits
				visits++
				if path != paths[i] || root != (i == 0) {
					t.Fatalf("unexpected inspection of %q (root %t)", path, root)
				}
				entry := windowsTrustEntry{owner: windowsSystemSID, dir: i < len(paths)-1}
				if i == tt.at {
					tt.edit(&entry)
					return entry, tt.err
				}
				return entry, nil
			})
			if tt.want == "" {
				if err != nil || visits != len(paths) {
					t.Fatalf("walk returned %v after %d inspections", err, visits)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), paths[tt.at]) || visits != tt.at+1 {
				t.Fatalf("walk returned %v after %d inspections", err, visits)
			}
			if tt.err != nil && !errors.Is(err, tt.err) {
				t.Fatalf("error %v does not wrap %v", err, tt.err)
			}
		})
	}
}

// The create exception covers only directories above the tree (SPEC.md
// §3.6). For the default home the tree is the machine directory,
// %ProgramData%\agentsmith, so it is strict like the home below it; an
// AGENTSMITH_HOME override is its own tree.
func TestWindowsCreateExceptionLocation(t *testing.T) {
	home := []string{`C:\`, `C:\ProgramData`, `C:\ProgramData\agentsmith`, `C:\ProgramData\agentsmith\agent`}
	tree := windowsExceptionTree(home, false)
	for _, path := range []string{`c:\`, home[1]} {
		if !aboveWindowsHome(path, tree) {
			t.Errorf("excluded ancestor %q", path)
		}
	}
	for _, path := range []string{home[2], home[3], home[3] + `\cache`, `C:\Other`, `C:\programdata`, `D:\`} {
		if aboveWindowsHome(path, tree) {
			t.Errorf("allowed create exception outside the strict ancestry at %q", path)
		}
	}

	override := []string{`C:\`, `C:\ProgramData`, `C:\ProgramData\custom-agent`}
	tree = windowsExceptionTree(override, true)
	for _, path := range []string{`C:\`, override[1]} {
		if !aboveWindowsHome(path, tree) {
			t.Errorf("override: excluded ancestor %q", path)
		}
	}
	for _, path := range []string{override[2], override[2] + `\cache`} {
		if aboveWindowsHome(path, tree) {
			t.Errorf("override: allowed create exception at or below the home %q", path)
		}
	}
}

func TestWindowsAncestorCreateException(t *testing.T) {
	for _, tt := range []struct {
		mask    uint32
		allowed bool
	}{
		{0x2, true}, {0x4, true}, {0x6, true}, {0x10, true}, {0x100, true}, {0x116, true}, {0x156, false},
		{0x10006, false}, {0x40006, false}, {0x80006, false},
		{0x40000006, false}, {0x10000006, false},
	} {
		ace := windowsACE{testForeignSID, windowsAllowACE, 0, tt.mask}
		grant, err := ace.foreignWrite(testAgentSID, true)
		if err != nil || (grant == "") != tt.allowed {
			t.Errorf("mask %#x: grant = %q, error = %v", tt.mask, grant, err)
		}
	}
}

func TestWindowsReservedStateNames(t *testing.T) {
	reserved := []string{"CON", "PrN", "AUX", "nul", "CONIN$", "CONOUT$", "COM¹", "LPT²", "COM³"}
	for digit := '1'; digit <= '9'; digit++ {
		reserved = append(reserved, "CoM"+string(digit), "lPt"+string(digit))
	}
	for _, name := range reserved {
		for _, suffix := range []string{"", ".txt", ".tar.gz", ".", " ", " .txt"} {
			full := name + suffix
			if validWindowsStateName(full) {
				t.Errorf("accepted Windows device name %q", full)
			}
		}
	}
	for _, name := range []string{"control", "auxiliary", "nulled.txt", "COM10.txt", "LPT10", ".config.lock", "runner data"} {
		if !validWindowsStateName(name) {
			t.Errorf("refused ordinary Windows name %q", name)
		}
	}
}
