package service

import (
	"errors"
	"fmt"
	"io"
)

// scmTreeEntry is one name in a directory of the tree being removed, as the
// directory's own listing describes it.
type scmTreeEntry struct {
	name string
	dir  bool
	// reparse: the listing says the entry is a reparse point (a junction, a
	// symbolic link, a mount point).
	reparse bool
}

const (
	adminSID            = "S-1-5-32-544"
	systemSID           = "S-1-5-18"
	trustedInstallerSID = "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464"
)

func adminOwnsSCMFile(sid string) bool {
	return sid == adminSID || sid == systemSID || sid == trustedInstallerSID
}

// scmHomeEntryOwner reports whether uninstall may remove an entry of the
// agent home that has this owner. Opened the ordinary way: the recorded
// agent account, SYSTEM, Administrators or TrustedInstaller. Opened with
// backup semantics, which pass whatever the DACL says: the recorded agent
// account only. That is the case they exist for (a file the service created
// under its token's default DACL); an entry another of those owners sealed
// against Administrators stays.
func scmHomeEntryOwner(owner, agentSID string, backup bool) bool {
	if owner == "" || agentSID == "" {
		return false
	}
	if backup {
		return owner == agentSID
	}
	return owner == agentSID || adminOwnsSCMFile(owner)
}

// errSCMReparseOrLinked is the refusal for an entry that is a reparse point
// or has more than one hard link.
var errSCMReparseOrLinked = errors.New("reparse points and multiply linked files are forbidden")

// scmTree removes the agent home during an elevated uninstall. The tree is
// writable by the agent account, so every step goes through a handle
// (SPEC.md §3.6, elevated commands): an entry is opened relative to its
// parent's handle, never through a reparse point and never when it has
// another hard link; its owner and DACL are read from that handle; and it is
// deleted through that same handle. Nothing is re-ACLed and no owner changes:
// an entry that fails a check stays and is named.
type scmTree[H any] struct {
	// read returns the next entries of dir, and io.EOF after the last.
	read func(dir H) ([]scmTreeEntry, error)
	// open opens name in dir for deletion (and listing, for a directory).
	// With backup it asks for backup and restore semantics, which grant that
	// access to a holder of the backup and restore privileges whatever the
	// entry's DACL says. The open changes nothing on disk.
	open func(dir H, name string, isDir, backup bool) (H, error)
	// check verifies the owner and the DACL of the open entry. backup says
	// the entry was opened with backup semantics, where only an entry the
	// agent account itself owns passes.
	check  func(h H, backup bool) error
	remove func(H) error
	close  func(H)
	// denied reports an open refused by the entry's DACL.
	denied func(error) bool
}

func (t scmTree[H]) removeAll(dir H, depth int) error {
	if depth == 64 {
		return errors.New("service data nesting exceeds the safe removal limit")
	}
	for {
		entries, err := t.read(dir)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := t.removeEntry(dir, entry, depth); err != nil {
				return fmt.Errorf("left service data entry %q: %w", entry.name, err)
			}
		}
	}
}

func (t scmTree[H]) removeEntry(dir H, entry scmTreeEntry, depth int) error {
	if entry.reparse {
		// Refused from the listing alone: it is never opened, with or
		// without backup semantics. An entry that becomes a reparse point
		// after the listing is refused on its handle by open.
		return errSCMReparseOrLinked
	}
	h, err := t.open(dir, entry.name, entry.dir, false)
	backup := err != nil && t.denied(err)
	if backup {
		// A file the service created under its token's default DACL has no
		// entry for Administrators (#365). Backup semantics open it without
		// taking ownership or changing that DACL; the checks below still
		// decide whether it is ours to delete.
		h, err = t.open(dir, entry.name, entry.dir, true)
	}
	if err != nil {
		return err
	}
	defer t.close(h)
	if err := t.check(h, backup); err != nil {
		return err
	}
	if entry.dir {
		if err := t.removeAll(h, depth+1); err != nil {
			return err
		}
	}
	return t.remove(h)
}
