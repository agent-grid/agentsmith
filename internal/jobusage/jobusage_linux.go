package jobusage

import "github.com/agent-grid/agentsmith/internal/runner"

// New is the meter of this machine.
func New() *Meter {
	return NewAt("/sys/fs/cgroup", runner.SystemdUnits, runner.ProcessStarted)
}
