//go:build windows

package runner

import (
	"fmt"

	"github.com/agent-grid/agentsmith/internal/platform"
)

// Stubs until runner supervision on Windows lands: every process check fails
// closed.

func kernelProcess(int) (processIdentity, error) {
	return processIdentity{}, fmt.Errorf("reading a process's identity is %w", platform.ErrNotOnWindows)
}

// cwdIs cannot confirm a process's working directory, so it never matches.
func cwdIs(int, string) bool { return false }
