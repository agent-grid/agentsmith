//go:build !windows

package store

import (
	"os"
	"syscall"

	"github.com/agent-grid/agentsmith/internal/platform"
)

func openSnapshotSource(path string) (*os.File, error) {
	return platform.OpenNoFollow(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
