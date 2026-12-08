//go:build windows

package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// SystemTrust checks Windows files for the agent's process token user.
func SystemTrust() Trust { return Trust{EUID: -1} }

func (t Trust) CheckPath(path string) error {
	if t.EUID != -1 {
		return errors.New("Unix UID trust policy is unavailable on Windows")
	}
	return checkWindowsPath(path, nil, false)
}

// CheckInfo binds the inspected DACL to the same file the caller opened.
func (t Trust) CheckInfo(path string, info fs.FileInfo) error {
	if t.EUID != -1 {
		return errors.New("Unix UID trust policy is unavailable on Windows")
	}
	if info == nil {
		return fmt.Errorf("%s: opened file information unavailable", path)
	}
	return checkWindowsPath(path, info, false)
}

func checkWindowsPath(path string, expected fs.FileInfo, private bool) error {
	identity, err := stateWindowsIdentity()
	if err != nil {
		return err
	}
	file, err := walkWindowsHandles(path, identity, windowsWalk{expected: expected, private: private})
	if err != nil {
		return err
	}
	return file.Close()
}

type windowsWalk struct {
	expected                   fs.FileInfo
	private, directory, create bool
}

// Only the drive root is opened by an absolute name. Each subsequent
// component is opened against the still-live preceding directory handle.
func walkWindowsHandles(path string, identity windowsStateIdentity, options windowsWalk) (*os.File, error) {
	paths, err := windowsPathComponents(path)
	if err != nil {
		return nil, err
	}
	aboveHome, err := windowsHomeAncestors()
	if err != nil {
		return nil, err
	}
	var parent *os.File
	err = walkWindowsTrust(paths, identity.agent, func(part string, root bool) (windowsTrustEntry, error) {
		final := part == paths[len(paths)-1]
		policy := windowsACLPolicy{agent: identity.agent, ancestor: aboveHome(part), private: final && options.private}
		var child *os.File
		var err error
		if root {
			child, err = openWindowsRoot(part)
		} else {
			access := uint32(windowsMetadataAccess)
			if !final || options.directory {
				access |= windows.FILE_TRAVERSE
			}
			child, err = openRelativeWindows(parent, filepath.Base(part), access, windows.FILE_OPEN, 0, nil)
			if options.create && errors.Is(err, fs.ErrNotExist) {
				child, err = newPrivateWindows(parent, filepath.Base(part), true, access, identity)
				if errors.Is(err, fs.ErrExist) {
					child, err = openRelativeWindows(parent, filepath.Base(part), access, windows.FILE_OPEN, 0, nil)
				} else {
					policy.private = true
				}
			}
		}
		if err != nil {
			return windowsTrustEntry{}, err
		}
		if parent != nil {
			parent.Close()
		}
		parent = child
		var expected fs.FileInfo
		if final {
			expected = options.expected
		}
		entry, err := inspectWindowsHandle(child, root, expected, policy)
		if err == nil && options.directory && !entry.dir && !entry.reparse {
			err = errors.New("not a directory")
		}
		return entry, err
	})
	if err != nil {
		if parent != nil {
			parent.Close()
		}
		return nil, err
	}
	return parent, nil
}

func windowsHomeAncestors() (func(string) bool, error) {
	home, err := Home()
	if err != nil {
		return nil, err
	}
	paths, err := windowsPathComponents(home)
	if err != nil {
		return nil, err
	}
	tree := windowsExceptionTree(paths, os.Getenv("AGENTSMITH_HOME") != "")
	return func(path string) bool { return aboveWindowsHome(path, tree) }, nil
}

// Use ordinary drive-absolute paths. UNC, device and alternate stream
// syntax could select objects outside the ancestry being inspected.
func windowsPathComponents(path string) ([]string, error) {
	normalized := strings.ReplaceAll(path, "/", `\`)
	volume := filepath.VolumeName(normalized)
	if len(volume) != 2 || !filepath.IsAbs(normalized) ||
		!((volume[0] >= 'A' && volume[0] <= 'Z') || (volume[0] >= 'a' && volume[0] <= 'z')) {
		return nil, fmt.Errorf("%s: agent state paths must be absolute local drive paths", path)
	}
	paths := []string{normalized[:3]}
	rest := strings.TrimRight(normalized[3:], `\`)
	if rest == "" {
		return paths, nil
	}
	for _, part := range strings.Split(rest, `\`) {
		if !validWindowsStateName(part) {
			return nil, fmt.Errorf("%s: invalid agent state path component", path)
		}
		paths = append(paths, filepath.Join(paths[len(paths)-1], part))
	}
	return paths, nil
}

func windowsAgentSID() (string, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", fmt.Errorf("read agent token: %w", err)
	}
	if user.User.Sid == nil || !user.User.Sid.IsValid() {
		return "", errors.New("agent token has no valid user SID")
	}
	sid := user.User.Sid.String()
	if sid == "" {
		return "", errors.New("could not read agent SID")
	}
	return sid, nil
}

const (
	windowsShareAll       = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	windowsMetadataAccess = windows.READ_CONTROL | windows.FILE_READ_ATTRIBUTES
)

func openWindowsRoot(path string) (*os.File, error) {
	pathPtr, err := windows.UTF16PtrFromString(`\\?\` + path)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(pathPtr, windowsMetadataAccess|windows.FILE_TRAVERSE, windowsShareAll, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(handle), path), nil
}

func inspectWindowsHandle(file *os.File, root bool, expected fs.FileInfo, policy windowsACLPolicy) (windowsTrustEntry, error) {
	handle := windows.Handle(file.Fd())
	var attrs windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &attrs); err != nil {
		return windowsTrustEntry{}, err
	}
	entry := windowsTrustEntry{
		dir:     attrs.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0,
		reparse: attrs.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0,
	}
	if entry.reparse {
		return entry, nil
	}
	if !entry.dir && attrs.NumberOfLinks != 1 {
		return windowsTrustEntry{}, errors.New("agent state files must have exactly one hard link")
	}
	if root {
		if err := checkWindowsVolumeRoot(handle); err != nil {
			return windowsTrustEntry{}, err
		}
	}
	if expected != nil {
		info, err := file.Stat()
		if err != nil {
			return windowsTrustEntry{}, err
		}
		if !os.SameFile(expected, info) {
			return windowsTrustEntry{}, errors.New("path no longer names the opened file")
		}
	}
	sd, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return windowsTrustEntry{}, err
	}
	policy.ancestor = entry.dir && policy.ancestor
	entry.owner, entry.writeGrant, err = windowsACLWrite(sd, policy)
	return entry, err
}

func checkWindowsVolumeRoot(handle windows.Handle) error {
	// VOLUME_NAME_GUID with FILE_NAME_NORMALIZED. A remote share has no
	// local volume GUID. SUBST pointing below a root leaves a path suffix.
	const volumeNameGUID = 1
	var buf [80]uint16
	n, err := windows.GetFinalPathNameByHandle(handle, &buf[0], uint32(len(buf)), volumeNameGUID)
	if err != nil {
		return err
	}
	const prefix = `\\?\Volume{`
	if n != uint32(len(prefix)+36+2) {
		return errors.New("drive does not resolve to a local volume root")
	}
	name := windows.UTF16ToString(buf[:n])
	if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, `}\`) {
		return errors.New("drive does not resolve to a local volume root")
	}
	var flags uint32
	if err := windows.GetVolumeInformationByHandle(handle, nil, 0, nil, nil, &flags, nil, 0); err != nil {
		return err
	}
	if flags&windows.FILE_PERSISTENT_ACLS == 0 {
		return errors.New("volume does not support persistent ACLs")
	}
	return nil
}

type windowsACLPolicy struct {
	agent             string
	private, ancestor bool
}

func windowsACLWrite(sd *windows.SECURITY_DESCRIPTOR, policy windowsACLPolicy) (owner, grant string, err error) {
	if sd == nil || !sd.IsValid() {
		return "", "", errors.New("invalid security descriptor")
	}
	sid, _, err := sd.Owner()
	if err != nil {
		return "", "", err
	}
	if sid == nil || !sid.IsValid() {
		return "", "", errors.New("missing or invalid owner SID")
	}
	owner = sid.String()
	if owner == "" {
		return "", "", errors.New("could not read owner SID")
	}
	acl, _, err := sd.DACL()
	if err != nil {
		return "", "", err
	}
	if acl == nil {
		return "", "", errors.New("null DACL grants everyone full access")
	}
	if policy.private {
		if !windowsPrivateSID(owner, policy.agent) {
			return "", "", errors.New("private state must be owned by the agent, SYSTEM or Administrators")
		}
		control, _, err := sd.Control()
		if err != nil {
			return "", "", err
		}
		if control&windows.SE_DACL_PROTECTED == 0 {
			return "", "", errors.New("private state DACL must be protected from inheritance")
		}
	}
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		ace, err := readWindowsACE(acl, i)
		if err != nil {
			return "", "", err
		}
		if policy.private && (ace.flags&windows.INHERITED_ACE != 0 || !windowsPrivateSID(ace.sid, policy.agent)) {
			return "", "", errors.New("private state DACL must contain only explicit entries for the agent, SYSTEM and Administrators")
		}
		grant, err := ace.foreignWrite(policy.agent, policy.ancestor)
		if err != nil || grant != "" {
			return owner, grant, err
		}
	}
	return owner, "", nil
}

func windowsPrivateSID(sid, agent string) bool {
	return sid == agent || sid == windowsSystemSID || sid == windowsAdministratorsSID
}

func readWindowsACE(acl *windows.ACL, index uint32) (windowsACE, error) {
	var raw *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(acl, index, &raw); err != nil {
		return windowsACE{}, err
	}
	if raw == nil {
		return windowsACE{}, errors.New("missing DACL ACE")
	}
	header := raw.Header
	if header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE && header.AceType != windows.ACCESS_DENIED_ACE_TYPE {
		return windowsACE{}, fmt.Errorf("unsupported DACL ACE type %d", header.AceType)
	}
	// A basic allow/deny ACE stores its SID immediately after the access
	// mask. Check the SID header and its subauthority count before reading.
	const sidOffset = int(unsafe.Offsetof(windows.ACCESS_ALLOWED_ACE{}.SidStart))
	const sidHeaderSize = 8
	size := int(header.AceSize)
	if size < sidOffset+sidHeaderSize {
		return windowsACE{}, errors.New("truncated DACL ACE SID")
	}
	data := unsafe.Slice((*byte)(unsafe.Pointer(raw)), size)
	// Basic ACEs have no trailing payload. Refuse extra bytes as well as truncation.
	if size != sidOffset+sidHeaderSize+4*int(data[sidOffset+1]) {
		return windowsACE{}, errors.New("invalid DACL ACE SID length")
	}
	sid := (*windows.SID)(unsafe.Pointer(&raw.SidStart))
	if !sid.IsValid() {
		return windowsACE{}, errors.New("invalid DACL ACE SID")
	}
	return windowsACE{sid.String(), header.AceType, header.AceFlags, uint32(raw.Mask)}, nil
}
