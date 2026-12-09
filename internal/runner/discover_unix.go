//go:build !windows

package runner

import (
	"context"
	"os"
	"syscall"

	"github.com/agent-grid/agentsmith/internal/platform"
)

func ListProcesses(ctx context.Context) ([]Process, error) {
	out, err := readPS(ctx)
	if err != nil {
		return nil, err
	}
	return ParsePS(out), nil
}

// ScanProcesses runs ps once for the whole tick.
func ScanProcesses(ctx context.Context) (Scan, error) {
	out, err := readPS(ctx)
	if err != nil {
		return Scan{}, err
	}
	return ParseScan(out), nil
}

func readPS(ctx context.Context) ([]byte, error) {
	return platform.PSOutput(ctx, "-A", "-ww", "-o", "pid=,ppid=,user=,args=")
}

func openRunnerIdentity(path string) (*os.File, error) {
	return platform.OpenNoFollow(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}

// Only Windows has the observed-runner DACL check.
var observedRunnerACLCheck func(string) []string
