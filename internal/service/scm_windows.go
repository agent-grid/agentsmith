package service

import (
	"errors"
	"fmt"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc/mgr"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"
)

func lockSCMInstaller() (func(), error) {
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;BA)(A;;GA;;;SY)")
	if err != nil {
		return nil, err
	}
	sa := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	name, _ := windows.UTF16PtrFromString(`Global\AgentSmithServiceInstall`)
	handle, err := windows.CreateMutex(&sa, false, name)
	if err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return nil, err
	}
	runtime.LockOSThread()
	result, err := windows.WaitForSingleObject(handle, 10000)
	if err != nil || (result != windows.WAIT_OBJECT_0 && result != windows.WAIT_ABANDONED) {
		runtime.UnlockOSThread()
		windows.CloseHandle(handle)
		return nil, errors.New("another Agent Smith service operation is in progress")
	}
	return func() {
		windows.ReleaseMutex(handle)
		windows.CloseHandle(handle)
		runtime.UnlockOSThread()
	}, nil
}

func scmMachinePath() (string, error) {
	root, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "agentsmith"), nil
}

func installedSCMBinary() (string, error) {
	expected, err := scmBinaryPath()
	if err != nil {
		return "", err
	}
	binary, err := os.Executable()
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(binary, expected) {
		return "", errors.New("install the verified agentsmith.exe under Program Files before registering the service")
	}
	real, err := filepath.EvalSymlinks(binary)
	if err != nil || !strings.EqualFold(real, binary) {
		return "", errors.New("the installed agent executable must not resolve through a symlink or junction")
	}
	if err := checkSCMBinaryACL(binary); err != nil {
		return "", fmt.Errorf("check installed executable security: %w", err)
	}
	return binary, nil
}

func scmBinaryPath() (string, error) {
	dir, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "agentsmith", "agentsmith.exe"), nil
}

func openSCMService(manager *mgr.Mgr, name string, access uint32) (*mgr.Service, error) {
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	handle, err := windows.OpenService(manager.Handle, p, access)
	if err != nil {
		return nil, err
	}
	return &mgr.Service{Name: name, Handle: handle}, nil
}
