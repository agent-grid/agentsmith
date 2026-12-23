//go:build !windows

package stats

import (
	"context"

	"github.com/shirou/gopsutil/v4/load"
	"github.com/shirou/gopsutil/v4/mem"
)

// loadAvg returns the 1, 5 and 15-minute load averages.
func loadAvg(ctx context.Context) (l1, l5, l15 *float64, err error) {
	avg, err := load.AvgWithContext(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	return &avg.Load1, &avg.Load5, &avg.Load15, nil
}

// swapStats returns the swap in use and the swap configured (0 without any).
func swapStats(ctx context.Context) (used uint64, total *uint64, err error) {
	swap, err := mem.SwapMemoryWithContext(ctx)
	if err != nil {
		return 0, nil, err
	}
	return swap.Used, &swap.Total, nil
}

// localDisk: the filesystem type already tells a local disk from a network
// share here.
func localDisk(string) bool { return true }
