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
	if err := MakePrivateDirs(home); err != nil {
		return err
	}
	return checkWindowsPath(home, nil, true)
}

// MakePrivateDirs only creates children under an already trusted directory.
// Existing parents are checked in order and keep their original DACLs.
func MakePrivateDirs(path string) error {
	paths, err := windowsPathComponents(path)
	if err != nil {
		return err
	}
	identity, err := stateWindowsIdentity()
	if err != nil {
		return err
	}
	aboveHome, err := windowsHomeAncestors()
	if err != nil {
		return err
	}
	return walkWindowsTrust(paths, identity.agent, func(part string, root bool) (windowsTrustEntry, error) {
		entry, err := inspectWindowsPath(part, root, nil, windowsACLPolicy{agent: identity.agent, allowCreate: aboveHome(part)})
		if !root && errors.Is(err, fs.ErrNotExist) {
			if _, err := createPrivateWindows(part, true, identity); err != nil && !errors.Is(err, fs.ErrExist) {
				return windowsTrustEntry{}, err
			}
			entry, err = inspectWindowsPath(part, false, nil, windowsACLPolicy{agent: identity.agent, private: true})
		}
		if err == nil && !entry.dir && !entry.reparse {
			err = errors.New("not a directory")
		}
		return entry, err
	})
}

func openStateFile(path string) (*os.File, error) {
	if err := SystemTrust().CheckPath(path); err != nil {
		return nil, err
	}
	return openWindowsState(path, windows.GENERIC_READ, windows.OPEN_EXISTING, nil)
}

func checkConfigFile(path string, info os.FileInfo) error {
	return checkWindowsPath(path, info, true)
}

func setStateMode(*os.File) error {
	// Creation supplies the protected DACL before the file is visible.
	return nil
}

func stateOwner(path string, info os.FileInfo) (uint32, error) {
	const noUnixUID = ^uint32(0)
	return noUnixUID, checkWindowsPath(path, info, true)
}

func openStateLock(path string) (*os.File, error) {
	paths, err := windowsPathComponents(path)
	if err != nil {
		return nil, err
	}
	path = paths[len(paths)-1]
	identity, err := stateWindowsIdentity()
	if err != nil {
		return nil, err
	}
	file, err := createPrivateWindows(path, false, identity)
	if errors.Is(err, fs.ErrExist) {
		file, err = openWindowsState(path, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.OPEN_EXISTING, nil)
	}
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s: expected a regular lock file", path)
	}
	if err == nil {
		err = checkWindowsPath(path, info, true)
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func openWindowsState(path string, access, disposition uint32, sa *windows.SecurityAttributes) (*os.File, error) {
	pathPtr, err := windows.UTF16PtrFromString(`\\?\` + filepath.FromSlash(path))
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(pathPtr, access, windowsShareAll, sa, disposition,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	var attrs windows.ByHandleFileInformation
	err = windows.GetFileInformationByHandle(handle, &attrs)
	if err == nil && attrs.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		err = errors.New("reparse points are forbidden in agent state paths")
	}
	if err != nil {
		windows.CloseHandle(handle)
		return nil, &os.PathError{Op: "inspect", Path: path, Err: err}
	}
	return os.NewFile(uintptr(handle), path), nil
}

func lockStateFile(file *os.File, _ bool) error {
	return platform.Lock(file, false, true)
}

func privateWindowsAttributes(identity windowsStateIdentity) (*windows.SecurityAttributes, error) {
	dacl := "D:P(A;;FA;;;SY)(A;;FA;;;BA)"
	if identity.agent != windowsSystemSID && identity.agent != windowsAdministratorsSID {
		dacl += "(A;;FA;;;" + identity.agent + ")"
	}
	sd, err := windows.SecurityDescriptorFromString("O:" + identity.owner + dacl)
	if err != nil {
		return nil, err
	}
	return &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
	}, nil
}

// createPrivateWindows uses an explicit protected DACL in the creation
// call, so even an empty new file never exists with inherited access.
func createPrivateWindows(path string, dir bool, identity windowsStateIdentity) (*os.File, error) {
	sa, err := privateWindowsAttributes(identity)
	if err != nil {
		return nil, err
	}
	if !dir {
		return openWindowsState(path, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.CREATE_NEW, sa)
	}
	pathPtr, err := windows.UTF16PtrFromString(`\\?\` + path)
	if err != nil {
		return nil, err
	}
	if err := windows.CreateDirectory(pathPtr, sa); err != nil {
		return nil, &os.PathError{Op: "mkdir", Path: path, Err: err}
	}
	return nil, nil
}

func createStateTemp(dir, prefix, suffix string) (*os.File, error) {
	if err := SystemTrust().CheckPath(dir); err != nil {
		return nil, err
	}
	identity, err := stateWindowsIdentity()
	if err != nil {
		return nil, err
	}
	for range 10 {
		var random [16]byte
		rand.Read(random[:])
		path := filepath.Join(dir, prefix+hex.EncodeToString(random[:])+suffix)
		file, err := createPrivateWindows(path, false, identity)
		if !errors.Is(err, fs.ErrExist) {
			return file, err
		}
	}
	return nil, errors.New("could not create unique agent state file")
}
