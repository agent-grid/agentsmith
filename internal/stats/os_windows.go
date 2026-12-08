//go:build windows

package stats

import (
	"context"

	"github.com/shirou/gopsutil/v4/mem"
)

// loadAvg: Windows has no load average. gopsutil emulates one from the
// processor queue length, starting at 0 when the agent starts, which reads
// as an idle machine; the agent sends null instead (SPEC.md §3.3).
func loadAvg(context.Context) (l1, l5, l15 *float64, err error) {
	return nil, nil, nil, nil
}

// swapUsed returns the page file in use (Windows' swap): gopsutil reads the
// "Paging File(_Total)" counter. A machine without a page file has no such
// counter, so no swap can be in use: 0, rather than failing the sample.
func swapUsed(ctx context.Context) (uint64, error) {
	swap, err := mem.SwapMemoryWithContext(ctx)
	if err != nil {
		return 0, nil
	}
	return swap.Used, nil
}
