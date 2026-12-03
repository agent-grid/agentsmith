package testutil

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/agent-grid/agentsmith/internal/platform"
	"golang.org/x/sys/windows"
)

// Isolate even a SYSTEM test process without querying the installed
// service. The Windows state APIs still apply their normal trust rules.
func isolatedHome(_ func(string) error) (string, error) {
	var nonce [16]byte
	rand.Read(nonce[:])
	name := "agentsmith-test-home-" + hex.EncodeToString(nonce[:])
	for _, base := range append(userDirs(), os.TempDir()) {
		home := filepath.Join(base, name)
		if err := platform.CreateWindowsPrivateDir(home); err != nil {
			continue
		}
		handle, err := platform.OpenWindowsPrivateObject(home, true)
		if err != nil {
			_ = os.Remove(home)
			continue
		}
		windows.CloseHandle(handle)
		return home, nil
	}
	return "", errors.New("cannot create an isolated Windows test home with a private DACL")
}

func isolatedHomeEnv(home string, env map[string]string) map[string]string {
	env["USERPROFILE"] = home
	env["TEMP"] = home
	env["TMP"] = home
	// GetTempPath2 uses SystemTemp for the SYSTEM account.
	env["SystemTemp"] = home
	return env
}

// RequireDirectAgentState scopes the account requirement to tests that
// actually use the service account's state APIs.
func RequireDirectAgentState(t testing.TB, check func(string) error) {
	t.Helper()
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	if token.IsElevated() || user.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		t.Skip("direct Windows agent-state I/O requires the non-admin agent account")
	}
	if errors.Is(check(os.TempDir()), platform.ErrNotOnWindows) {
		t.Skip("Windows agent-state trust implementation is unavailable in this build")
	}
}
