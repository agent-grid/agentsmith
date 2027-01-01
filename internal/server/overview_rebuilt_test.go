package server

import (
	"math"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// Buckets from before the kept measurements get what the job records say,
// in fields of their own. Measured buckets and later gaps are untouched.
func TestOverviewRebuiltFromJobs(t *testing.T) {
	s := jobTestServer(t, false)
	st, now := s.Store, s.Now().Truncate(time.Hour)
	s.Now = func() time.Time { return now }
	connectGitHub(t, st)
	if _, err := st.DB.Exec(`INSERT INTO machines(id,display_name,os,created_at) VALUES ('build-1','Build','linux',0)`); err != nil {
		t.Fatal(err)
	}
	// Recording began at rec; h is two hours earlier, both long archived.
	rec := now.Add(-20 * 24 * time.Hour)
	h := rec.Add(-2 * time.Hour)
	at := func(min int) time.Time { return h.Add(time.Duration(min) * time.Minute) }
	overviewSample(t, st, "build-1", rec.Add(time.Minute), 2, 1, 10)
	if err := st.AddQueueSample(t.Context(), store.QueueSample{T: rec.Add(time.Minute), Waiting: 4}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Janitor(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	chartJob(t, st, 1, "acme/web", "fleet", at(-10), at(-5), at(15))                                     // 15 min of the first hour
	chartJob(t, st, 2, "acme/api", "fleet", at(10), at(30), at(90))                                      // 30 min of each, waited 20 min
	chartJob(t, st, 3, "acme/web", "fleet", at(20), at(25), at(40))                                      // waited 5 min beside job 2
	chartJob(t, st, 4, "acme/web", "hosted", at(0), at(0), at(60))                                       // not ours
	chartJob(t, st, 5, "acme/web", "fleet", at(61).Add(time.Second), at(61).Add(50*time.Second), at(63)) // between two looks
	chartJob(t, st, 6, "acme/web", "fleet", at(70), at(150), at(170))                                    // still waiting at rec

	// Neither held a runner: a re-run's copy of job 2, and one cancelled in the
	// queue, which waited all the same.
	chartJob(t, st, 7, "acme/web", "fleet", at(95), at(30), at(100))
	chartJob(t, st, 8, "acme/web", "fleet", at(100), at(100), at(118))
	if _, err := st.DB.Exec(`UPDATE jobs SET run_attempt = 2 WHERE id = 7; UPDATE jobs SET runner_name = '', conclusion = 'cancelled' WHERE id = 8`); err != nil {
		t.Fatal(err)
	}

	get := func(from, to time.Time, f runnerFilter, repos ...string) []api.OverviewPt {
		t.Helper()
		ov, err := s.computeOverviewScoped(t.Context(), newOverviewWindow("custom", from, to, now), f, repos...)
		if err != nil {
			t.Fatal(err)
		}
		return ov.Timeseries
	}
	check := func(name string, p api.OverviewPt, busy float64, waiting int, oldest float64) {
		t.Helper()
		f := p.FromJobs
		if f == nil || f.BusyRunners == nil || math.Abs(*f.BusyRunners-busy) > 1e-9 || f.WaitingJobs == nil || *f.WaitingJobs != waiting || deref(f.WaitingOldestS) != oldest {
			t.Errorf("%s: %+v, want %v busy, %d waiting, %v s", name, f, busy, waiting, oldest)
		}
		if p.BusyRunners != nil || p.OnlineRunners != nil || p.WaitingJobs != nil || p.WaitingOldestS != nil {
			t.Errorf("%s: an estimate in a measured field: %+v", name, p)
		}
	}
	pts := get(h.Add(-2*time.Hour), rec.Add(3*time.Hour), runnerFilter{})
	if len(pts) != 7 || pts[0].FromJobs != nil {
		t.Fatalf("%d buckets, before job history: %+v", len(pts), pts[0].FromJobs)
	}
	check("before", pts[1], 5.0/60, 1, 240)
	check("first hour", pts[2], (15.0+30+15)/60, 2, 19*60)
	check("second hour", pts[3], 30.0/60+70.0/3600, 2, 49*60)
	if p := pts[4]; p.FromJobs != nil || deref(p.BusyRunners) != 1.0 || *p.WaitingJobs != 4 {
		t.Errorf("recorded hour: %+v", p)
	}
	if p := pts[5]; p.FromJobs != nil || p.BusyRunners != nil {
		t.Errorf("a gap after recording began was filled: %+v", p)
	}

	// A selection that ends before recording sees the wait still open there.
	check("zoomed", get(h.Add(time.Hour), rec, runnerFilter{})[0], 30.0/60+70.0/3600, 2, 49*60)
	// Waiting jobs follow a project filter, the runners stay fleet-wide.
	check("acme/web", get(h, rec, runnerFilter{}, "acme/web")[0], 1, 1, 4*60)
	// A project without jobs hides the waits only.
	if f := get(h, rec, runnerFilter{}, "acme/new")[0].FromJobs; f == nil || f.BusyRunners == nil || math.Abs(*f.BusyRunners-1) > 1e-9 || f.WaitingJobs != nil {
		t.Errorf("a project without jobs: %+v", f)
	}
	// The fleet's past jobs say nothing about the runners in a filter.
	if f := get(h, rec, runnerFilter{labels: []string{"linux"}})[0].FromJobs; f == nil || f.BusyRunners != nil || f.WaitingJobs == nil || *f.WaitingJobs != 2 {
		t.Errorf("under a runner filter: %+v", f)
	}
	// Queue reads that began an hour earlier end the rebuilt waits there.
	if _, err := st.DB.Exec(`INSERT INTO queue_hours(hour,waiting,idle_cant_take,projects) VALUES (?,3,0,'[]')`, at(60).Unix()); err != nil {
		t.Fatal(err)
	}
	if p := get(h, rec, runnerFilter{})[1]; p.WaitingJobs == nil || *p.WaitingJobs != 3 || p.FromJobs == nil || p.FromJobs.BusyRunners == nil || p.FromJobs.WaitingJobs != nil {
		t.Errorf("only the queue was read: %+v", p)
	}
}

// The same hour both ways: samples every 10 s and queue reads every minute
// against the job records they came from.
func TestOverviewRebuiltAgreesWithRecorded(t *testing.T) {
	s := jobTestServer(t, false)
	st, now := s.Store, s.Now().Truncate(time.Hour)
	s.Now = func() time.Time { return now }
	connectGitHub(t, st)
	if _, err := st.DB.Exec(`INSERT INTO machines(id,display_name,os,created_at) VALUES ('build-1','Build','linux',0)`); err != nil {
		t.Fatal(err)
	}
	from := now.Add(-6 * time.Hour)
	type run struct{ created, start, end time.Time }
	var runs []run
	for i := range 90 {
		c := from.Add(time.Duration(i*227) * time.Second)
		start := c.Add(time.Duration(7+(i*53)%190) * time.Second)
		runs = append(runs, run{c, start, start.Add(time.Duration(40+(i*211)%1100) * time.Second)})
		chartJob(t, st, i+1, "acme/web", "fleet", runs[i].created, runs[i].start, runs[i].end)
	}
	count := func(at time.Time, a, b func(run) time.Time) (n int) {
		for _, r := range runs {
			if !a(r).After(at) && b(r).After(at) {
				n++
			}
		}
		return n
	}
	created, start, end := func(r run) time.Time { return r.created }, func(r run) time.Time { return r.start }, func(r run) time.Time { return r.end }
	for at := from; at.Before(now); at = at.Add(10 * time.Second) {
		overviewSample(t, st, "build-1", at, 12, count(at, start, end), 50)
	}
	for at := from.Add(20 * time.Second); at.Before(now); at = at.Add(time.Minute) {
		if err := st.AddQueueSample(t.Context(), store.QueueSample{T: at, Waiting: count(at, created, start)}, nil); err != nil {
			t.Fatal(err)
		}
	}
	w := newOverviewWindow("24h", from, now, now)
	w.bucket = time.Hour
	ov, err := s.computeOverviewScoped(t.Context(), w, runnerFilter{})
	if err != nil {
		t.Fatal(err)
	}
	pts := ov.Timeseries
	spans, err := st.FleetJobSpans(t.Context(), from, now)
	if err != nil {
		t.Fatal(err)
	}
	records, err := st.QueryJobs(t.Context(), store.JobQuery{From: from, To: now})
	if err != nil {
		t.Fatal(err)
	}
	waits, err := st.Waits(t.Context(), records, from, now, store.JobQuery{})
	if err != nil {
		t.Fatal(err)
	}
	busy := averageSpans(pts, spans, w.bucket, now)
	rebuiltQueue(pts, waits, w.bucket, now)
	for i, p := range pts {
		t.Logf("%s busy: recorded %.3f, rebuilt %.3f; waiting: recorded %d, rebuilt %d", p.T.Format("15:04"), *p.BusyRunners, busy[i], *p.WaitingJobs, *p.FromJobs.WaitingJobs)
		if math.Abs(*p.BusyRunners-busy[i]) > 0.05 {
			t.Errorf("busy differs: recorded %v, rebuilt %v", *p.BusyRunners, busy[i])
		}
		if d := *p.WaitingJobs - *p.FromJobs.WaitingJobs; d < -1 || d > 1 {
			t.Errorf("waiting differs: recorded %d, rebuilt %d", *p.WaitingJobs, *p.FromJobs.WaitingJobs)
		}
	}
}
