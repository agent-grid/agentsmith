package stats

import (
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// pressureReading is one read of what the OS counts. nil: it has no such
// counter, or it could not be read.
type pressureReading struct {
	// Total stall time in microseconds since boot (Linux).
	cpuSome, memSome, memFull, ioSome, ioFull *uint64
	swapIn, swapOut                           *uint64 // bytes since boot
	// Levels now (macOS).
	memLevel, thermal *int
}

// minPressureWindow is the shortest time that a rate is worth: the first
// sample can come right after the start.
const minPressureWindow = time.Second

// pressureMeter turns the counters into shares and rates since the previous
// sample. A reading costs a few small file reads or calls.
type pressureMeter struct {
	read func() pressureReading
	last pressureReading
	at   time.Time
}

func newPressureMeter(read func() pressureReading, now time.Time) *pressureMeter {
	return &pressureMeter{read: read, last: read(), at: now}
}

// take returns the pressure since the previous take, or nil when the OS says
// nothing. The monotonic clock stops in sleep, as the counters do.
func (m *pressureMeter) take(now time.Time) *api.Pressure {
	next := m.read()
	p := api.Pressure{MemLevel: next.memLevel, Thermal: next.thermal}
	if took := now.Sub(m.at); took >= minPressureWindow {
		s := took.Seconds()
		p.CPUSomePct = stallPct(m.last.cpuSome, next.cpuSome, s)
		p.MemSomePct = stallPct(m.last.memSome, next.memSome, s)
		p.MemFullPct = stallPct(m.last.memFull, next.memFull, s)
		p.IOSomePct = stallPct(m.last.ioSome, next.ioSome, s)
		p.IOFullPct = stallPct(m.last.ioFull, next.ioFull, s)
		p.SwapInBps = perSecond(m.last.swapIn, next.swapIn, s)
		p.SwapOutBps = perSecond(m.last.swapOut, next.swapOut, s)
		m.last, m.at = next, now
	}
	if p == (api.Pressure{}) {
		return nil
	}
	return &p
}

// counted is what a counter added, nil without two readings or when it went
// back (reset).
func counted(was, now *uint64) *float64 {
	if was == nil || now == nil || *now < *was {
		return nil
	}
	return new(float64(*now - *was))
}

func stallPct(was, now *uint64, seconds float64) *float64 {
	d := counted(was, now)
	if d == nil {
		return nil
	}
	return new(tenth(min(100, *d/1e6/seconds*100)))
}

func perSecond(was, now *uint64, seconds float64) *uint64 {
	d := counted(was, now)
	if d == nil {
		return nil
	}
	return new(uint64(*d / seconds))
}
