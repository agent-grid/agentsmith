//go:build windows

package stats

import (
	"context"
	"strings"

	"github.com/shirou/gopsutil/v4/mem"
	"golang.org/x/sys/windows"
)

// loadAvg: Windows has no load average. gopsutil emulates one from the
// processor queue length, starting at 0 when the agent starts, which reads
// as an idle machine; the agent sends null instead (SPEC.md §3.3).
func loadAvg(context.Context) (l1, l5, l15 *float64, err error) {
	return nil, nil, nil, nil
}

// swapStats returns the page file in use (Windows' swap) and its size:
// gopsutil reads the "Paging File(_Total)" counter. A machine without a page
// file has no such counter, so no swap can be in use: 0, rather than failing
// the sample. Its total is then unknown (nil): the counter can be missing for
// other reasons, so a failed read never claims "no swap".
func swapStats(ctx context.Context) (used uint64, total *uint64, err error) {
	swap, err := mem.SwapMemoryWithContext(ctx)
	if err != nil {
		return 0, nil, nil
	}
	return swap.Used, &swap.Total, nil
}

// localDisk: a mapped network drive reports its server's filesystem type, so
// only the drive type tells it apart.
func localDisk(mount string) bool {
	p, err := windows.UTF16PtrFromString(strings.TrimSuffix(mount, `\`) + `\`)
	return err == nil && windows.GetDriveType(p) == windows.DRIVE_FIXED
}
