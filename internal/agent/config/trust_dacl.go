package config

import (
	"errors"
	"fmt"
	"strings"
)

const (
	windowsAdministratorsSID = "S-1-5-32-544"
	windowsSystemSID         = "S-1-5-18"
	windowsInstallerSID      = "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464"

	windowsAllowACE    = 0
	windowsDenyACE     = 1
	windowsInheritOnly = 0x08
	windowsKnownFlags  = 0x1f // Object/container inherit, no-propagate, inherit-only, inherited.

	// Win32 file access masks. File and directory write/append bits overlap
	// with directory add-file/add-subdirectory. Deletion, metadata changes,
	// and changes to security information also count as writes.
	// Stock ProgramData grants these rights to Users. They allow new names
	// and changes to the ancestor's own metadata, without granting delete,
	// replacement or control over an existing child's DACL.
	windowsAncestorWriteMask = 0x00000116
	windowsWriteMask         = 0x00000156 | // Write/append data, write EA, delete child, write attributes.
		0x000d0000 | // DELETE, WRITE_DAC, WRITE_OWNER.
		0x03000000 | // ACCESS_SYSTEM_SECURITY, MAXIMUM_ALLOWED.
		0x50000000 // GENERIC_WRITE, GENERIC_ALL.
)

type windowsACE struct {
	sid         string
	kind, flags uint8
	mask        uint32
}

func (ace windowsACE) foreignWrite(agent string, ancestor bool) (string, error) {
	if ace.kind != windowsAllowACE && ace.kind != windowsDenyACE {
		return "", fmt.Errorf("unsupported DACL ACE type %d", ace.kind)
	}
	if ace.flags & ^uint8(windowsKnownFlags) != 0 || ace.sid == "" {
		return "", errors.New("invalid DACL ACE flags or SID")
	}
	// Inherit-only entries grant nothing on this object. An effective
	// inherited entry is evaluated normally when we inspect the child.
	if ace.kind == windowsDenyACE || ace.flags&windowsInheritOnly != 0 {
		return "", nil
	}
	write := ace.mask & windowsWriteMask
	if ancestor {
		write &^= windowsAncestorWriteMask
	}
	if write != 0 && !windowsTrustedSID(ace.sid, agent) {
		return fmt.Sprintf("SID %s grants access mask %#08x", ace.sid, ace.mask), nil
	}
	return "", nil
}

func windowsTrustedSID(sid, agent string) bool {
	return sid != "" && (sid == agent || sid == windowsAdministratorsSID || sid == windowsSystemSID || sid == windowsInstallerSID)
}

type windowsTrustEntry struct {
	owner, writeGrant string
	dir, reparse      bool
}

func walkWindowsTrust(paths []string, agent string, inspect func(string, bool) (windowsTrustEntry, error)) error {
	for i, path := range paths {
		entry, err := inspect(path, i == 0)
		if err != nil {
			return fmt.Errorf("%s: could not inspect: %w", path, err)
		}
		switch {
		case entry.reparse:
			return fmt.Errorf("%s: reparse points are forbidden in agent state paths", path)
		case !windowsTrustedSID(entry.owner, agent):
			return fmt.Errorf("%s: owner must be the agent, Administrators, SYSTEM or TrustedInstaller", path)
		case entry.writeGrant != "":
			return fmt.Errorf("%s: DACL lets another account write (%s)", path, entry.writeGrant)
		case !entry.dir && (i == 0 || i < len(paths)-1):
			return fmt.Errorf("%s: not a directory", path)
		}
	}
	return nil
}

// windowsExceptionTree returns the components of the tree whose strict
// ancestors get the create exception (SPEC.md §3.6: never at or below the
// tree's root). The default home's tree is the machine directory,
// %ProgramData%\agentsmith, which holds provision.json beside agent\, so it is
// checked strictly too. An AGENTSMITH_HOME override is its own tree.
func windowsExceptionTree(homePaths []string, override bool) []string {
	if override || len(homePaths) < 2 {
		return homePaths
	}
	return homePaths[:len(homePaths)-1]
}

// aboveWindowsHome reports whether path is strictly above the tree's root,
// the last of treePaths. Compare subpaths exactly because Windows
// directories can opt into case-sensitive lookup. The drive letter itself is
// case-insensitive.
func aboveWindowsHome(path string, treePaths []string) bool {
	for _, ancestor := range treePaths[:len(treePaths)-1] {
		if strings.EqualFold(path[:2], ancestor[:2]) && path[2:] == ancestor[2:] {
			return true
		}
	}
	return false
}
