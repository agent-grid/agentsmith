package cliutil

import (
	"errors"
	"fmt"
	"os"

	"github.com/agent-grid/agentsmith/internal/platform"
	"golang.org/x/sys/windows"
)

func openSecretFile(path string) (*os.File, error) {
	handle, err := platform.OpenWindowsPrivateObject(path, false)
	if err != nil {
		return nil, Usagef("cannot read the secret file: %v", err)
	}
	return os.NewFile(uintptr(handle), path), nil
}

func createSecretFile(path string) (*os.File, error) {
	handle, err := platform.CreateWindowsPrivateFile(path, windows.GENERIC_WRITE|windows.DELETE)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(handle), path), nil
}

func removeIncompleteSecret(f *os.File) {
	var iosb windows.IO_STATUS_BLOCK
	deleteFile := byte(1)
	_ = windows.NtSetInformationFile(windows.Handle(f.Fd()), &iosb, &deleteFile, 1, windows.FileDispositionInformation)
	f.Close()
}

// EnsureSecretDirectory creates or verifies the private directory for saved
// credentials. Its parent must already exist.
func EnsureSecretDirectory(path string) error {
	if err := platform.CreateWindowsPrivateDir(path); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("cannot create the config directory: %v", err)
	}
	handle, err := platform.OpenWindowsPrivateObject(path, true)
	if err != nil {
		return Usagef("cannot use the config directory: %v", err)
	}
	return windows.CloseHandle(handle)
}
