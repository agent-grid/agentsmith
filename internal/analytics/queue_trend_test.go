package analytics

import (
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// The daily queue trend (SPEC.md §5.2): UTC days, the queue tile's waits by
// the day they ended, gaps for days
// without jobs, partial first and last days, and starts passed in by start
// day (Store.FleetStartsByDay).
func TestQueueTrend(t *testing.T) {
	now := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)
	from := now.Add(-3 * 24 * time.Hour) // Nov 27 15:00: a partial first day
	job := func(created time.Time, queue float64, ranOn, conclusion string, started bool) store.JobRecord {
		j := store.JobRecord{}
		j.CreatedAt, j.RanOn, j.Conclusion = created, ranOn, conclusion
		if started {
			s := created.Add(time.Duration(queue) * time.Second)
			j.StartedAt, j.QueueS = &s, &queue
		}
		return j
	}
	nov := func(d, h int) time.Time { return time.Date(2026, 11, d, h, 0, 0, 0, time.UTC) }
	var records []store.JobRecord
	for i := 1; i <= 100; i++ { // Nov 27: 1..100 s
		records = append(records, job(nov(27, 20), float64(i), api.RanOnFleet, "success", true))
	}
	records = append(records,
		job(nov(29, 9), 600, api.RanOnHosted, "success", true), // not fleet: no queue, but it started
		job(nov(29, 10), 900, api.RanOnFleet, "skipped", true), // skipped: nothing
		job(nov(29, 11), 0, api.RanOnFleet, "", false),         // not started: nothing
		job(nov(29, 23), 4000, api.RanOnFleet, "", true),       // created the day before: today's wait
	)
	// Fleet starts by start day, as the store counts them: Nov 27 has its
	// 100 plus one created the day before; Nov 29 none (the hosted job is
	// not fleet); today one.
	starts := map[int]int{0: 101, 3: 1}
	got := QueueTrend(waitsOf(records), starts, from, now)
	if len(got) != 4 {
		t.Fatalf("%d days, want 4 (Nov 27 to 30)", len(got))
	}
	d27, d28, d29, d30 := got[0], got[1], got[2], got[3]
	if d27.Day != "2026-11-27" || !d27.Partial || d27.N != 100 || d27.JobsStarted != 101 {
		t.Fatalf("Nov 27: %+v", d27)
	}
	if *d27.P50S != 50.5 || *d27.P95S != 95.05 || *d27.P99S != 99.01 {
		t.Fatalf("Nov 27 percentiles: %v %v %v", *d27.P50S, *d27.P95S, *d27.P99S)
	}
	if d28.N != 0 || d28.P50S != nil || d28.P95S != nil || d28.P99S != nil || d28.Partial || d28.JobsStarted != 0 {
		t.Fatalf("Nov 28, no jobs: a gap, not 0: %+v", d28)
	}
	if d29.N != 0 || d29.P50S != nil || d29.JobsStarted != 0 {
		t.Fatalf("Nov 29: only a hosted job started (not fleet): %+v", d29)
	}
	if !d30.Partial || d30.N != 1 || *d30.P99S != 4000 {
		t.Fatalf("today: %+v", d30)
	}
	// A window starting at midnight has a whole first day.
	if got := QueueTrend(nil, nil, nov(27, 0), now); got[0].Partial || len(got) != 4 {
		t.Fatalf("midnight start: %+v", got)
	}
}

// waitsOf is the wait set of jobs (JobRecord.Wait).
func waitsOf(jobs []store.JobRecord) []store.Wait {
	var out []store.Wait
	for i := range jobs {
		if w, ok := jobs[i].Wait(); ok {
			out = append(out, w)
		}
	}
	return out
}
