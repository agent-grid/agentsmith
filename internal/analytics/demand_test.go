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

func durationJobs(d *api.JobDemand) int {
	n := 0
	for _, b := range d.Duration.Buckets {
		n += b.Jobs
	}
	return n
}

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
	endedBefore := demandJob(from.Add(-time.Hour), 600)
	kept := demandJob(at, 120)
	running := demandJob(end.Add(-30*time.Minute), -1)

	tests := []struct {
		name                 string
		jobs                 []store.JobRecord
		wantJobs, wantDurN   int
		wantMaxCC            int
		wantNil              bool
		wantFirstMinutesOver int
	}{
		{name: "none left", jobs: []store.JobRecord{cancelledQueued, skipped, copied, hosted, endedBefore}, wantNil: true},
		{name: "cancelled before pickup excluded", jobs: []store.JobRecord{cancelledQueued, kept}, wantJobs: 1, wantDurN: 1, wantMaxCC: 1},
		{name: "skipped excluded", jobs: []store.JobRecord{skipped, kept}, wantJobs: 1, wantDurN: 1, wantMaxCC: 1},
		{name: "running counts in concurrency, not duration", jobs: []store.JobRecord{kept, running}, wantJobs: 2, wantDurN: 1, wantMaxCC: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := Demand(tc.jobs, nil, from, end)
			if tc.wantNil {
				if d != nil {
					t.Fatalf("want nil, got %+v", d)
				}
				return
			}
			if d.Jobs != tc.wantJobs || durationJobs(d) != tc.wantDurN || d.Concurrency.Max != tc.wantMaxCC {
				t.Fatalf("jobs %d dur %d max %d, want %d %d %d", d.Jobs, durationJobs(d), d.Concurrency.Max, tc.wantJobs, tc.wantDurN, tc.wantMaxCC)
			}
		})
	}

	// The running job holds a runner from its start to end, inclusive.
	d := Demand([]store.JobRecord{running}, nil, from, end)
	if got := d.Concurrency.MinutesAt; !slices.Equal(got, []int{90, 31}) {
		t.Fatalf("minutes_at %v, want [90 31]", got)
	}
	// Not in duration, but its 30 min so far are runner time used.
	if d.Duration.P50S != nil || len(d.Workflows) != 0 || d.Days[0].Jobs != 1 || d.Days[0].RunnerHours != 0.5 {
		t.Fatalf("running job: duration %v, days %+v", d.Duration.P50S, d.Days)
	}
}

// When a job without completed_at stops running (SPEC §6, §3.1).
func TestDemandRunStop(t *testing.T) {
	from, end := demandMonday, demandMonday.Add(time.Hour)
	start := from.Add(10 * time.Minute)
	confirmed := start.Add(20 * time.Minute)

	unconfirmed := demandJob(start, -1)
	unconfirmed.Unconfirmed, unconfirmed.ConfirmedAt = true, &confirmed
	neverConfirmed := demandJob(start, -1)
	neverConfirmed.Unconfirmed = true
	idle := start.Add(30 * time.Minute)
	finished := unconfirmed
	finished.ProbablyFinishedAt = &idle
	gone := demandJob(start, -1) // MarkRunGone: completed, conclusion gone, no completed_at
	gone.Status, gone.Conclusion = "completed", "gone"
	running := demandJob(start, -1)

	tests := []struct {
		name        string
		job         store.JobRecord
		wantMinutes int // minutes counted as running
	}{
		{"unconfirmed runs to confirmed_at", unconfirmed, 20},
		{"probably finished runs until its runner went idle", finished, 30},
		{"never confirmed is not running", neverConfirmed, 0},
		{"gone is not running", gone, 0},
		{"running runs to the window's end, inclusive", running, 51},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := Demand([]store.JobRecord{tc.job}, nil, from, end)
			got := 0
			if len(d.Concurrency.MinutesAt) > 1 {
				got = d.Concurrency.MinutesAt[1]
			}
			// Each still counts as a job started, with no duration.
			if got != tc.wantMinutes || d.Jobs != 1 || durationJobs(d) != 0 {
				t.Fatalf("running minutes %d jobs %d durations %d, want %d 1 0", got, d.Jobs, durationJobs(d), tc.wantMinutes)
			}
		})
	}
}

// Jobs running when the window opens count from its start, in concurrency
// only; a job started at its first instant is a job started in it.
func TestDemandWindowEdges(t *testing.T) {
	from, end := demandMonday.Add(time.Hour), demandMonday.Add(2*time.Hour)
	acrossStart := demandJob(from.Add(-20*time.Minute), 30*60) // runs 10 min into the window
	endsAtStart := demandJob(from.Add(-20*time.Minute), 20*60) // completed_at == from
	atStart := demandJob(from, 60)
	runningAcross := demandJob(from.Add(-5*time.Hour), -1)

	d := Demand([]store.JobRecord{acrossStart, endsAtStart}, nil, from, end)
	if d == nil || d.Jobs != 0 || durationJobs(d) != 0 || d.Days[0].Jobs != 0 {
		t.Fatalf("a job started before the window counted as started in it: %+v", d)
	}
	if d.Concurrency.Max != 1 || !slices.Equal(d.Concurrency.MinutesAt, []int{51, 10}) {
		t.Fatalf("across the start: max %d minutes_at %v, want 1 [51 10]", d.Concurrency.Max, d.Concurrency.MinutesAt)
	}
	if Demand([]store.JobRecord{endsAtStart}, nil, from, end) != nil {
		t.Fatal("a job that ended as the window opened is in it")
	}
	d = Demand([]store.JobRecord{atStart, runningAcross}, nil, from, end)
	if d.Jobs != 1 || durationJobs(d) != 1 || *d.PerHour.Max != 1 || d.Concurrency.MinutesAt[2] != 1 || d.Concurrency.MinutesAt[1] != 60 {
		t.Fatalf("edges: jobs %d max %v minutes_at %v", d.Jobs, *d.PerHour.Max, d.Concurrency.MinutesAt)
	}
	if Demand([]store.JobRecord{demandJob(end.Add(time.Second), 60)}, nil, from, end) != nil {
		t.Fatal("a job started after the window is in it")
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
	cell := func(day, hour int) float64 { return *d.HourOfWeek[day][hour] }
	if got := cell(0, 9); got != 1.5 {
		t.Errorf("Mon 09 = %v, want 1.5 (3 jobs over 2 Mondays)", got)
	}
	if got := cell(4, 15); got != 1 {
		t.Errorf("Fri 15 = %v, want 1 (one Friday)", got)
	}
	if got := cell(6, 23); got != 1 {
		t.Errorf("Sun 23 = %v, want 1", got)
	}
	if got := cell(2, 3); got != 0 {
		t.Errorf("Wed 03 = %v, want 0 (occurred, no jobs)", got)
	}
	if *d.PerHour.Max != 2 || !d.PerHour.MaxAt.Equal(from.Add(9*time.Hour)) || *d.PerHour.P50 != 0 {
		t.Errorf("per_hour %+v", d.PerHour)
	}
	// The window ends on midnight: no empty date for the instant it ends.
	if len(d.Days) != 10 || d.Days[0].Date != "2026-01-05" || d.Days[9].Date != "2026-01-14" || d.Days[9].Partial || d.Days[0].Jobs != 2 || d.Days[0].SlotHours != nil {
		t.Errorf("days %+v", d.Days)
	}

	// A window that starts mid-hour leaves its partial first hour out, and
	// slots it never covered are null, not 0.
	d = Demand(jobs[:1], nil, from.Add(8*time.Hour+30*time.Minute), from.Add(10*time.Hour))
	if d.HourOfWeek[0][9] == nil || *d.HourOfWeek[0][9] != 1 || d.HourOfWeek[0][8] != nil || d.HourOfWeek[3][9] != nil || *d.PerHour.Max != 1 {
		t.Errorf("mid-hour window: %v %v %+v", d.HourOfWeek[0][8], d.HourOfWeek[0][9], d.PerHour)
	}
}

// A window with no full hour has no per-hour numbers: null, never 0.
func TestDemandNoFullHour(t *testing.T) {
	from := demandMonday.Add(10*time.Hour + 20*time.Minute)
	d := Demand([]store.JobRecord{demandJob(from.Add(5*time.Minute), 60)}, nil, from, from.Add(time.Hour))
	ph := d.PerHour
	if d.Jobs != 1 || ph.P50 != nil || ph.P90 != nil || ph.Max != nil || ph.MaxAt != nil {
		t.Fatalf("per_hour %+v, want all null", ph)
	}
	for day := range d.HourOfWeek {
		for hour, v := range d.HourOfWeek[day] {
			if v != nil {
				t.Fatalf("hour_of_week[%d][%d] = %v, want null", day, hour, *v)
			}
		}
	}
	// Full hours with no job: max 0, and no busiest hour to point at.
	d = Demand([]store.JobRecord{demandJob(demandMonday.Add(30*time.Minute), 60)}, nil, demandMonday.Add(20*time.Minute), demandMonday.Add(2*time.Hour+10*time.Minute))
	if *d.PerHour.Max != 0 || d.PerHour.MaxAt != nil || d.Concurrency.MinutesAt == nil {
		t.Fatalf("empty full hours: %+v", d.PerHour)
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

func TestDemandDays(t *testing.T) {
	from, end := demandMonday.Add(6*time.Hour), demandMonday.Add(48*time.Hour+6*time.Hour)
	online, zero, busy := 4, 0, 1
	sample := func(id string, t time.Time, on *int, seconds float64) WeightedSample {
		return WeightedSample{JobSample: store.JobSample{MachineID: id, T: t, Online: on, Busy: &busy}, RunnerSeconds: seconds}
	}
	samples := []WeightedSample{
		sample("build-1", demandMonday.Add(7*time.Hour), &online, 1800),
		sample("build-2", demandMonday.Add(8*time.Hour), &online, 900),
		// Spans midnight: 15 min on Monday, 15 min on Tuesday.
		sample("build-1", demandMonday.Add(24*time.Hour+15*time.Minute), &online, 1800),
		// Wednesday: sampled, no runner online.
		sample("build-1", demandMonday.Add(50*time.Hour), &zero, 1800),
		// No runner counts: not a slot sample.
		{JobSample: store.JobSample{MachineID: "build-2", T: demandMonday.Add(26 * time.Hour)}, RunnerSeconds: 900},
		// Drained throughout (no span): covers nothing.
		sample("build-2", demandMonday.Add(27*time.Hour), &online, 0),
	}
	d := Demand([]store.JobRecord{demandJob(from.Add(time.Hour), 60)}, samples, from, end)
	if len(d.Days) != 3 || !d.Days[0].Partial || d.Days[1].Partial || !d.Days[2].Partial {
		t.Fatalf("partial days: %+v", d.Days)
	}
	slot := func(i int) float64 {
		if d.Days[i].SlotHours == nil {
			return -1
		}
		return *d.Days[i].SlotHours
	}
	if slot(0) != 4 || slot(1) != 1 || slot(2) != 0 {
		t.Fatalf("slot hours %v %v %v, want 4 (3 + 1 before midnight) 1 (after midnight) 0 (sampled, none online)", slot(0), slot(1), slot(2))
	}
	d = Demand([]store.JobRecord{demandJob(from.Add(time.Hour), 60)}, samples[4:], from, end)
	if d.Days[1].SlotHours != nil {
		t.Fatalf("no runner counts or a drained sample gave slot hours %v", *d.Days[1].SlotHours)
	}
}

// days[].runner_hours is the time fleet jobs ran inside the window on each
// date, by the running rule: running jobs and jobs from before the window
// count, clipped; a gone or never-confirmed job adds nothing.
func TestDemandDaysRunnerHours(t *testing.T) {
	from, end := demandMonday.Add(23*time.Hour), demandMonday.Add(25*time.Hour) // Mon 23:00 to Tue 01:00
	gone := demandJob(from.Add(10*time.Minute), -1)
	gone.Status, gone.Conclusion = "completed", "gone"
	jobs := []store.JobRecord{
		demandJob(from.Add(-30*time.Minute), 3600), // 30 min inside, on Monday
		demandJob(from.Add(45*time.Minute), 30*60), // 15 min Monday, 15 min Tuesday
		demandJob(end.Add(-30*time.Minute), -1),    // running: 30 min on Tuesday
		gone,
	}
	d := Demand(jobs, nil, from, end)
	if len(d.Days) != 2 {
		t.Fatalf("days %+v", d.Days)
	}
	if mon, tue := d.Days[0].RunnerHours, d.Days[1].RunnerHours; mon != 0.75 || tue != 0.75 {
		t.Fatalf("runner hours Mon %v Tue %v, want 0.75 and 0.75", mon, tue)
	}
	if d.Days[0].Jobs != 2 || d.Days[1].Jobs != 1 || d.Jobs != 3 {
		t.Fatalf("jobs started: %+v", d.Days)
	}
}
