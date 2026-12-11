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
	return windowsPrivateSecurity(owner, account, "")
}

// WindowsPrivateDirSecurity is WindowsPrivateSecurity for a directory whose
// children inherit the same entries. A file created there without a
// descriptor of its own would otherwise take its creator's default DACL,
// which for a service account leaves Administrators out (#365).
func WindowsPrivateDirSecurity(owner, account string) (*windows.SECURITY_DESCRIPTOR, error) {
	return windowsPrivateSecurity(owner, account, "OICI")
}

func windowsPrivateSecurity(owner, account, inherit string) (*windows.SECURITY_DESCRIPTOR, error) {
	dacl := "D:P(A;" + inherit + ";FA;;;SY)(A;" + inherit + ";FA;;;BA)"
	if account != windowsSystemSID && account != windowsAdminsSID {
		dacl += "(A;" + inherit + ";FA;;;" + account + ")"
	}
	return windows.SecurityDescriptorFromString("O:" + owner + dacl)
}

// CreateWindowsPrivateFile opens a new file with its DACL set at creation.
// The file is created relative to a parent reached by openWindowsLocal.
func CreateWindowsPrivateFile(path string, access uint32) (windows.Handle, error) {
	user, err := windowsProcessUser()
	if err != nil {
		return windows.InvalidHandle, err
	}
	sd, err := WindowsPrivateSecurity(user, user)
	if err != nil {
		return windows.InvalidHandle, err
	}
	handle, err := openWindowsLocal(path, access|windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES, 0,
		windows.FILE_CREATE, windows.FILE_NON_DIRECTORY_FILE, sd)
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
	user, err := windowsProcessUser()
	if err != nil {
		return err
	}
	sd, err := WindowsPrivateSecurity(user, user)
	if err != nil {
		return err
	}
	handle, err := openWindowsLocal(path, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		windows.FILE_CREATE, windows.FILE_DIRECTORY_FILE, sd)
	if err != nil {
		return err
	}
	return windows.CloseHandle(handle)
}

// OpenWindowsPrivateObject verifies the owner, access and object type on
// the returned handle, which the caller must close. The process user is
// also the agent account when invoked in the agent service.
func OpenWindowsPrivateObject(path string, directory bool) (windows.Handle, error) {
	user, err := windowsProcessUser()
	if err != nil {
		return windows.InvalidHandle, err
	}
	access := uint32(windows.GENERIC_READ)
	options := uint32(windows.FILE_NON_DIRECTORY_FILE)
	if directory {
		access = windows.READ_CONTROL | windows.FILE_READ_ATTRIBUTES
		options = windows.FILE_DIRECTORY_FILE
	}
	handle, err := openWindowsLocal(path, access, windows.FILE_SHARE_READ, windows.FILE_OPEN, options, nil)
	if err != nil {
		return windows.InvalidHandle, err
	}
	if err := checkWindowsPrivateObject(handle, user, directory); err != nil {
		windows.CloseHandle(handle)
		return windows.InvalidHandle, err
	}
	return handle, nil
}

// windowsLocalPath splits an absolute path on a local fixed drive into its
// drive root and the names below it. Device paths, UNC shares, mapped
// network drives, removable media and alternate data streams are refused.
func windowsLocalPath(path string) (root string, names []string, err error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", nil, errors.New("cannot resolve the file path")
	}
	volume := filepath.VolumeName(abs)
	if len(volume) != 2 || volume[1] != ':' || !filepath.IsAbs(abs) || strings.Contains(abs[2:], ":") {
		return "", nil, errors.New("expected a local drive path without an alternate stream")
	}
	root = volume + `\`
	rootName, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return "", nil, err
	}
	if windows.GetDriveType(rootName) != windows.DRIVE_FIXED {
		return "", nil, errors.New("expected a path on a local fixed drive")
	}
	names = strings.FieldsFunc(abs[len(volume):], func(r rune) bool { return r == '\\' || r == '/' })
	if len(names) == 0 {
		return "", nil, errors.New("expected a path below the drive root")
	}
	for _, name := range names {
		if name == "." || name == ".." || strings.ContainsAny(name, `*?"<>|`) ||
			strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") {
			return "", nil, errors.New("invalid name in the file path")
		}
	}
	return root, names, nil
}

// openWindowsLocal walks from the root of a local fixed drive, opening each
// directory relative to the handle of its parent and refusing reparse
// points (symbolic links, junctions, mount points) at every step, so no
// parent can redirect the open or creation to another tree or volume. The
// last name is opened with the caller's access, share, disposition, create
// options and security descriptor, without following a reparse point; the
// caller checks the object it gets.
func openWindowsLocal(path string, access, share, disposition, options uint32, sd *windows.SECURITY_DESCRIPTOR) (windows.Handle, error) {
	root, names, err := windowsLocalPath(path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	rootName, err := windows.UTF16PtrFromString(`\\?\` + root)
	if err != nil {
		return windows.InvalidHandle, err
	}
	const shareAll = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	current, err := windows.CreateFile(rootName, windows.FILE_TRAVERSE|windows.FILE_READ_ATTRIBUTES, shareAll, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return windows.InvalidHandle, err
	}
	for i, name := range names {
		var next windows.Handle
		if i == len(names)-1 {
			next, err = openWindowsRelative(current, name, access, share, disposition, options, sd)
		} else {
			next, err = openWindowsRelative(current, name, windows.FILE_TRAVERSE|windows.FILE_READ_ATTRIBUTES, shareAll,
				windows.FILE_OPEN, windows.FILE_DIRECTORY_FILE, nil)
			if err == nil {
				if _, err = windowsDiskObject(next, true); err != nil {
					windows.CloseHandle(next)
				}
			}
		}
		windows.CloseHandle(current)
		if err != nil {
			return windows.InvalidHandle, err
		}
		current = next
	}
	return current, nil
}

// openWindowsRelative opens or creates one name in the directory parent
// without following a reparse point. The handle does synchronous I/O, so it
// can back an *os.File.
func openWindowsRelative(parent windows.Handle, name string, access, share, disposition, options uint32, sd *windows.SECURITY_DESCRIPTOR) (windows.Handle, error) {
	ntName, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return windows.InvalidHandle, err
	}
	attrs := windows.OBJECT_ATTRIBUTES{
		Length:             uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})),
		RootDirectory:      parent,
		ObjectName:         ntName,
		Attributes:         windows.OBJ_CASE_INSENSITIVE,
		SecurityDescriptor: sd,
	}
	var handle windows.Handle
	var status windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(&handle, access|windows.SYNCHRONIZE, &attrs, &status, nil, 0, share, disposition,
		options|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	if err != nil {
		if nt, ok := err.(windows.NTStatus); ok {
			return windows.InvalidHandle, nt.Errno()
		}
		return windows.InvalidHandle, err
	}
	return handle, nil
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
