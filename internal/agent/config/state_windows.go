//go:build windows

package config

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"github.com/agent-grid/agentsmith/internal/platform"
	"golang.org/x/sys/windows"
)

func Home() (string, error) {
	if path := os.Getenv("AGENTSMITH_HOME"); path != "" {
		return filepath.Abs(path)
	}
	data, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, windows.KF_FLAG_DONT_VERIFY)
	if err != nil {
		return "", fmt.Errorf("locate ProgramData: %w", err)
	}
	return filepath.Join(data, "agentsmith", "agent"), nil
}

func EnsureHome(home string) error {
	dir, err := openStateDir(home, true)
	if err != nil {
		return err
	}
	return dir.file.Close()
}

// MakePrivateDirs creates directories one component at a time through verified handles.
func MakePrivateDirs(path string) error {
	identity, err := directWindowsStateIdentity()
	if err != nil {
		return err
	}
	dir, err := walkWindowsHandles(path, identity, windowsWalk{directory: true, create: true})
	if err != nil {
		return err
	}
	return dir.Close()
}

type stateDir struct {
	file     *os.File
	identity windowsStateIdentity
}

func directWindowsStateIdentity() (windowsStateIdentity, error) {
	user, err := windowsAgentSID()
	if err != nil {
		return windowsStateIdentity{}, err
	}
	elevated, err := windowsElevated(user)
	if err != nil {
		return windowsStateIdentity{}, err
	}
	if elevated {
		return windowsStateIdentity{}, errors.New("elevated access to agent state requires the agent service")
	}
	return windowsStateIdentity{agent: user, owner: user}, nil
}

func openStateDir(path string, create bool) (*stateDir, error) {
	identity, err := directWindowsStateIdentity()
	if err != nil {
		return nil, err
	}
	file, err := walkWindowsHandles(path, identity, windowsWalk{directory: true, private: create, create: create})
	if err != nil {
		return nil, err
	}
	return &stateDir{file: file, identity: identity}, nil
}

func (dir *stateDir) Close() { dir.file.Close() }

func (dir *stateDir) openFile(name string) (*os.File, error) {
	file, err := openRelativeWindows(dir.file, name, windows.GENERIC_READ, windows.FILE_OPEN, windows.FILE_NON_DIRECTORY_FILE, nil)
	return dir.checkFile(file, err)
}

func (dir *stateDir) openLock(name string) (*os.File, error) {
	const access = windows.GENERIC_READ | windows.GENERIC_WRITE
	file, err := newPrivateWindows(dir.file, name, false, access, dir.identity)
	if errors.Is(err, fs.ErrExist) {
		file, err = openRelativeWindows(dir.file, name, access, windows.FILE_OPEN, windows.FILE_NON_DIRECTORY_FILE, nil)
	}
	return dir.checkFile(file, err)
}

func (dir *stateDir) checkFile(file *os.File, err error) (*os.File, error) {
	if err != nil {
		return nil, err
	}
	if err := dir.checkOpenFile(file); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func (dir *stateDir) checkOpenFile(file *os.File) error {
	entry, err := inspectWindowsHandle(file, false, nil, windowsACLPolicy{agent: dir.identity.agent, private: true})
	if err == nil && (entry.reparse || entry.dir || entry.writeGrant != "") {
		err = errors.New("expected a trusted regular agent state file")
	}
	if err != nil {
		return &os.PathError{Op: "inspect", Path: file.Name(), Err: err}
	}
	return nil
}

// The Windows open checks security and link count directly on the data handle.
func checkConfigFile(string, os.FileInfo) error { return nil }

func stateOwner(string, os.FileInfo) (uint32, error) {
	const noUnixUID = ^uint32(0)
	return noUnixUID, nil
}

func lockStateFile(file *os.File, nonblocking bool) error {
	return platform.Lock(file, false, nonblocking)
}

func openRelativeWindows(parent *os.File, name string, access, disposition, options uint32, sd *windows.SECURITY_DESCRIPTOR) (*os.File, error) {
	if !validWindowsStateName(name) {
		return nil, fmt.Errorf("invalid Windows state basename %q", name)
	}
	objectName, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return nil, err
	}
	oa := windows.OBJECT_ATTRIBUTES{
		Length:             uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})),
		RootDirectory:      windows.Handle(parent.Fd()),
		ObjectName:         objectName,
		Attributes:         windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE,
		SecurityDescriptor: sd,
	}
	// A new directory uses an exclusive single-component create. An
	// existing component is opened with reparse processing suppressed.
	if options&windows.FILE_DIRECTORY_FILE == 0 {
		options |= windows.FILE_OPEN_REPARSE_POINT
	}
	var handle windows.Handle
	var iosb windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(&handle, access|windows.SYNCHRONIZE, &oa, &iosb, nil, 0, windowsShareAll,
		disposition, options|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	path := filepath.Join(parent.Name(), name)
	if err != nil {
		return nil, &os.PathError{Op: "open relative", Path: path, Err: windowsFileError(err)}
	}
	return os.NewFile(uintptr(handle), path), nil
}

func windowsFileError(err error) error {
	var status windows.NTStatus
	if errors.As(err, &status) {
		return status.Errno()
	}
	return err
}

// newPrivateWindows creates name with the agent home's protected DACL: the
// agent, SYSTEM and Administrators. A directory's entries are inheritable, so
// whatever is created in it later has them too.
func newPrivateWindows(parent *os.File, name string, directory bool, access uint32, identity windowsStateIdentity) (*os.File, error) {
	security, options := platform.WindowsPrivateSecurity, uint32(windows.FILE_NON_DIRECTORY_FILE)
	if directory {
		security, options = platform.WindowsPrivateDirSecurity, windows.FILE_DIRECTORY_FILE
	}
	sd, err := security(identity.owner, identity.agent)
	if err != nil {
		return nil, err
	}
	return openRelativeWindows(parent, name, access, windows.FILE_CREATE, options, sd)
}

// OpenPrivateAppend opens path for appending. A new file gets the agent
// home's protected DACL at creation, whatever its directory's entries are; an
// existing one keeps its own. The directory is reached through verified
// handles and the file is never opened through a reparse point.
func OpenPrivateAppend(path string) (*os.File, error) {
	identity, err := directWindowsStateIdentity()
	if err != nil {
		return nil, err
	}
	dir, err := walkWindowsHandles(filepath.Dir(path), identity, windowsWalk{directory: true})
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return openPrivateAppendIn(dir, filepath.Base(path), identity)
}

func openPrivateAppendIn(dir *os.File, name string, identity windowsStateIdentity) (*os.File, error) {
	// Append access alone: every write lands at the end of the file.
	const access = windows.FILE_APPEND_DATA | windowsMetadataAccess
	file, err := newPrivateWindows(dir, name, false, access, identity)
	if errors.Is(err, fs.ErrExist) {
		file, err = openRelativeWindows(dir, name, access, windows.FILE_OPEN, windows.FILE_NON_DIRECTORY_FILE, nil)
	}
	if err != nil {
		return nil, err
	}
	entry, err := inspectWindowsHandle(file, false, nil, windowsACLPolicy{agent: identity.agent})
	if err == nil && (entry.reparse || entry.dir || entry.writeGrant != "" || !windowsTrustedSID(entry.owner, identity.agent)) {
		err = errors.New("expected a regular file that only the agent, SYSTEM and Administrators own and can write")
	}
	if err != nil {
		file.Close()
		return nil, &os.PathError{Op: "open", Path: filepath.Join(dir.Name(), name), Err: err}
	}
	return file, nil
}

func (dir *stateDir) replace(name, pattern string, write func(*os.File) error) error {
	target, err := dir.openFile(name)
	if err == nil {
		target.Close()
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	for range 10 {
		var random [16]byte
		rand.Read(random[:])
		temp := strings.Replace(pattern, "*", hex.EncodeToString(random[:]), 1)
		file, err := newPrivateWindows(dir.file, temp, false, windows.GENERIC_WRITE|windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES|windows.DELETE, dir.identity)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return err
		}
		return dir.finishReplacement(file, name, write)
	}
	return errors.New("could not create unique agent state file")
}

func (dir *stateDir) finishReplacement(file *os.File, name string, write func(*os.File) error) (err error) {
	committed := false
	defer func() {
		if !committed {
			// The staging name may have changed. Delete the actual file
			// object we created instead of resolving that name again.
			var iosb windows.IO_STATUS_BLOCK
			deleteFile := byte(1)
			cleanup := windows.NtSetInformationFile(windows.Handle(file.Fd()), &iosb, &deleteFile, 1, windows.FileDispositionInformation)
			err = errors.Join(err, windowsFileError(cleanup))
		}
		err = errors.Join(err, file.Close())
	}()
	if err := dir.checkOpenFile(file); err != nil {
		return err
	}
	if err := write(file); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := dir.checkOpenFile(file); err != nil {
		return err
	}
	target, err := dir.openFile(name)
	if err == nil {
		defer target.Close()
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := renameWindowsState(file, dir.file, name, target != nil); err != nil {
		return err
	}
	committed = true
	return nil
}

func renameWindowsState(file, parent *os.File, name string, replace bool) error {
	if !validWindowsStateName(name) {
		return fmt.Errorf("invalid Windows state basename %q", name)
	}
	utf16, err := windows.UTF16FromString(name)
	if err != nil {
		return err
	}
	// FILE_RENAME_INFORMATION for FileRenameInformationEx uses a
	// ULONG flags field and a variable-length, unterminated UTF-16 name.
	type renameInfo struct {
		flags  uint32
		root   windows.Handle
		length uint32
		name   [1]uint16
	}
	var layout renameInfo
	offset := int(unsafe.Offsetof(layout.name))
	nameUnits := len(utf16) - 1
	size := offset + 2*nameUnits
	buf := make([]byte, max(size, int(unsafe.Sizeof(layout))))
	info := (*renameInfo)(unsafe.Pointer(&buf[0]))
	if replace {
		info.flags = windows.FILE_RENAME_REPLACE_IF_EXISTS | windows.FILE_RENAME_POSIX_SEMANTICS
	}
	info.root = windows.Handle(parent.Fd())
	info.length = uint32(2 * nameUnits)
	copy(unsafe.Slice((*uint16)(unsafe.Pointer(&buf[offset])), nameUnits), utf16[:nameUnits])
	var iosb windows.IO_STATUS_BLOCK
	const fileRenameInformationEx = 65
	err = windows.NtSetInformationFile(windows.Handle(file.Fd()), &iosb, &buf[0], uint32(size), fileRenameInformationEx)
	if err != nil {
		return &os.PathError{Op: "replace relative", Path: filepath.Join(parent.Name(), name), Err: windowsFileError(err)}
	}
	return nil
}
