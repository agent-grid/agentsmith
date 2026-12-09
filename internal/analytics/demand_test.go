package analytics

import (
	"slices"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// demandJob is a fleet job started at start that ran for seconds (< 0:
// still running).
func demandJob(start time.Time, seconds float64) store.JobRecord {
	j := api.Job{Repo: "acme/web", Workflow: "CI", RanOn: api.RanOnFleet, Status: "completed", Conclusion: "success", StartedAt: &start}
	if seconds < 0 {
		j.Status, j.Conclusion = "in_progress", ""
		return store.JobRecord{Job: j}
	}
	done := start.Add(time.Duration(seconds * float64(time.Second)))
	j.CompletedAt, j.DurationS = &done, metric(seconds)
	return store.JobRecord{Job: j}
}

// Monday 2026-01-05 00:00 UTC.
var demandMonday = time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)

func TestDemandPopulation(t *testing.T) {
	from, end := demandMonday, demandMonday.Add(2*time.Hour)
	at := from.Add(10 * time.Minute)
	cancelledQueued := demandJob(at, 36000) // GitHub stamped started_at; no runner picked it up
	cancelledQueued.RanOn, cancelledQueued.Conclusion = "", "cancelled"
	skipped := demandJob(at, 5)
	skipped.Conclusion = "skipped"
	copied := demandJob(at, 600)
	copied.Copied = true
	hosted := demandJob(at, 600)
	hosted.RanOn = api.RanOnHosted
	early := demandJob(from.Add(-time.Minute), 600)
	kept := demandJob(at, 120)
	running := demandJob(end.Add(-30*time.Minute), -1)

	tests := []struct {
		name      string
		jobs      []store.JobRecord
		wantJobs  int
		wantDurN  int
		wantMaxCC int
	}{
		{"none left", []store.JobRecord{cancelledQueued, skipped, copied, hosted, early}, 0, 0, 0},
		{"cancelled before pickup excluded", []store.JobRecord{cancelledQueued, kept}, 1, 1, 1},
		{"skipped excluded", []store.JobRecord{skipped, kept}, 1, 1, 1},
		{"running counts in concurrency, not duration", []store.JobRecord{kept, running}, 2, 1, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := Demand(tc.jobs, nil, from, end)
			if tc.wantJobs == 0 {
				if d != nil {
					t.Fatalf("want nil, got %+v", d)
				}
				return
			}
			n := 0
			for _, b := range d.Duration.Buckets {
				n += b.Jobs
			}
			if d.Jobs != tc.wantJobs || n != tc.wantDurN || d.Concurrency.Max != tc.wantMaxCC {
				t.Fatalf("jobs %d dur %d max %d, want %d %d %d", d.Jobs, n, d.Concurrency.Max, tc.wantJobs, tc.wantDurN, tc.wantMaxCC)
			}
		})
	}

	// The running job holds a runner from its start to end, inclusive.
	d := Demand([]store.JobRecord{running}, nil, from, end)
	if got := d.Concurrency.MinutesAt; len(got) != 2 || got[1] != 31 || got[0] != 90 {
		t.Fatalf("minutes_at %v, want [90 31]", got)
	}
	if d.Duration.P50S != nil || len(d.Workflows) != 0 || d.Days[0].Jobs != 1 || d.Days[0].RunnerHours != 0 {
		t.Fatalf("running job in duration: %+v", d)
	}
}

func TestDemandConcurrencyLevels(t *testing.T) {
	from, end := demandMonday, demandMonday.Add(10*time.Minute)
	jobs := []store.JobRecord{
		demandJob(from, 300),                    // minutes 0-4
		demandJob(from.Add(2*time.Minute), 60),  // minute 2
		demandJob(from.Add(30*time.Second), 30), // between samples: never seen running
	}
	d := Demand(jobs, nil, from, end)
	want := []int{6, 4, 1} // 11 minutes, 0..10: level 2 at minute 2 only
	if d.Concurrency.Max != 2 || !slices.Equal(d.Concurrency.MinutesAt, want) {
		t.Fatalf("max %d minutes_at %v, want 2 %v", d.Concurrency.Max, d.Concurrency.MinutesAt, want)
	}
	if *d.Concurrency.P50 != 0 || *d.Concurrency.P99 < 1.5 {
		t.Fatalf("p50 %v p99 %v", *d.Concurrency.P50, *d.Concurrency.P99)
	}
}

func TestDemandHourOfWeekPartialWeeks(t *testing.T) {
	// Ten days from Monday 00:00: Mondays, Tuesdays and Wednesdays occur
	// twice, the other weekdays once.
	from := demandMonday
	end := from.Add(10 * 24 * time.Hour)
	jobs := []store.JobRecord{
		demandJob(from.Add(9*time.Hour), 60),                                // Mon 09
		demandJob(from.Add(9*time.Hour+time.Minute), 60),                    // Mon 09
		demandJob(from.Add(7*24*time.Hour+9*time.Hour), 60),                 // next Mon 09
		demandJob(from.Add(4*24*time.Hour+15*time.Hour), 60),                // Fri 15
		demandJob(from.Add(6*24*time.Hour+23*time.Hour+59*time.Minute), 60), // Sun 23
	}
	d := Demand(jobs, nil, from, end)
	if got := d.HourOfWeek[0][9]; got != 1.5 {
		t.Errorf("Mon 09 = %v, want 1.5 (3 jobs over 2 Mondays)", got)
	}
	if got := d.HourOfWeek[4][15]; got != 1 {
		t.Errorf("Fri 15 = %v, want 1 (one Friday)", got)
	}
	if got := d.HourOfWeek[6][23]; got != 1 {
		t.Errorf("Sun 23 = %v, want 1", got)
	}
	if d.PerHour.Max != 2 || !d.PerHour.MaxAt.Equal(from.Add(9*time.Hour)) || *d.PerHour.P50 != 0 {
		t.Errorf("per_hour %+v", d.PerHour)
	}
	if len(d.Days) != 11 || d.Days[0].Date != "2026-01-05" || d.Days[0].Jobs != 2 || d.Days[0].SlotHours != nil {
		t.Errorf("days %+v", d.Days)
	}

	// A window that starts mid-hour leaves its partial first hour out.
	d = Demand(jobs[:1], nil, from.Add(8*time.Hour+30*time.Minute), from.Add(10*time.Hour))
	if len(d.HourOfWeek) != 7 || d.HourOfWeek[0][9] != 1 || d.HourOfWeek[0][8] != 0 || d.PerHour.Max != 1 {
		t.Errorf("mid-hour window: %v %+v", d.HourOfWeek[0][8:10], d.PerHour)
	}
}

func TestDemandDurationBuckets(t *testing.T) {
	from, end := demandMonday, demandMonday.Add(24*time.Hour)
	at := from.Add(time.Hour)
	var jobs []store.JobRecord
	for _, s := range []float64{60, 61, 300, 3600, 3601, 7200} {
		jobs = append(jobs, demandJob(at, s))
	}
	other := demandJob(at, 900)
	other.Repo = "acme/api"
	jobs = append(jobs, other)
	d := Demand(jobs, nil, from, end)
	got := make([]int, len(d.Duration.Buckets))
	for i, b := range d.Duration.Buckets {
		got[i] = b.Jobs
	}
	// Edges are inclusive: 60 → ≤60, 61 and 300 → ≤300, 900 → ≤900, 3600 → ≤3600, the rest → +Inf.
	if want := []int{1, 2, 0, 1, 0, 0, 1, 2}; !slices.Equal(got, want) {
		t.Fatalf("buckets %v, want %v", got, want)
	}
	if last := d.Duration.Buckets[7]; last.LeS != nil || last.RunnerS != 10801 {
		t.Fatalf("last bucket %+v", last)
	}
	if len(d.Workflows) != 2 || d.Workflows[0].Repo != "acme/web" || d.Workflows[0].Jobs != 6 || d.Workflows[1].Repo != "acme/api" {
		t.Fatalf("workflows %+v", d.Workflows)
	}
	if want := (60 + 61 + 300 + 3600 + 3601 + 7200) / 3600.0; d.Workflows[0].RunnerHoursPerDay != want {
		t.Fatalf("runner h/day %v, want %v", d.Workflows[0].RunnerHoursPerDay, want)
	}
}

func TestDemandSlotHours(t *testing.T) {
	from, end := demandMonday, demandMonday.Add(48*time.Hour)
	online, busy := 4, 1
	samples := []WeightedSample{
		{JobSample: store.JobSample{MachineID: "build-1", T: from.Add(time.Hour), Online: &online, Busy: &busy}, RunnerSeconds: 1800},
		{JobSample: store.JobSample{MachineID: "build-2", T: from.Add(2 * time.Hour), Online: &online, Busy: &busy}, RunnerSeconds: 900},
		{JobSample: store.JobSample{MachineID: "build-1", T: from.Add(26 * time.Hour)}, RunnerSeconds: 900}, // no runner counts
	}
	d := Demand([]store.JobRecord{demandJob(from.Add(time.Hour), 60)}, samples, from, end)
	if d.Days[0].SlotHours == nil || *d.Days[0].SlotHours != 3 || d.Days[1].SlotHours != nil {
		t.Fatalf("slot hours %+v / %+v", d.Days[0].SlotHours, d.Days[1].SlotHours)
	}
}
