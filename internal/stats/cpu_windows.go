//go:build windows

package stats

import (
	"context"
	"errors"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
)

// fallbackCPU measures CPU over a short interval when the system-wide
// counters (GetSystemTimes) failed or did not advance between ticks.
func fallbackCPU(ctx context.Context) (float64, error) {
	pct, err := cpu.PercentWithContext(ctx, 250*time.Millisecond, false)
	if err != nil {
		return 0, err
	}
	if len(pct) == 0 {
		return 0, errors.New("no CPU percentage")
	}
	return min(100, max(0, pct[0])), nil
}
