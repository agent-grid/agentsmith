package server

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/cliutil"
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
		{"burst", "set-credential", "azure"},
		{"burst", "clear-credential", "azure"},
		{"watch", "list"},
		{"doctor"},
		{"drain", "build-1", "--until", "undrain"},
		{"undrain", "build-1"},
		{"help"},
		{"unknown"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "absent")
			t.Setenv("AGENTSMITH_HOME", home)
			err := newTestCLI("").main(args)
			if !errors.Is(err, platform.ErrNotOnWindows) {
				t.Error("server command did not return the unsupported-platform error")
			}
			if got := cliutil.Code(err); got != cliutil.Usage {
				t.Errorf("server command exit code = %d, want %d", got, cliutil.Usage)
			}
			if _, err := os.Stat(home); !errors.Is(err, fs.ErrNotExist) {
				t.Error("server command accessed a new data directory")
			}
		})
	}
}
