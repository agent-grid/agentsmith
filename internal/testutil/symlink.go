package testutil

import (
	"errors"
	"os"
	"runtime"
	"syscall"
	"testing"
)

// Symlink creates a fixture link. Windows may require Developer Mode or a
// privilege held by the test account to create one.
func Symlink(t testing.TB, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		const privilegeNotHeld = syscall.Errno(1314)
		if runtime.GOOS == "windows" && errors.Is(err, privilegeNotHeld) {
			t.Skip("creating a symlink requires a Windows privilege or Developer Mode")
		}
		t.Fatal(err)
	}
}
