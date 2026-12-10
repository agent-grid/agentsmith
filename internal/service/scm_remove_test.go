package service

import (
	"errors"
	"io"
	"slices"
	"sort"
	"strings"
	"testing"
)

// fakeNode is an entry of a fake agent home.
type fakeNode struct {
	name     string
	children map[string]*fakeNode // nil for a file
	owner    string
	noAdmin  bool // the DACL has no entry for Administrators (#365)
	reparse  bool // a junction or a multiply linked file: no open succeeds
	parent   *fakeNode
	listed   bool
}

const (
	fakeAgentSID   = "S-1-5-21-1-2-3-1001"
	fakeForeignSID = "S-1-5-21-1-2-3-1002"
)

var errFakeDenied = errors.New("access is denied")

func fakeDir(name string, children ...*fakeNode) *fakeNode {
	d := &fakeNode{name: name, owner: fakeAgentSID, children: map[string]*fakeNode{}}
	for _, c := range children {
		c.parent = d
		d.children[c.name] = c
	}
	return d
}

func fakeFile(name string) *fakeNode { return &fakeNode{name: name, owner: fakeAgentSID} }

// fakeTree is scmTree over fakeNodes. It records every open, so a test can
// tell which entries needed backup semantics, and refuses to remove a
// directory that still has entries, as Windows does.
type fakeTree struct {
	backupOpens []string
	holdsBackup bool // the caller holds the backup and restore privileges
}

func (f *fakeTree) tree() scmTree[*fakeNode] {
	return scmTree[*fakeNode]{
		read: func(dir *fakeNode) ([]scmTreeEntry, error) {
			if dir.listed {
				return nil, io.EOF
			}
			dir.listed = true
			var entries []scmTreeEntry
			for name, child := range dir.children {
				entries = append(entries, scmTreeEntry{name: name, dir: child.children != nil})
			}
			sort.Slice(entries, func(i, j int) bool { return entries[i].name < entries[j].name })
			return entries, nil
		},
		open: func(dir *fakeNode, name string, isDir, backup bool) (*fakeNode, error) {
			node := dir.children[name]
			switch {
			case node.reparse:
				return nil, errors.New("reparse points and multiply linked files are forbidden")
			case backup:
				f.backupOpens = append(f.backupOpens, name)
				if !f.holdsBackup {
					return nil, errFakeDenied
				}
			case node.noAdmin:
				return nil, errFakeDenied
			}
			return node, nil
		},
		check: func(node *fakeNode) error {
			if node.owner != fakeAgentSID {
				return errors.New("unexpected file owner")
			}
			return nil
		},
		remove: func(node *fakeNode) error {
			if len(node.children) != 0 {
				return errors.New("the directory is not empty")
			}
			delete(node.parent.children, node.name)
			return nil
		},
		close:  func(*fakeNode) {},
		denied: func(err error) bool { return errors.Is(err, errFakeDenied) },
	}
}

func fakeNames(dir *fakeNode) []string {
	var names []string
	for name, child := range dir.children {
		names = append(names, name)
		for _, below := range fakeNames(child) {
			names = append(names, name+`\`+below)
		}
	}
	sort.Strings(names)
	return names
}

// #365, cause 1: logs\agent.log carries the service token's default DACL,
// without Administrators. It is opened with backup semantics, checked like
// any other entry and deleted; entries Administrators can open never use
// those semantics.
func TestSCMHomeRemovalDeletesFilesAdministratorsCannotOpen(t *testing.T) {
	log, rotated := fakeFile("agent.log"), fakeFile("agent.log.1")
	log.noAdmin, rotated.noAdmin = true, true
	home := fakeDir("agent",
		fakeFile("agent.json"), fakeFile("provision-orders.json"), fakeFile(".agent.lock"),
		fakeDir("logs", log, rotated),
		fakeDir("cache", fakeDir("tmp", fakeFile("runner.zip"))))
	f := &fakeTree{holdsBackup: true}
	if err := f.tree().removeAll(home, 0); err != nil {
		t.Fatal(err)
	}
	if left := fakeNames(home); len(left) != 0 {
		t.Fatalf("left in the agent home: %v", left)
	}
	if want := []string{"agent.log", "agent.log.1"}; !slices.Equal(f.backupOpens, want) {
		t.Fatalf("opened with backup semantics: %v, want %v", f.backupOpens, want)
	}
}

// What the checks refuse stays, is named, and stops the removal: a file with
// a foreign owner (also when only backup semantics could open it), a reparse
// point or hard link, and a file Administrators cannot open when the backup
// privileges are not held.
func TestSCMHomeRemovalLeavesWhatFailsTheChecks(t *testing.T) {
	foreign := fakeFile("planted.txt")
	foreign.owner = fakeForeignSID
	hidden := fakeFile("hidden.txt")
	hidden.owner, hidden.noAdmin = fakeForeignSID, true
	link := fakeFile("link")
	link.reparse = true
	link.noAdmin = true
	log := fakeFile("agent.log")
	log.noAdmin = true
	for _, c := range []struct {
		name        string
		entry       *fakeNode
		holdsBackup bool
		want        string
	}{
		{"a foreign owner", foreign, true, `"planted.txt": unexpected file owner`},
		{"a foreign owner behind a DACL without Administrators", hidden, true, `"hidden.txt": unexpected file owner`},
		{"a reparse point or hard link", link, true, `"link": reparse points and multiply linked files are forbidden`},
		{"no backup privileges", log, false, `"agent.log": access is denied`},
	} {
		home := fakeDir("agent", fakeDir("logs", c.entry, fakeFile("zz-after")))
		f := &fakeTree{holdsBackup: c.holdsBackup}
		err := f.tree().removeAll(home, 0)
		if err == nil || !strings.Contains(err.Error(), `left service data entry "logs": left service data entry `+c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
		if left := fakeNames(home); !slices.Contains(left, `logs\`+c.entry.name) || !slices.Contains(left, `logs\zz-after`) {
			t.Errorf("%s: left %v, want the entry and what follows it kept", c.name, left)
		}
		if c.entry.reparse && len(f.backupOpens) != 0 {
			t.Errorf("%s: retried with backup semantics: %v", c.name, f.backupOpens)
		}
	}
}

func TestSCMHomeRemovalStopsAtTheNestingLimit(t *testing.T) {
	home := fakeDir("agent")
	dir := home
	for range 70 {
		next := fakeDir("d")
		next.parent = dir
		dir.children["d"] = next
		dir = next
	}
	f := &fakeTree{holdsBackup: true}
	if err := f.tree().removeAll(home, 0); err == nil || !strings.Contains(err.Error(), "nesting exceeds") {
		t.Fatalf("a tree nested 70 deep: %v", err)
	}
}
