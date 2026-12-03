package service

import (
	"errors"
	"golang.org/x/sys/windows"
	"path/filepath"
	"unsafe"
)

const (
	fileDeleteChild     = 0x40
	adminSID            = "S-1-5-32-544"
	systemSID           = "S-1-5-18"
	trustedInstallerSID = "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464"
	fileMutation        = windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA | windows.FILE_WRITE_EA |
		windows.FILE_WRITE_ATTRIBUTES | fileDeleteChild | windows.DELETE |
		windows.WRITE_DAC | windows.WRITE_OWNER | windows.ACCESS_SYSTEM_SECURITY | windows.MAXIMUM_ALLOWED |
		windows.GENERIC_WRITE | windows.GENERIC_ALL
)

// openSCMFile reads the entry itself and refuses a reparse point, even if
// its target would otherwise pass the ACL check.
func openSCMFile(path string, access uint32, directory bool) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	handle, err := windows.CreateFile(name, access|windows.READ_CONTROL,
		windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return 0, err
	}
	var info windows.ByHandleFileInformation
	kind, kindErr := windows.GetFileType(handle)
	infoErr := windows.GetFileInformationByHandle(handle, &info)
	if kindErr != nil || infoErr != nil || kind != windows.FILE_TYPE_DISK ||
		info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		(info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) != directory ||
		(!directory && info.NumberOfLinks != 1) {
		windows.CloseHandle(handle)
		return 0, errors.New("expected a local, regular filesystem entry without reparse points")
	}
	return handle, nil
}

func inspectSCMFileACL(handle windows.Handle, ownerAllowed, accessAllowed func(string) bool, accessMask uint32) error {
	sd, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !ownerAllowed(owner.String()) {
		return errors.New("unexpected file owner")
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil {
		return errors.New("missing file ACL")
	}
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, i, &ace); err != nil {
			return err
		}
		if ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 || ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE {
			continue
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Header.AceSize < 16 {
			return errors.New("unsupported file ACL entry")
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if uint32(ace.Mask)&accessMask != 0 && (!sid.IsValid() || !accessAllowed(sid.String())) {
			return errors.New("the ACL grants access to another account")
		}
	}
	return nil
}

func adminOwnsSCMFile(sid string) bool {
	return sid == adminSID || sid == systemSID || sid == trustedInstallerSID
}

func checkSCMBinaryACL(path string) error {
	for _, entry := range []struct {
		name string
		dir  bool
	}{{filepath.Dir(filepath.Dir(path)), true}, {filepath.Dir(path), true}, {path, false}} {
		handle, err := openSCMFile(entry.name, windows.FILE_READ_ATTRIBUTES, entry.dir)
		if err != nil {
			return err
		}
		mask := uint32(fileMutation)
		if entry.name == filepath.Dir(filepath.Dir(path)) {
			// Creating a new sibling name under Program Files is harmless.
			// The installation directory itself must bar all foreign writes.
			mask &^= windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA
		}
		err = inspectSCMFileACL(handle, adminOwnsSCMFile, adminOwnsSCMFile, mask)
		windows.CloseHandle(handle)
		if err != nil {
			return err
		}
	}
	return nil
}
