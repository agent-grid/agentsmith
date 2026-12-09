package cliutil

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/agent-grid/agentsmith/internal/platform"
	"golang.org/x/sys/windows"
)

// windowsSecretFix is the icacls line a refused secret file gets (SPEC.md
// §3.6, Secret files). It never names the path, which may be a secret.
const windowsSecretFix = `; run icacls <file> /inheritance:r /grant:r "%USERNAME%:F" "SYSTEM:F" "Administrators:F" and retry`

func secretFileRefusal(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return Usagef("cannot read the secret file: %v", err)
	}
	return Usagef("cannot read the secret file: %v%s", err, windowsSecretFix)
}

func openSecretFile(path string) (*os.File, error) {
	handle, err := platform.OpenWindowsPrivateObject(path, false)
	if err != nil {
		return nil, secretFileRefusal(err)
	}
	return os.NewFile(uintptr(handle), path), nil
}

// ReadWindowsSecretFileHandle reads a private token from a file opened
// relative to a verified directory. The caller retains the handle.
func ReadWindowsSecretFileHandle(f *os.File, limit int64) (string, error) {
	if err := platform.CheckWindowsPrivateFile(windows.Handle(f.Fd())); err != nil {
		return "", secretFileRefusal(err)
	}
	return readSecretContents(f, limit)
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
