//go:build !linux

package jobusage

// New is nil: only Linux gives each runner its own cgroup, so agents on other
// systems send no job usage.
func New() *Meter { return nil }
