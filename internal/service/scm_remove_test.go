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
	reparse  bool // a junction or symbolic link: the listing says so
	linked   bool // a second hard link: seen only on the open handle
	parent   *fakeNode
	listed   bool
}

const (
	fakeAgentSID   = "S-1-5-21-1-2-3-1001"
	fakeForeignSID = "S-1-5-21-1-2-3-1002"
	fakeAdminSID   = adminSID
)

// The owner rule uninstall applies to an entry of the agent home: the
// ordinary owners for an ordinary open, the recorded agent account alone
// behind backup semantics. removeSCMState and the fake tree both call it.
func TestSCMHomeEntryOwnerRule(t *testing.T) {
	for _, c := range []struct {
		name, owner      string
		ordinary, backup bool
	}{
		{"the recorded agent account", fakeAgentSID, true, true},
		{"Administrators", adminSID, true, false},
		{"SYSTEM", systemSID, true, false},
		{"TrustedInstaller", trustedInstallerSID, true, false},
		{"another local account", fakeForeignSID, false, false},
		{"Users", "S-1-5-32-545", false, false},
		{"Everyone", "S-1-1-0", false, false},
		{"no owner", "", false, false},
	} {
		if got := scmHomeEntryOwner(c.owner, fakeAgentSID, false); got != c.ordinary {
			t.Errorf("%s, ordinary open: allowed = %v, want %v", c.name, got, c.ordinary)
		}
		if got := scmHomeEntryOwner(c.owner, fakeAgentSID, true); got != c.backup {
			t.Errorf("%s, backup semantics: allowed = %v, want %v", c.name, got, c.backup)
		}
	}
	if scmHomeEntryOwner("", "", true) || scmHomeEntryOwner("", "", false) {
		t.Error("an empty recorded SID matches an entry without an owner")
	}
}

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
// tell which entries were opened at all and which with backup semantics, and
// refuses to remove a directory that still has entries, as Windows does.
type fakeTree struct {
	opens       []string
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
				entries = append(entries, scmTreeEntry{name: name, dir: child.children != nil, reparse: child.reparse})
			}
			sort.Slice(entries, func(i, j int) bool { return entries[i].name < entries[j].name })
			return entries, nil
		},
		open: func(dir *fakeNode, name string, isDir, backup bool) (*fakeNode, error) {
			node := dir.children[name]
			if backup {
				f.backupOpens = append(f.backupOpens, name)
			} else {
				f.opens = append(f.opens, name)
			}
			switch {
			case backup && !f.holdsBackup, !backup && node.noAdmin:
				return nil, errFakeDenied
			case node.reparse, node.linked:
				// As on Windows: opened as itself, refused on the handle.
				return nil, errSCMReparseOrLinked
			}
			return node, nil
		},
		check: func(node *fakeNode, backup bool) error {
			// The production rule itself, as removeSCMState applies it.
			if scmHomeEntryOwner(node.owner, fakeAgentSID, backup) {
				return nil
			}
			return errors.New("unexpected file owner")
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
// those semantics. An entry Administrators own is removed the ordinary way.
func TestSCMHomeRemovalDeletesFilesAdministratorsCannotOpen(t *testing.T) {
	log, rotated := fakeFile("agent.log"), fakeFile("agent.log.1")
	log.noAdmin, rotated.noAdmin = true, true
	byAdmin := fakeFile("placed-by-an-administrator.txt")
	byAdmin.owner = fakeAdminSID
	home := fakeDir("agent",
		fakeFile("agent.json"), fakeFile("provision-orders.json"), fakeFile(".agent.lock"), byAdmin,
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

// What the checks refuse stays, is named, and stops the removal.
//   - A reparse point is refused from the listing: it is not opened at all,
//     with or without backup semantics, whatever its DACL says.
//   - A hard link shows only on the handle. One Administrators cannot open
//     is opened with backup semantics and refused there.
//   - With backup semantics only an entry the agent account owns passes: one
//     owned by another account stays, and so does one owned by
//     Administrators that shuts Administrators out.
//   - Without the backup privileges, a file Administrators cannot open stays.
func TestSCMHomeRemovalLeavesWhatFailsTheChecks(t *testing.T) {
	node := func(name string, set func(*fakeNode)) *fakeNode {
		n := fakeFile(name)
		set(n)
		return n
	}
	const forbidden = "reparse points and multiply linked files are forbidden"
	for _, c := range []struct {
		name        string
		entry       *fakeNode
		holdsBackup bool
		want        string
		opens       int // ordinary opens of the entry
		backupOpens int
	}{
		{"a foreign owner", node("planted.txt", func(n *fakeNode) { n.owner = fakeForeignSID }), true, "unexpected file owner", 1, 0},
		{"a foreign owner behind a DACL without Administrators", node("hidden.txt", func(n *fakeNode) { n.owner, n.noAdmin = fakeForeignSID, true }), true, "unexpected file owner", 1, 1},
		{"Administrators' own file that shuts Administrators out", node("sealed.txt", func(n *fakeNode) { n.owner, n.noAdmin = fakeAdminSID, true }), true, "unexpected file owner", 1, 1},
		{"a reparse point", node("junction", func(n *fakeNode) { n.reparse = true }), true, forbidden, 0, 0},
		{"a reparse point behind a DACL without Administrators", node("junction", func(n *fakeNode) { n.reparse, n.noAdmin = true, true }), true, forbidden, 0, 0},
		{"a hard link", node("link", func(n *fakeNode) { n.linked = true }), true, forbidden, 1, 0},
		{"a hard link behind a DACL without Administrators", node("link", func(n *fakeNode) { n.linked, n.noAdmin = true, true }), true, forbidden, 1, 1},
		{"no backup privileges", node("agent.log", func(n *fakeNode) { n.noAdmin = true }), false, "access is denied", 1, 1},
	} {
		home := fakeDir("agent", fakeDir("logs", c.entry, fakeFile("zz-after")))
		f := &fakeTree{holdsBackup: c.holdsBackup}
		err := f.tree().removeAll(home, 0)
		want := `left service data entry "logs": left service data entry "` + c.entry.name + `": ` + c.want
		if err == nil || err.Error() != want {
			t.Errorf("%s: %v, want %s", c.name, err, want)
		}
		if left := fakeNames(home); !slices.Contains(left, `logs\`+c.entry.name) || !slices.Contains(left, `logs\zz-after`) {
			t.Errorf("%s: left %v, want the entry and what follows it kept", c.name, left)
		}
		count := func(opens []string) int {
			n := 0
			for _, name := range opens {
				if name == c.entry.name {
					n++
				}
			}
			return n
		}
		if count(f.opens) != c.opens || count(f.backupOpens) != c.backupOpens {
			t.Errorf("%s: opened %d times and %d times with backup semantics, want %d and %d",
				c.name, count(f.opens), count(f.backupOpens), c.opens, c.backupOpens)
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
