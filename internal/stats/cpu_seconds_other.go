//go:build !linux

package stats

import (
	"errors"

	"github.com/shirou/gopsutil/v4/cpu"
)

// newCPUReader reads every core through gopsutil, without cgo:
// host_processor_info on macOS, NtQuerySystemInformation on Windows. Neither
// counts iowait or steal. Windows' interrupt time (Irq) is already in System.
func newCPUReader() func(*cpuReading) error {
	return func(r *cpuReading) error {
		times, err := cpu.Times(true)
		if err != nil {
			return err
		}
		if len(times) == 0 {
			return errors.New("no CPU counters")
		}
		r.total, r.cores, r.waits, r.runnable = cpuTicks{}, r.cores[:0], false, -1
		for _, t := range times {
			c := cpuTicks{user: t.User + t.Nice, system: t.System, idle: t.Idle}
			r.total.add(c)
			r.cores = append(r.cores, c)
		}
		return nil
	}
}
