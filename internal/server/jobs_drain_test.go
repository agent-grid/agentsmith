package server

import (
	"math"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/analytics"
	"github.com/agent-grid/agentsmith/internal/store"
)

// Two drains in one 5-minute bucket (the 24 h window): the runner series leaves both spans
// out, the CPU series keeps every second, and jobs started are untouched.
func TestOverviewSeriesTwoDrainsInOneBucket(t *testing.T) {
	from := time.Date(2026, 1, 1, 11, 0, 0, 0, time.UTC)
	at := func(s int) time.Time { return from.Add(time.Duration(s) * time.Second) }
	two, zero := 2, 0
	var samples []store.JobSample
	// t = 10 (10 s span), then 40 … 280 every 30 s: 280 s in bucket 0.
	// Busy 2 and CPU 50 only on the samples whose spans are drained.
	for s := 10; s <= 280; s += 30 {
		sm := store.JobSample{MachineID: "a", T: at(s), CPU: 10, Online: &two, Busy: &zero}
		if s == 130 || s == 220 {
			sm.CPU, sm.Busy = 50, &two
		}
		samples = append(samples, sm)
	}
	to := func(s int) *time.Time { v := at(s); return &v }
	drains := analytics.NewDrains([]store.DrainInterval{
		{MachineID: "a", From: at(100), To: to(130)},
		{MachineID: "a", From: at(190), To: to(220)},
	}, at(3600))
	weights := analytics.WeightsClipped(samples, drains)
	pts := overviewSeries(from, 24*time.Hour, 5*time.Minute, map[int]int{0: 3}, weights)
	p := pts[0]
	if p.JobsStarted != 3 || p.OnlineRunners == nil || *p.OnlineRunners != 2 || p.BusyRunners == nil || *p.BusyRunners != 0 {
		t.Fatalf("bucket 0 = %+v", p)
	}
	// CPU kept whole: (10·10 + 7·30·10 + 2·30·50) ÷ 280. Clipped it would be 10.
	if p.CPUPct == nil || math.Abs(*p.CPUPct-5200.0/280) > 1e-9 {
		t.Fatalf("cpu %v, want %v", *p.CPUPct, 5200.0/280)
	}
	// Without drains busy is 2·60 ÷ 280.
	plain := overviewSeries(from, 24*time.Hour, 5*time.Minute, nil, analytics.Weights(samples))[0]
	if math.Abs(*plain.BusyRunners-120.0/280) > 1e-9 || math.Abs(*plain.CPUPct-*p.CPUPct) > 1e-9 {
		t.Fatalf("plain bucket %+v", plain)
	}
}
