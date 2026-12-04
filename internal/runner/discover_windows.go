//go:build windows

package runner

import (
	"fmt"

	"github.com/agent-grid/agentsmith/internal/platform"
)

// Stubs until runner discovery on Windows lands.

func bootID() (string, error) {
	return "", fmt.Errorf("reading the boot id is %w", platform.ErrNotOnWindows)
}

// ProcHidden: as on Linux when /proc's options cannot be read, the process
// list counts as hidden.
var ProcHidden = func() (bool, error) {
	return true, fmt.Errorf("reading process visibility is %w", platform.ErrNotOnWindows)
}
