package stats

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/mem"
)

// Sampler measures CPU over the interval since its previous reading.
type Sampler struct {
	home     string
	previous cpu.TimesStat
	pending  chan []api.DiskMount // a disk read still running (disks.go)
	seconds  *cpuMeter
	pressure *pressureMeter
}

// New also starts the CPU readings of each second; they end with ctx.
func New(ctx context.Context, home string) *Sampler {
	previous, _ := cpuTimes(ctx)
	s := &Sampler{home: home, previous: previous, seconds: &cpuMeter{read: newCPUReader()},
		pressure: newPressureMeter(readPressure, time.Now())}
	go s.seconds.run(ctx)
	return s
}

func (s *Sampler) Sample(ctx context.Context, now time.Time) (api.Sample, api.Host, error) {
	facts := hostFacts(ctx)
	var err error
	sample := api.Sample{T: now.UTC()}

	sample.CPUPct, err = s.cpuPercent(ctx)
	if err != nil {
		return sample, facts, fmt.Errorf("sample CPU: %w", err)
	}
	sample.Load1, sample.Load5, sample.Load15, err = loadAvg(ctx)
	if err != nil {
		return sample, facts, fmt.Errorf("sample load: %w", err)
	}
	memory, err := mem.VirtualMemoryWithContext(ctx)
	if err != nil {
		return sample, facts, fmt.Errorf("sample memory: %w", err)
	}
	facts.MemTotal, sample.MemUsed = memory.Total, memory.Used
	sample.SwapUsed, facts.SwapTotal, err = swapStats(ctx)
	if err != nil {
		return sample, facts, fmt.Errorf("sample swap: %w", err)
	}
	volume, err := disk.UsageWithContext(ctx, s.home)
	if err != nil {
		return sample, facts, fmt.Errorf("sample disk: %w", err)
	}
	sample.DiskTotal, sample.DiskUsed = volume.Total, volume.Used
	sample.Disks = s.disks(ctx, readDisks)
	sample.CPU = s.seconds.take()
	sample.Pressure = s.pressure.take(time.Now())
	return sample, facts, nil
}

func Host(ctx context.Context) api.Host {
	facts := hostFacts(ctx)
	if memory, err := mem.VirtualMemoryWithContext(ctx); err == nil {
		facts.MemTotal = memory.Total
	}
	if _, total, err := swapStats(ctx); err == nil {
		facts.SwapTotal = total
	}
	return facts
}

func hostFacts(ctx context.Context) api.Host {
	name, _ := os.Hostname()
	facts := api.Host{
		Hostname: name, OS: runtime.GOOS, Arch: runtime.GOARCH,
		Cores: runtime.NumCPU(), AgentVersion: api.Version,
		RunsAsRoot: os.Geteuid() == 0,
	}
	if cores, err := cpu.CountsWithContext(ctx, true); err == nil && cores > 0 {
		facts.Cores = cores
	}
	if info, err := cpu.InfoWithContext(ctx); err == nil && len(info) > 0 {
		facts.CPUModel = info[0].ModelName
	}
	facts.Kernel, _ = host.KernelVersionWithContext(ctx)
	facts.UptimeS, _ = host.UptimeWithContext(ctx)
	return facts
}

func (s *Sampler) cpuPercent(ctx context.Context) (float64, error) {
	current, err := cpuTimes(ctx)
	if err != nil {
		return fallbackCPU(ctx)
	}
	// At startup the first tick can run within the same CPU counter interval.
	if totalCPU(s.previous) == 0 || totalCPU(current) <= totalCPU(s.previous) {
		s.previous = current
		timer := time.NewTimer(100 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-timer.C:
		}
		current, err = cpuTimes(ctx)
		if err != nil {
			return fallbackCPU(ctx)
		}
	}
	previous := s.previous
	s.previous = current
	total := totalCPU(current) - totalCPU(previous)
	if total <= 0 {
		return fallbackCPU(ctx)
	}
	idle := current.Idle + current.Iowait - previous.Idle - previous.Iowait
	return min(100, max(0, 100*(1-idle/total))), nil
}

func cpuTimes(ctx context.Context) (cpu.TimesStat, error) {
	times, err := cpu.TimesWithContext(ctx, false)
	if err != nil {
		return cpu.TimesStat{}, err
	}
	if len(times) == 0 {
		return cpu.TimesStat{}, errors.New("no CPU counters")
	}
	return times[0], nil
}

func totalCPU(t cpu.TimesStat) float64 {
	return t.User + t.System + t.Nice + t.Idle + t.Iowait + t.Irq + t.Softirq + t.Steal
}
