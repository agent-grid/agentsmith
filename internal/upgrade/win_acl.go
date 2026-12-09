package upgrade

import (
	"errors"
	"fmt"
)

// The trust rule for the binary's directory, its ancestors and the binaries
// in it on Windows (SPEC.md §3.6, "The trust walk"), as a pure function of an
// owner and a DACL so it is tested on every platform. win_windows.go reads
// both from an open handle, so the object checked is the object opened.

// Well-known SIDs that may own and change the binary.
const (
	sidSystem           = "S-1-5-18"
	sidAdministrators   = "S-1-5-32-544"
	sidTrustedInstaller = "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464"
)

// ACE types and flags (winnt.h).
const (
	aceAllowed     = 0x0
	aceDenied      = 0x1
	aceInheritOnly = 0x8
)

// Access rights that let an account change, replace or rename a file or
// directory, or the entries in a directory.
const (
	rightWriteData   = 0x2 // FILE_WRITE_DATA, FILE_ADD_FILE
	rightAppendData  = 0x4 // FILE_APPEND_DATA, FILE_ADD_SUBDIRECTORY
	rightWriteEA     = 0x10
	rightDeleteChild = 0x40
	rightWriteAttrs  = 0x100
	rightDelete      = 0x10000
	rightWriteDAC    = 0x40000
	rightWriteOwner  = 0x80000
	rightMaxAllowed  = 0x02000000
	rightGenericAll  = 0x10000000
	rightGenericWr   = 0x40000000

	foreignWrite = rightWriteData | rightAppendData | rightWriteEA | rightDeleteChild | rightWriteAttrs |
		rightDelete | rightWriteDAC | rightWriteOwner | rightMaxAllowed | rightGenericAll | rightGenericWr
	// createOnly may be held by others on directories above the binary's:
	// it lets them create new names beside ours, never rename or replace
	// ours (C:\ grants it to Authenticated Users).
	createOnly = rightWriteData | rightAppendData
)

// winACE is one entry of a DACL.
type winACE struct {
	Type  byte // aceAllowed, aceDenied, or another kind (refused)
	Flags byte
	Mask  uint32
	SID   string
}

// winSecurity is an object's owner and DACL. NullDACL is a missing DACL,
// which grants everyone everything.
type winSecurity struct {
	Owner    string
	NullDACL bool
	DACL     []winACE
}

func trustedWinSID(sid string) bool {
	return sid == sidSystem || sid == sidAdministrators || sid == sidTrustedInstaller
}

// winTrust requires the owner to be SYSTEM, Administrators or
// TrustedInstaller and no allow entry for any other SID to grant a right that
// changes the object. ancestor allows create-only rights on a directory above
// the binary's. Deny entries and inherit-only entries pass; any other kind of
// entry (object, callback, conditional) fails closed.
func winTrust(sec winSecurity, ancestor bool) error {
	if !trustedWinSID(sec.Owner) {
		return fmt.Errorf("owned by %s, not by Administrators, SYSTEM or TrustedInstaller", sec.Owner)
	}
	if sec.NullDACL {
		return errors.New("has no DACL, so everyone may change it")
	}
	for _, ace := range sec.DACL {
		if ace.Flags&aceInheritOnly != 0 {
			continue
		}
		switch ace.Type {
		case aceDenied:
			continue
		case aceAllowed:
		default:
			return fmt.Errorf("has an access entry of type %d, which is not checked", ace.Type)
		}
		if trustedWinSID(ace.SID) {
			continue
		}
		mask := ace.Mask & foreignWrite
		if ancestor {
			mask &^= createOnly
		}
		if mask != 0 {
			return fmt.Errorf("lets %s change it (access mask %#x)", ace.SID, ace.Mask)
		}
	}
	return nil
}
