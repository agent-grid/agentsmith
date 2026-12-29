//go:build !windows

package keeper

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/agent-grid/agentsmith/internal/agent/config"
)

// The rule itself, one cause at a time: a test can't make files that belong to
// root, so everything but one entry looks as if it did.
func TestRootRule(t *testing.T) {
	folder, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(folder, "keeper.json")
	if err := os.WriteFile(path, []byte(goodFile), 0o644); err != nil {
		t.Fatal(err)
	}
	real := config.SystemTrust()
	t.Cleanup(func() { systemTrust = config.SystemTrust })
	me := uint32(os.Geteuid()) + 1 // never root
	for name, c := range map[string]struct {
		entry string
		as    config.FileOwner // of entry; its mode bits are added
		want  string           // "": it is read
	}{
		"all of root":          {"", config.FileOwner{}, ""},
		"file of an account":   {path, config.FileOwner{UID: me}, "keeper.json is owned by uid"},
		"folder of an account": {folder, config.FileOwner{UID: me}, filepath.Base(folder) + " is owned by uid"},
		"file for the group":   {path, config.FileOwner{Mode: 0o020}, "keeper.json is writable by group or others"},
		"folder for everybody": {folder, config.FileOwner{Mode: 0o002}, filepath.Base(folder) + " is writable by group or others"},
		"folder with an ACL":   {folder, config.FileOwner{ACLWrite: "user:7 allow write"}, filepath.Base(folder) + " has an ACL entry"},
	} {
		systemTrust = func() config.Trust {
			return config.Trust{EUID: int(me), Readlink: real.Readlink, Lstat: func(p string) (config.FileOwner, error) {
				fi, err := os.Lstat(p)
				if err != nil {
					return config.FileOwner{}, err
				}
				owner := config.FileOwner{Mode: fi.Mode() &^ 0o022}
				if p == c.entry {
					owner.UID, owner.Mode, owner.ACLWrite = c.as.UID, owner.Mode|c.as.Mode, c.as.ACLWrite
				}
				return owner, nil
			}}
		}
		f, err := Load(path)
		if c.want == "" {
			if err != nil || len(f.Machines) != 2 {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), "must belong to root") || !strings.Contains(err.Error(), c.want) || len(f.Machines) != 0 {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Opening a pipe would wait for a writer.
func TestLoadRefusesAPipe(t *testing.T) {
	pipe := filepath.Join(t.TempDir(), "keeper.json")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Skip("no named pipes here")
	}
	old := checkPath
	t.Cleanup(func() { checkPath = old })
	checkPath = func(string) error { return nil }
	if fi, err := os.Lstat(pipe); err != nil || fi.Mode()&fs.ModeNamedPipe == 0 {
		t.Fatalf("no pipe: %v", err)
	}
	if _, err := Load(pipe); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatal(err)
	}
}
