package stats

import (
	"context"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// cpuReadEvery is the time between two readings. The kernels count in ticks
// of about 10 ms, so a shorter one would be too coarse for one core.
const cpuReadEvery = time.Second

// cpuTicks are cumulative counters, in any unit: user (with nice), system
// (with interrupts), steal, iowait and idle.
type cpuTicks struct{ user, system, steal, iowait, idle float64 }

func (t *cpuTicks) add(o cpuTicks) {
	t.user += o.user
	t.system += o.system
	t.steal += o.steal
	t.iowait += o.iowait
	t.idle += o.idle
}

// since is what was counted after p, and false when a counter went back
// (reset, wrap): the rest would then read as a false share. Linux moves time
// between idle and iowait when a waiting task wakes up, so only their sum
// must not go back.
func (t cpuTicks) since(p cpuTicks) (cpuTicks, bool) {
	d := cpuTicks{t.user - p.user, t.system - p.system, t.steal - p.steal, t.iowait - p.iowait, t.idle - p.idle}
	unused := d.idle + d.iowait
	d.iowait = min(max(0, d.iowait), unused)
	d.idle = unused - d.iowait
	return d, min(d.user, d.system, d.steal, unused) >= 0 && d.total() > 0
}

func (t cpuTicks) total() float64 { return t.user + t.system + t.steal + t.iowait + t.idle }

func (t cpuTicks) busyPct() float64 { return pctOf(t.user+t.system+t.steal, t.total()) }

func pctOf(part, total float64) float64 {
	if total <= 0 {
		return 0
	}
	return min(100, 100*part/total)
}

// cpuReading is one read of the counters.
type cpuReading struct {
	total    cpuTicks
	cores    []cpuTicks
	waits    bool // the OS counts iowait and steal
	runnable int  // tasks running or ready to run, without the reader; -1 unknown
}

// cpuMeter reads the counters each second and sums the readings up for the
// next sample.
type cpuMeter struct {
	read func(*cpuReading) error // reuses the reading's memory

	mu        sync.Mutex
	last      cpuReading
	lastAt    time.Time // zero without a last reading
	spare     cpuReading
	seconds   float64
	saturated float64
	maxPct    float64
	total     cpuTicks
	cores     []cpuTicks
	coresMax  []float64
	waits     bool
	runnable  int // -1 unknown
}

func (m *cpuMeter) run(ctx context.Context) {
	ticker := time.NewTicker(cpuReadEvery)
	defer ticker.Stop()
	for {
		m.step(time.Now())
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// step takes one reading. It counts for the time since the one before it, so
// a late one on an overloaded machine still has its full weight.
func (m *cpuMeter) step(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	took := now.Sub(m.lastAt)
	if !m.lastAt.IsZero() && took >= 0 && took < cpuReadEvery/2 {
		return // the tick after a late one: too short to measure
	}
	next := m.spare
	if m.read(&next) != nil {
		m.lastAt = time.Time{}
		return
	}
	prev, prevAt := m.last, m.lastAt
	m.last, m.lastAt, m.spare = next, now, prev
	// Sleep stops the monotonic clock but not the wall clock. What the
	// counters did meanwhile is no reading.
	slept := now.Round(0).Sub(prevAt.Round(0)) - took
	if prevAt.IsZero() || took < 0 || took > 10*cpuReadEvery || slept.Abs() > cpuReadEvery {
		return
	}
	if len(next.cores) != len(prev.cores) {
		// Cores came or went, and with them their counters in the total.
		m.cores, m.coresMax = nil, nil
		return
	}
	d, ok := next.total.since(prev.total)
	if !ok {
		return
	}
	if m.seconds == 0 {
		m.runnable = -1
	}
	busy := d.busyPct()
	m.seconds += took.Seconds()
	if busy >= api.CPUSaturatedPct {
		m.saturated += took.Seconds()
	}
	m.maxPct = max(m.maxPct, busy)
	m.total.add(d)
	m.waits = next.waits
	m.runnable = max(m.runnable, next.runnable)
	if len(m.cores) != len(next.cores) {
		m.cores, m.coresMax = make([]cpuTicks, len(next.cores)), make([]float64, len(next.cores))
	}
	for i := range next.cores {
		if c, ok := next.cores[i].since(prev.cores[i]); ok {
			m.cores[i].add(c)
			m.coresMax[i] = max(m.coresMax[i], c.busyPct())
		}
	}
}

// take returns the readings since the last take, or nil without one.
func (m *cpuMeter) take() *api.CPUStats {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.seconds == 0 {
		return nil
	}
	all := m.total.total()
	out := &api.CPUStats{
		Seconds: tenth(m.seconds), MaxPct: tenth(m.maxPct), SaturatedPct: tenth(pctOf(m.saturated, m.seconds)),
		UserPct: tenth(pctOf(m.total.user, all)), SystemPct: tenth(pctOf(m.total.system, all)),
	}
	if m.waits {
		out.IOWaitPct, out.StealPct = new(tenth(pctOf(m.total.iowait, all))), new(tenth(pctOf(m.total.steal, all)))
	}
	if m.runnable >= 0 {
		out.RunQueueMax = new(m.runnable)
	}
	unread := func(c cpuTicks) bool { return c.total() <= 0 }
	if n := len(m.cores); n > 0 && n <= api.MaxCores && !slices.ContainsFunc(m.cores, unread) {
		out.CoresAvg, out.CoresMax = make([]int, n), make([]int, n)
		for i, c := range m.cores {
			out.CoresAvg[i], out.CoresMax[i] = int(math.Round(c.busyPct())), int(math.Round(m.coresMax[i]))
		}
	}
	m.seconds, m.saturated, m.maxPct, m.total = 0, 0, 0, cpuTicks{}
	clear(m.cores)
	clear(m.coresMax)
	return out
}

func tenth(v float64) float64 { return math.Round(v*10) / 10 }
