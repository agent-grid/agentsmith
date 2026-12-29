package server

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/analytics"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// The Overview runner series tells "no data" (null) from "idle" (0) across a
// 1 h window of 1-minute buckets:
//
//	build-1: 2 runners, idle 0–10 min, 1 busy 10–20 min, offline 20–40 min,
//	         back idle 40–60 min.
//	build-2: added at 30 min, 1 runner, busy until the end.
//	build-3: reports CPU but unknown runner counts at 25 min.
func TestOverviewSeriesGapsOfflineAndMidWindowMachine(t *testing.T) {
	from := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	at := func(s int) time.Time { return from.Add(time.Duration(s) * time.Second) }
	n := func(v int) *int { return &v }
	var samples []store.JobSample
	for s := 0; s < 3600; s += 10 {
		if s >= 20*60 && s < 40*60 {
			continue // build-1 offline: no samples at all
		}
		busy := 0
		if s >= 10*60 && s < 20*60 {
			busy = 1
		}
		samples = append(samples, store.JobSample{MachineID: "build-1", T: at(s), CPU: 20, Online: n(2), Busy: n(busy)})
	}
	for s := 30 * 60; s < 3600; s += 10 {
		samples = append(samples, store.JobSample{MachineID: "build-2", T: at(s), CPU: 80, Online: n(1), Busy: n(1)})
	}
	for s := 25 * 60; s < 26*60; s += 10 {
		samples = append(samples, store.JobSample{MachineID: "build-3", T: at(s), CPU: 5})
	}
	pts := overviewSeries(from, time.Hour, time.Minute, nil, analytics.WindowWeights(samples, nil, from))
	if len(pts) != 60 {
		t.Fatalf("%d points, want 60", len(pts))
	}
	want := func(i int, online, busy float64) {
		t.Helper()
		p := pts[i]
		if p.OnlineRunners == nil || p.BusyRunners == nil {
			t.Fatalf("bucket %d is null, want online %v busy %v", i, online, busy)
		}
		if math.Abs(*p.OnlineRunners-online) > 1e-9 || math.Abs(*p.BusyRunners-busy) > 1e-9 {
			t.Fatalf("bucket %d = online %v busy %v, want %v %v", i, *p.OnlineRunners, *p.BusyRunners, online, busy)
		}
	}
	noData := func(i int) {
		t.Helper()
		if pts[i].OnlineRunners != nil || pts[i].BusyRunners != nil {
			t.Fatalf("bucket %d has runner data, want null", i)
		}
	}
	for i := range 60 {
		switch {
		case i < 10:
			want(i, 2, 0) // idle is a sampled 0, not null
		case i < 20:
			want(i, 2, 1)
		case i < 30:
			noData(i) // offline, and build-2 not added yet
		case i < 40:
			want(i, 1, 1) // only the new machine
		default:
			want(i, 3, 1)
		}
	}
	// Unknown runner counts leave the runner series null but keep CPU.
	if pts[25].CPUPct == nil || *pts[25].CPUPct != 5 {
		t.Fatalf("bucket 25 cpu = %v, want 5", pts[25].CPUPct)
	}
	if pts[22].CPUPct != nil {
		t.Fatal("offline bucket has CPU")
	}

	// On the wire: null for no data, 0 for idle.
	raw, err := json.Marshal([]api.OverviewPt{pts[5], pts[22]})
	if err != nil {
		t.Fatal(err)
	}
	var wire []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if string(wire[0]["busy_runners"]) != "0" || string(wire[0]["online_runners"]) != "2" {
		t.Fatalf("idle bucket on the wire = %s", raw)
	}
	if string(wire[1]["busy_runners"]) != "null" || string(wire[1]["online_runners"]) != "null" {
		t.Fatalf("offline bucket on the wire = %s", raw)
	}
}

// A machine drained for a whole bucket and alone in the fleet leaves the
// bucket with no eligible runner time: null, never 0.
func TestOverviewSeriesDrainedBucketIsNull(t *testing.T) {
	from := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	at := func(s int) time.Time { return from.Add(time.Duration(s) * time.Second) }
	two, zero := 2, 0
	var samples []store.JobSample
	for s := 10; s < 180; s += 10 {
		samples = append(samples, store.JobSample{MachineID: "build-1", T: at(s), CPU: 10, Online: &two, Busy: &zero})
	}
	end := at(120)
	drains := analytics.NewDrains([]store.DrainInterval{{MachineID: "build-1", From: at(50), To: &end}}, at(3600))
	pts := overviewSeries(from, time.Hour, time.Minute, nil, analytics.WindowWeights(samples, drains, from))
	if pts[0].BusyRunners == nil || *pts[0].BusyRunners != 0 {
		t.Fatalf("bucket 0 = %+v, want a sampled 0", pts[0])
	}
	if pts[1].OnlineRunners != nil || pts[1].BusyRunners != nil || pts[1].CPUPct == nil {
		t.Fatalf("drained bucket 1 = %+v, want null runners and kept CPU", pts[1])
	}
	if pts[2].OnlineRunners == nil || *pts[2].OnlineRunners != 2 {
		t.Fatalf("bucket 2 = %+v, want online 2", pts[2])
	}
}
