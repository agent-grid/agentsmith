package analytics

import (
	"slices"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

var t0 = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

func at(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }

func ip(v int) *int { return &v }

func closed(id string, from, to time.Time) store.DrainInterval {
	return store.DrainInterval{MachineID: id, From: from, To: &to}
}

func sample(id string, s, online, busy int) store.JobSample {
	return store.JobSample{MachineID: id, OS: "linux", T: at(s), Online: ip(online), Busy: ip(busy)}
}

// A drain that starts and ends between two samples drops only its own
// 10 s from the span of the sample after it.
func TestDrainBetweenTwoSamples(t *testing.T) {
	samples := []store.JobSample{sample("a", 0, 2, 0), sample("a", 30, 2, 0), sample("a", 60, 2, 2)}
	drains := NewDrains([]store.DrainInterval{closed("a", at(35), at(45))}, at(60))
	w := WeightsClipped(samples, drains)
	// Spans: (−10,0] 10 s, (0,30] 30 s, (30,60] 30 s minus [35,45) = 20 s.
	for i, want := range []float64{10, 30, 20} {
		if w[i].ObservedSeconds != want || w[i].RunnerSeconds != want {
			t.Fatalf("sample %d: observed %v runner %v, want %v", i, w[i].ObservedSeconds, w[i].RunnerSeconds, want)
		}
	}
	if w[2].HostSeconds != 30 {
		t.Fatalf("host seconds clipped: %v", w[2].HostSeconds)
	}
	totals := Totals(w)
	// busy 2·20 = 40 ÷ online 2·60 = 120. Unclipped it would be 60 ÷ 140.
	nearMetric(t, totals.Utilization(), 100.0/3)
	// Window [−40, 60): 100 s, of which 10 s drained. Observed 60 ÷ 90.
	totals.ExcludeDrains([]string{"a"}, drains, at(60), 100*time.Second)
	if totals.Drained != 10 {
		t.Fatalf("drained %v, want 10", totals.Drained)
	}
	nearMetric(t, metric(totals.Coverage(100*time.Second)), 200.0/3)
}

// A drain over the whole window leaves nothing eligible for that machine:
// its samples weigh nothing and its window leaves the coverage denominator.
func TestDrainSpanningWholeWindow(t *testing.T) {
	samples := []store.JobSample{
		sample("a", 0, 4, 0), sample("a", 30, 4, 0), sample("a", 60, 4, 0),
		sample("b", 0, 1, 1), sample("b", 30, 1, 1), sample("b", 60, 1, 1),
	}
	drains := NewDrains([]store.DrainInterval{{MachineID: "a", From: at(-3600)}}, at(60)) // open
	totals := Totals(WeightsClipped(samples, drains))
	// Only b: busy 70 ÷ online 70.
	nearMetric(t, totals.Utilization(), 100)
	totals.ExcludeDrains([]string{"a", "b"}, drains, at(60), 70*time.Second)
	// 2 × 70 − 70 drained = 70; b observed 10 + 30 + 30 = 70.
	if totals.Observed != 70 || totals.Drained != 70 || totals.Coverage(70*time.Second) != 100 {
		t.Fatalf("totals %+v coverage %v", totals, totals.Coverage(70*time.Second))
	}

	only := Totals(WeightsClipped(samples[:3], drains))
	if only.Utilization() != nil {
		t.Fatal("a fully drained machine has a utilization")
	}
	only.ExcludeDrains([]string{"a"}, drains, at(60), 70*time.Second)
	if only.Coverage(70*time.Second) != 0 {
		t.Fatal("nothing eligible must not read as coverage")
	}
}

// SPEC §6: two machines over 60 s, one drained for 30 s, give 90
// machine-seconds on both sides of coverage.
func TestCoverageNinetyMachineSeconds(t *testing.T) {
	var samples []store.JobSample
	for _, id := range []string{"a", "b"} {
		for s := 10; s <= 60; s += 10 {
			samples = append(samples, sample(id, s, 1, 0))
		}
	}
	drains := NewDrains([]store.DrainInterval{closed("a", at(30), at(60))}, at(60))
	totals := Totals(WeightsClipped(samples, drains))
	totals.ExcludeDrains([]string{"a", "b"}, drains, at(60), 60*time.Second)
	if totals.Observed != 90 || 2*60-totals.Drained != 90 || totals.Coverage(60*time.Second) != 100 {
		t.Fatalf("observed %v drained %v coverage %v", totals.Observed, totals.Drained, totals.Coverage(60*time.Second))
	}
}

// Two overlapping drains and a third in the same span merge before they
// are subtracted, so overlap is not dropped twice.
func TestTwoDrainsMerge(t *testing.T) {
	drains := NewDrains([]store.DrainInterval{
		closed("a", at(15), at(25)), closed("a", at(10), at(20)), closed("a", at(40), at(45)),
	}, at(60))
	if got := drains.Inside("a", at(0), at(60)); got != 20 {
		t.Fatalf("inside %v, want 20 ([10,25) + [40,45))", got)
	}
	// (0,30] − [10,25) = 15 eligible; (30,60] − [40,45) = 25.
	w := WeightsClipped([]store.JobSample{sample("a", 0, 1, 0), sample("a", 30, 1, 0), sample("a", 60, 1, 0)}, drains)
	if w[1].ObservedSeconds != 15 || w[2].ObservedSeconds != 25 {
		t.Fatalf("weights %v %v, want 15 and 25", w[1].ObservedSeconds, w[2].ObservedSeconds)
	}
}

// Samples carry their own time: one sent late, stamped before the drain,
// keeps its span; one stamped inside is clipped by its stamp, whenever it
// arrived.
func TestDelayedSamplesClipByOwnTime(t *testing.T) {
	samples := []store.JobSample{sample("a", 15, 1, 1), sample("a", 45, 1, 1), sample("a", 60, 1, 1)}
	drains := NewDrains([]store.DrainInterval{{MachineID: "a", From: at(50)}}, at(70))
	w := WeightsClipped(samples, drains)
	// (5,15] 10 s, (15,45] 30 s, (45,60] 15 s minus [50,60) = 5 s.
	for i, want := range []float64{10, 30, 5} {
		if w[i].RunnerSeconds != want {
			t.Fatalf("sample %d: %v, want %v", i, w[i].RunnerSeconds, want)
		}
	}
}

// A pool whose machines all drain stays listed with 0 machines; a mixed pool
// counts only its serving machines, and the one-machine hint follows that.
// Runner averages are over each machine's eligible time.
func TestCapacityPoolsWithDrains(t *testing.T) {
	end := t0
	min := func(m int) time.Time { return end.Add(time.Duration(m) * time.Minute) }
	in := CapacityInput{
		Window: "1h", JobWindow: time.Hour, Merges: 0, End: end,
		Machines: []api.MachineRef{{ID: "a", OS: "darwin"}, {ID: "b", OS: "darwin"}, {ID: "c", OS: "linux"}},
		Draining: map[string]bool{"a": true, "c": true},
		Drains: []store.DrainInterval{
			{MachineID: "a", From: min(-30)},  // open: 1800 s of the window
			{MachineID: "c", From: min(-120)}, // open: the whole window
		},
		Samples: []store.JobSample{
			{MachineID: "a", OS: "darwin", T: min(-40), Online: ip(2), Busy: ip(1)}, // 10 s eligible
			{MachineID: "a", OS: "darwin", T: min(-10), Online: ip(2), Busy: ip(2)}, // 30 s, all drained
			{MachineID: "b", OS: "darwin", T: min(-30), Online: ip(3), Busy: ip(3)}, // 10 s
			{MachineID: "c", OS: "linux", T: min(-5), Online: ip(4), Busy: ip(0)},   // drained
		},
		Jobs: []store.JobRecord{{OS: "darwin", Job: api.Job{RanOn: api.RanOnFleet, DurationS: metric(600)}}},
	}
	got := Capacity(in)
	if got.Fleet.Machines != 1 || got.Fleet.MachinesDraining != 2 || len(got.Pools) != 2 {
		t.Fatalf("fleet %+v pools %+v", got.Fleet, got.Pools)
	}
	darwin, linux := got.Pools[0], got.Pools[1]
	if darwin.Name != "darwin" || darwin.Machines != 1 || darwin.MachinesDraining != 1 ||
		linux.Name != "linux" || linux.Machines != 0 || linux.MachinesDraining != 1 {
		t.Fatalf("pools %+v", got.Pools)
	}
	// a: 2·10 ÷ 1800 eligible s; b: 3·10 ÷ 3600. 1/90 + 1/120 = 7/360.
	nearMetric(t, &darwin.RunnersOnlineAvg, 7.0/360)
	nearMetric(t, &darwin.RunnerMinutesAvailable, 28)
	nearMetric(t, &got.Fleet.RunnerMinutesAvailable, 28)
	// Busy 1·10 + 3·10 = 40 ÷ online 20 + 30 = 50, all in the 11:00 hour.
	nearMetric(t, darwin.UtilizationPct, 80)
	nearMetric(t, darwin.PeakHourUtilizationPct, 80)
	if linux.RunnersOnlineAvg != 0 || linux.UtilizationPct != nil || linux.PeakHourUtilizationPct != nil {
		t.Fatalf("all-drained pool has numbers: %+v", linux)
	}
	// Job minutes are kept whole: 10 min in 1/24 day.
	if darwin.RunnerMinutesPerDay != 240 || got.Fleet.RunnerMinutesPerDay != 240 {
		t.Fatalf("job minutes changed: %+v", darwin)
	}
	hint := func(text string) bool {
		return slices.ContainsFunc(got.Hints, func(h api.Hint) bool { return h.Text == text })
	}
	if !hint("The darwin pool has only one machine.") || hint("The linux pool has only one machine.") {
		t.Fatalf("hints %+v", got.Hints)
	}

	// Without the drains every machine counts and the averages are over
	// the whole window.
	in.Drains, in.Draining = nil, nil
	plain := Capacity(in)
	if plain.Fleet.Machines != 3 || plain.Fleet.MachinesDraining != 0 || plain.Pools[0].RunnerMinutesPerDay != 240 {
		t.Fatalf("plain %+v", plain.Fleet)
	}
	// a 2·10 + 2·30, b 3·10, c 4·10: 150 runner-s ÷ 3600 s.
	nearMetric(t, &plain.Fleet.RunnersOnlineAvg, 150.0/3600)
}

// A machine offline for part of the window still counts that time as no
// runners online; only its drain leaves the denominator.
func TestOfflineThenDrained(t *testing.T) {
	end := t0
	var samples []store.JobSample
	// 11:00:30 … 11:10:00 every 30 s: 20 samples, 10 + 19·30 = 580 s.
	for s := 30; s <= 600; s += 30 {
		samples = append(samples, store.JobSample{MachineID: "a", OS: "linux", T: end.Add(-time.Hour + time.Duration(s)*time.Second), Online: ip(1), Busy: ip(0)})
	}
	// Offline 11:10–11:40, then drained from 11:40.
	in := CapacityInput{JobWindow: time.Hour, End: end, Machines: []api.MachineRef{{ID: "a", OS: "linux"}},
		Samples: samples, Drains: []store.DrainInterval{{MachineID: "a", From: end.Add(-20 * time.Minute)}}}
	got := Capacity(in)
	nearMetric(t, &got.Fleet.RunnersOnlineAvg, 580.0/2400)
	drains := NewDrains(in.Drains, end)
	totals := Totals(WeightsClipped(samples, drains))
	totals.ExcludeDrains([]string{"a"}, drains, end, time.Hour)
	nearMetric(t, metric(totals.Coverage(time.Hour)), 580.0/2400*100)
}

// The per-machine 24 h utilization clips the same way as the fleet's.
func TestMachineUtilizationClips(t *testing.T) {
	u := func(s, online, busy int) store.UtilSample {
		return store.UtilSample{T: at(s).Unix(), Online: ip(online), Busy: ip(busy)}
	}
	samples := []store.UtilSample{u(0, 2, 0), u(30, 2, 0), {T: at(45).Unix()}, u(60, 2, 2)}
	iv := []store.DrainInterval{closed("ignored", at(35), at(45))}
	// As TestDrainBetweenTwoSamples; the unknown-count sample is skipped.
	nearMetric(t, MachineUtilization(samples, iv, at(60)), 100.0/3)
	nearMetric(t, MachineUtilization(samples, nil, at(60)), 60.0/140*100)
	if MachineUtilization(samples, []store.DrainInterval{{From: at(-100)}}, at(60)) != nil {
		t.Fatal("fully drained machine has a utilization")
	}
}

// Round 1, follow-up: the first sample's span is clipped to the window start
// before drains are subtracted. A busy sample exactly at the start of a
// window that is drained throughout has no eligible time: no data, not 100%.
func TestDrainFirstSpanIsClippedToTheWindowStart(t *testing.T) {
	window := 2 * time.Minute
	end := at(120)
	samples := []store.JobSample{sample("a", 0, 1, 1)}
	got := Capacity(CapacityInput{Window: "1h", JobWindow: window, End: end, Samples: samples,
		Machines: []api.MachineRef{{ID: "a", OS: "linux"}},
		Drains:   []store.DrainInterval{{MachineID: "a", From: at(0)}}})
	if got.Fleet.UtilizationPct != nil {
		t.Fatalf("utilization %v from ten seconds before the window", *got.Fleet.UtilizationPct)
	}
	// Without a drain the sample at the window start has no span before it
	// either, so nothing is counted from outside the window.
	if w := WindowWeights(samples, nil, at(0)); w[0].RunnerSeconds != 0 || w[0].HostSeconds != 10 {
		t.Fatalf("weights %+v", w[0])
	}
	if w := WindowWeights([]store.JobSample{sample("a", 4, 1, 1)}, nil, at(0)); w[0].RunnerSeconds != 4 {
		t.Fatalf("a first sample 4 s into the window counts %v s", w[0].RunnerSeconds)
	}
	if got := MachineUtilizationIn([]store.UtilSample{{T: at(0).Unix(), Online: ip(1), Busy: ip(1)}},
		[]store.DrainInterval{{From: at(0)}}, at(0), end); got != nil {
		t.Fatalf("machine utilization %v", *got)
	}
}
