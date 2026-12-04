//go:build windows

package stats

import (
	"context"
	"fmt"

	"github.com/agent-grid/agentsmith/internal/platform"
)

// fallbackCPU: machine metrics on Windows come in a later change.
func fallbackCPU(context.Context) (float64, error) {
	return 0, fmt.Errorf("CPU sampling is %w", platform.ErrNotOnWindows)
}
