package cloud

import (
	"path/filepath"

	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/platform"
	"golang.org/x/sys/windows"
)

// Relative and absolute destinations use the same local fixed-drive checks.
// Ancestors may be readable but must protect existing children from replacement.
// The report directory may inherit its DACL, but only the user, SYSTEM and
// Administrators may own it or receive access (including inherit-only grants).
// Hold it open without delete sharing through exclusive file creation.
func writeHistory(path, page string) bool {
	if !trustedParent(path) {
		return false
	}
	dir, err := platform.OpenWindowsPrivateObject(filepath.Dir(path), true)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(dir)

	// FILE_CREATE sets a protected DACL at creation. The writer verifies
	// the handle before writing and discards incomplete writes by handle.
	return cliutil.WriteSecretFile(path, page) == nil
}
