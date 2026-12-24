package analytics

import (
	"math"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

func TestPercentile(t *testing.T) {
	for _, tc := range []struct {
		name    string
		in      []float64
		q, want float64
	}{
		{"empty", nil, .50, 0},
		{"one", []float64{4}, .95, 4},
		{"median", []float64{5, 1, 3, 2}, .50, 2.5},
		{"p95", []float64{40, 10, 20, 30}, .95, 38.5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Percentile(tc.in, tc.q)
			if len(tc.in) == 0 {
				if got != nil {
					t.Fatal("empty input should have no percentile")
				}
				return
			}
			nearMetric(t, got, tc.want)
		})
	}
}

func TestWeightedUtilizationAndCoverage(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	zero, one, two := 0, 1, 2
	for _, tc := range []struct {
		name         string
		samples      []store.JobSample
		wantUtil     *float64
		wantCoverage float64
	}{
		{"empty", nil, nil, 0},
		{"unknown", []store.JobSample{{MachineID: "a", T: start}}, nil, 10},
		{"zero online", []store.JobSample{{MachineID: "a", T: start, Online: &zero, Busy: &zero}}, nil, 10},
		{"cap per machine with unknown counts", []store.JobSample{
			{MachineID: "a", T: start, Online: &two, Busy: &one},
			{MachineID: "a", T: start.Add(50 * time.Second), Online: &two, Busy: &two},
			{MachineID: "a", T: start.Add(55 * time.Second)},
			{MachineID: "a", T: start.Add(60 * time.Second), Online: &two, Busy: &zero},
			{MachineID: "b", T: start.Add(time.Minute), Online: &one, Busy: &zero},
		}, metric(7000.0 / 110), 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			totals := Totals(Weights(tc.samples))
			got := totals.Utilization()
			if tc.wantUtil == nil {
				if got != nil {
					t.Fatal("expected no utilization")
				}
			} else {
				nearMetric(t, got, *tc.wantUtil)
			}
			if coverage := totals.Coverage(100 * time.Second); coverage != tc.wantCoverage {
				t.Fatalf("coverage %v, want %v", coverage, tc.wantCoverage)
			}
		})
	}
}

func TestJobSummary(t *testing.T) {
	var p Population
	for _, job := range []api.Job{
		{Conclusion: "success", DurationS: metric(65)},
		{Conclusion: "failure", DurationS: metric(55)},
		{Conclusion: "timed_out", DurationS: metric(60)},
		{Conclusion: "cancelled", DurationS: metric(10)},
		{Conclusion: "skipped", DurationS: metric(900)},
		{Status: "queued"},
	} {
		p.Add(job)
	}
	p.AddWaits([]store.Wait{{Job: &store.JobRecord{}, Seconds: 10}, {Job: &store.JobRecord{}, Seconds: 30}})
	out := p.Summary()
	if out.Count != 5 || out.Minutes != 190.0/60 {
		t.Fatalf("job summary = %+v", out)
	}
	nearMetric(t, out.SuccessPct, 100.0/3)
	// Failed is failures and timeouts, never the cancelled job, and the
	// durations say how many jobs they are over.
	if out.Failed != 2 || out.Cancelled != 1 || out.DurationJobs != 4 {
		t.Fatalf("failed %d, cancelled %d, with a duration %d; want 2, 1 and 4", out.Failed, out.Cancelled, out.DurationJobs)
	}
	// The best cases sit at the low end, interpolated like the tail.
	nearMetric(t, out.QueueP5S, 11)
	nearMetric(t, out.QueueP10S, 12)
	nearMetric(t, out.QueueMeanS, 20)
	nearMetric(t, out.DurationP5S, 16.75)
	nearMetric(t, out.DurationP10S, 23.5)
	nearMetric(t, out.QueueP50S, 20)
	nearMetric(t, out.QueueP95S, 29)
	nearMetric(t, out.QueueP99S, 29.8)
	nearMetric(t, out.DurationP50S, 57.5)
	nearMetric(t, out.DurationP95S, 64.25)
	nearMetric(t, out.DurationP99S, 64.85)
	// The mean is over the same jobs as the percentiles (skipped left out),
	// so mean × those jobs ÷ 60 is the summary's minutes.
	nearMetric(t, out.DurationMeanS, 190.0/4)
	var empty Population
	if s := empty.Summary(); s.SuccessPct != nil || s.DurationP95S != nil || s.DurationP99S != nil || s.QueueP50S != nil || s.DurationMeanS != nil ||
		s.QueueP5S != nil || s.QueueP10S != nil || s.QueueMeanS != nil || s.DurationP5S != nil || s.DurationP10S != nil {
		t.Fatalf("empty summary = %+v", s)
	}
}

func TestBenchmarksSuccessRatioAndMachineIDs(t *testing.T) {
	var jobs []store.JobRecord
	for _, tc := range []struct {
		id, conclusion string
		d              float64
	}{
		{"a", "success", 0}, {"a", "success", 0}, {"a", "success", 0}, {"a", "failure", 90}, {"a", "cancelled", 30},
		{"b", "success", 20}, {"b", "success", 60}, {"b", "success", 100}, {"b", "timed_out", 80},
		{"c", "success", 25}, {"c", "success", 25},
	} {
		jobs = append(jobs, store.JobRecord{Job: api.Job{Repo: "acme/web", Workflow: "Checks", Name: "Test", MachineName: "Build",
			MachineID: tc.id, RanOn: api.RanOnFleet, DurationS: metric(tc.d), Conclusion: tc.conclusion}})
	}
	out := Benchmarks(jobs, "7d", "", "")
	if out.Repo != "acme/web" || out.Workflow != "Checks" || len(out.Options) != 1 || len(out.Machines) != 2 || len(out.Rows) != 1 {
		t.Fatalf("benchmarks = %+v", out)
	}
	row := out.Rows[0]
	if row.Fastest != "a" || len(row.Cells) != 2 || row.Cells["a"].N != 3 || row.Cells["b"].P90S != 92 || row.Cells["b"].Ratio != nil {
		t.Fatalf("row = %+v", row)
	}
	nearMetric(t, row.Cells["a"].SuccessPct, 75)
	nearMetric(t, row.Cells["b"].SuccessPct, 75)
	for _, j := range []int{0, 1, 2} {
		jobs[j].DurationS = metric(30)
	}
	out = Benchmarks(jobs, "7d", "acme/web", "Checks")
	nearMetric(t, out.Rows[0].Cells["b"].Ratio, 2)
}

func TestCapacityUsesSharedMergesAndHeadroomBeyondTarget(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	one := 1
	in := CapacityInput{
		Window: "7d", JobWindow: 14 * 24 * time.Hour, Merges: 14, Target: 12,
		Machines: []api.MachineRef{{ID: "a", OS: "darwin"}, {ID: "b", OS: "linux"}},
		Samples: []store.JobSample{{MachineID: "a", OS: "darwin", T: now, Online: &one, Busy: &one},
			{MachineID: "b", OS: "linux", T: now, Online: &one, Busy: &one}},
		Jobs: []store.JobRecord{{OS: "darwin", Job: api.Job{RanOn: "fleet", DurationS: metric(14 * 120 * 60), StartedAt: &now, QueueS: metric(130), Labels: []string{"z", "a"}}},
			{OS: "linux", Job: api.Job{RanOn: "fleet", DurationS: metric(14 * 60 * 60), StartedAt: &now, QueueS: metric(140), Labels: []string{"a", "z"}}}},
		Attempts: []store.WorkflowAttempt{{Repo: "acme/web", Workflow: "Checks", Seconds: 680}, {Repo: "acme/web", Workflow: "Checks", Seconds: 700},
			{Repo: "acme/api", Workflow: "Build", Seconds: 1200}},
	}
	in.Waits = waitsOf(in.Jobs)
	got := Capacity(in)
	if got.Window != "7d" || got.Fleet.MergesPerDayObserved != 1 || len(got.Pools) != 2 ||
		got.Pools[0].MergesPerDayObserved != 1 || got.WallWorkflow != "Checks" || len(got.QueueByLabels) != 1 || len(got.Hints) == 0 {
		t.Fatalf("capacity = %+v", got)
	}
	nearMetric(t, &got.Fleet.RunnerMinutesAvailable, 20.0/(14*60))
	nearMetric(t, got.Fleet.RunnerMinutesPerMerge, 180)
	nearMetric(t, got.Fleet.HeadroomMergesPerDay, .7*got.Fleet.RunnerMinutesAvailable/180-12)
	nearMetric(t, got.Pools[0].LoadPct, 100*12*120/got.Pools[0].RunnerMinutesAvailable)
	nearMetric(t, got.WallP95S, 699)
	nearMetric(t, got.QueueByLabels[0].QueueP95S, 139.5)
}

func metric(v float64) *float64 { return &v }

func nearMetric(t *testing.T, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Fatalf("missing value, want %v", want)
	}
	if math.Abs(*got-want) > 1e-9 {
		t.Fatalf("got %v, want %v", *got, want)
	}
}

func TestBenchmarksDefaultUsesEligiblePairs(t *testing.T) {
	var jobs []store.JobRecord
	for i := range 12 {
		job := api.Job{Repo: "acme/web", Workflow: "Busy but too small", Name: "test", MachineID: "build-1", RanOn: api.RanOnFleet, Conclusion: "failure"}
		if i >= 9 {
			job.Workflow = "Comparable"
			job.Conclusion = "success"
			job.DurationS = metric(25)
		}
		jobs = append(jobs, store.JobRecord{Job: job})
	}
	out := Benchmarks(jobs, "7d", "", "")
	if out.Workflow != "Comparable" || len(out.Options) != 1 || len(out.Rows) != 1 {
		t.Fatalf("default benchmark = %+v", out)
	}
	out = Benchmarks(jobs, "7d", "acme/web", "Busy but too small")
	if len(out.Rows) != 0 || out.Workflow != "Busy but too small" {
		t.Fatal("explicit comparison did not keep the requested pair")
	}
}

func TestCapacityQueueHintDoesNotUseHostedJobs(t *testing.T) {
	now := time.Now()
	jobs := []store.JobRecord{
		{Job: api.Job{RanOn: api.RanOnHosted, StartedAt: &now, QueueS: metric(900)}},
		{Job: api.Job{RanOn: api.RanOnFleet, StartedAt: &now, QueueS: metric(10)}},
	}
	out := Capacity(CapacityInput{JobWindow: time.Hour, Jobs: jobs, Waits: waitsOf(jobs)})
	if len(out.Hints) != 0 {
		t.Fatalf("hosted queue generated hints: %+v", out.Hints)
	}
	if len(out.QueueByLabels) != 1 || out.QueueByLabels[0].Jobs != 1 {
		t.Fatalf("queue breakdown = %+v", out.QueueByLabels)
	}
}
