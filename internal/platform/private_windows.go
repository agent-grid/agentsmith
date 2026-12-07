package platform

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	windowsSystemSID = "S-1-5-18"
	windowsAdminsSID = "S-1-5-32-544"
)

func windowsProcessUser() (string, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", err
	}
	if user.User.Sid == nil || !user.User.Sid.IsValid() {
		return "", errors.New("process token has no valid user SID")
	}
	return user.User.Sid.String(), nil
}

// WindowsPrivateSecurity builds the protected descriptor used for private
// state: access for the account, SYSTEM and Administrators.
func WindowsPrivateSecurity(owner, account string) (*windows.SECURITY_DESCRIPTOR, error) {
	dacl := "D:P(A;;FA;;;SY)(A;;FA;;;BA)"
	if account != windowsSystemSID && account != windowsAdminsSID {
		dacl += "(A;;FA;;;" + account + ")"
	}
	return windows.SecurityDescriptorFromString("O:" + owner + dacl)
}

// CreateWindowsPrivateFile opens a new file with its DACL set at creation.
func CreateWindowsPrivateFile(path string, access uint32) (windows.Handle, error) {
	name, err := windowsPrivatePath(path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	user, err := windowsProcessUser()
	if err != nil {
		return windows.InvalidHandle, err
	}
	sd, err := WindowsPrivateSecurity(user, user)
	if err != nil {
		return windows.InvalidHandle, err
	}
	sa := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	handle, err := windows.CreateFile(name, access|windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES, 0, &sa,
		windows.CREATE_NEW, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return windows.InvalidHandle, err
	}
	if err := checkWindowsPrivateObject(handle, user, false); err != nil {
		windows.CloseHandle(handle)
		return windows.InvalidHandle, err
	}
	return handle, nil
}

// CreateWindowsPrivateDir creates a single directory with a protected DACL.
func CreateWindowsPrivateDir(path string) error {
	name, err := windowsPrivatePath(path)
	if err != nil {
		return err
	}
	user, err := windowsProcessUser()
	if err != nil {
		return err
	}
	sd, err := WindowsPrivateSecurity(user, user)
	if err != nil {
		return err
	}
	sa := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	return windows.CreateDirectory(name, &sa)
}

// OpenWindowsPrivateObject verifies the owner, access and object type on
// the returned handle, which the caller must close. The process user is
// also the agent account when invoked in the agent service.
func OpenWindowsPrivateObject(path string, directory bool) (windows.Handle, error) {
	name, err := windowsPrivatePath(path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	user, err := windowsProcessUser()
	if err != nil {
		return windows.InvalidHandle, err
	}
	flags := uint32(windows.FILE_FLAG_OPEN_REPARSE_POINT)
	access := uint32(windows.GENERIC_READ)
	if directory {
		flags |= windows.FILE_FLAG_BACKUP_SEMANTICS
		access = windows.READ_CONTROL | windows.FILE_READ_ATTRIBUTES
	}
	handle, err := windows.CreateFile(name, access, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, flags, 0)
	if err != nil {
		return windows.InvalidHandle, err
	}
	if err := checkWindowsPrivateObject(handle, user, directory); err != nil {
		windows.CloseHandle(handle)
		return windows.InvalidHandle, err
	}
	return handle, nil
}

func windowsPrivatePath(path string) (*uint16, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, errors.New("cannot resolve the file path")
	}
	// Reject device paths, remote shares and alternate data streams.
	if len(filepath.VolumeName(abs)) != 2 || !filepath.IsAbs(abs) || strings.Contains(abs[2:], ":") {
		return nil, errors.New("expected a local drive path without an alternate stream")
	}
	return windows.UTF16PtrFromString(`\\?\` + abs)
}

// CheckWindowsPrivateFile verifies a caller-owned open handle without
// resolving its path again.
func CheckWindowsPrivateFile(handle windows.Handle) error {
	user, err := windowsProcessUser()
	if err != nil {
		return err
	}
	return checkWindowsPrivateObject(handle, user, false)
}

func windowsDiskObject(handle windows.Handle, directory bool) (windows.ByHandleFileInformation, error) {
	var info windows.ByHandleFileInformation
	kind, err := windows.GetFileType(handle)
	if err != nil {
		return info, err
	}
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return info, err
	}
	isDir := info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0
	if kind != windows.FILE_TYPE_DISK || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || isDir != directory {
		return info, errors.New("unexpected file type or reparse point")
	}
	return info, nil
}

func checkWindowsPrivateObject(handle windows.Handle, user string, directory bool) error {
	info, err := windowsDiskObject(handle, directory)
	if err != nil {
		return err
	}
	if !directory && info.NumberOfLinks != 1 {
		return errors.New("the file must have exactly one hard link")
	}
	var volumeFlags uint32
	if err := windows.GetVolumeInformationByHandle(handle, nil, 0, nil, nil, &volumeFlags, nil, 0); err != nil {
		return err
	}
	if volumeFlags&windows.FILE_PERSISTENT_ACLS == 0 {
		return errors.New("the volume does not support persistent ACLs")
	}
	sd, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	if sd == nil || !sd.IsValid() {
		return errors.New("invalid file security descriptor")
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !owner.IsValid() || !windowsPrivateSID(owner.String(), user) {
		return errors.New("the owner must be the current user, SYSTEM or Administrators")
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return errors.New("a valid, non-null DACL is required")
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		sid, kind, flags, mask, err := WindowsBasicACE(dacl, i)
		if err != nil {
			return err
		}
		if kind == windows.ACCESS_ALLOWED_ACE_TYPE && mask != 0 &&
			(flags&windows.INHERIT_ONLY_ACE == 0 || directory) && !windowsPrivateSID(sid, user) {
			return errors.New("the DACL grants access outside the current user, SYSTEM and Administrators")
		}
	}
	return nil
}

func windowsPrivateSID(sid, user string) bool {
	return sid == user || sid == windowsSystemSID || sid == windowsAdminsSID
}

// WindowsBasicACE decodes an ordinary allow or deny ACE and rejects layouts
// whose effect the caller cannot establish.
func WindowsBasicACE(acl *windows.ACL, index uint32) (sid string, kind, flags byte, mask uint32, err error) {
	var raw *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(acl, index, &raw); err != nil {
		return "", 0, 0, 0, err
	}
	if raw == nil {
		return "", 0, 0, 0, errors.New("missing DACL ACE")
	}
	header := raw.Header
	if header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE && header.AceType != windows.ACCESS_DENIED_ACE_TYPE {
		return "", 0, 0, 0, fmt.Errorf("unsupported DACL ACE type %d", header.AceType)
	}
	const inheritanceFlags = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE |
		windows.NO_PROPAGATE_INHERIT_ACE | windows.INHERIT_ONLY_ACE | windows.INHERITED_ACE
	if header.AceFlags & ^byte(inheritanceFlags) != 0 {
		return "", 0, 0, 0, errors.New("unsupported DACL ACE flags")
	}
	const sidOffset = int(unsafe.Offsetof(windows.ACCESS_ALLOWED_ACE{}.SidStart))
	const sidHeaderSize = 8
	size := int(header.AceSize)
	if size < sidOffset+sidHeaderSize {
		return "", 0, 0, 0, errors.New("truncated DACL ACE SID")
	}
	data := unsafe.Slice((*byte)(unsafe.Pointer(raw)), size)
	if size != sidOffset+sidHeaderSize+4*int(data[sidOffset+1]) {
		return "", 0, 0, 0, errors.New("invalid DACL ACE SID length")
	}
	trustee := (*windows.SID)(unsafe.Pointer(&raw.SidStart))
	if !trustee.IsValid() {
		return "", 0, 0, 0, errors.New("invalid DACL ACE SID")
	}
	return trustee.String(), header.AceType, header.AceFlags, uint32(raw.Mask), nil
}
