package platform

import (
	"context"
	"os/exec"
	"runtime"
)

// PSOutput runs the Unix process listing command and returns its stdout.
func PSOutput(ctx context.Context, args ...string) ([]byte, error) {
	if runtime.GOOS == "windows" {
		return nil, ErrNotOnWindows
	}
	return exec.CommandContext(ctx, "ps", args...).Output()
}
