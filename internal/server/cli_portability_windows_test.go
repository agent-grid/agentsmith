package server

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/platform"
)

func TestWindowsServerRefusesBeforeSideEffects(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"init"},
		{"run"},
		{"--debug"},
		{"passwd"},
		{"token", "create"},
		{"api-token", "list"},
		{"github", "set-token"},
		{"github", "clear-token", "--poll"},
		{"watch", "list"},
		{"doctor"},
		{"drain", "build-1", "--until", "undrain"},
		{"undrain", "build-1"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "absent")
			t.Setenv("AGENTSMITH_HOME", home)
			if err := newTestCLI("").main(args); !errors.Is(err, platform.ErrNotOnWindows) {
				t.Error("server command did not return the unsupported-platform error")
			}
			if _, err := os.Stat(home); !errors.Is(err, fs.ErrNotExist) {
				t.Error("server command accessed a new data directory")
			}
		})
	}
}
