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

// swapUsed returns the swap in use.
func swapUsed(ctx context.Context) (uint64, error) {
	swap, err := mem.SwapMemoryWithContext(ctx)
	if err != nil {
		return 0, err
	}
	return swap.Used, nil
}
