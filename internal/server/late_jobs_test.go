package server

import (
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/github"
)

// longRun puts a run on GitHub that began age ago and whose one job has run
// since, and makes the first full sync.
func longRun(t *testing.T, age time.Duration) (*queueEnv, *hubRun) {
	t.Helper()
	e := newQueueEnv(t, "acme/web")
	e.hub.byCreated = true
	began := e.t0.Add(-age)
	hr := e.hub.add("acme/web", 7, began, "in_progress", selfHosted, "in_progress")
	e.hub.edit(func() { hr.run.Started = &began })
	e.full()
	return e, hr
}

// next ends the run's job at at and queues the one that needed it. GitHub
// leaves the run in progress and does not move its updated_at for either.
func (h *queueHub) next(hr *hubRun, at time.Time) {
	h.edit(func() {
		hr.jobs[0].Status, hr.jobs[0].Conclusion, hr.jobs[0].Completed = "completed", "success", &at
		hr.jobs = append(hr.jobs, github.Job{ID: hr.run.ID*10 + 1, Attempt: 1, Name: "job-1", Status: "queued", Created: at, Started: &at, Labels: selfHosted})
	})
}

// A job that is queued when a job of five days ends (#686): the run was not
// started again and GitHub did not change it, and still its new job counts as
// waiting, at the first fast read after it.
func TestAJobAfterALongJobCounts(t *testing.T) {
	e, hr := longRun(t, 5*24*time.Hour)
	e.read(2 * time.Minute)
	if q := e.queue(); len(q.Waiting) != 0 || e.holds() != "" || e.hub.runReads("7") == 0 {
		t.Fatalf("the long job runs: waiting %+v, stops held: %q, %d requests for the run; want it read, none waiting", q.Waiting, e.holds(), e.hub.runReads("7"))
	}
	e.hub.next(hr, e.t0.Add(3*time.Minute))
	e.read(4 * time.Minute)
	if q := e.queue(); len(q.Waiting) != 1 || q.Waiting[0].ID != 71 || q.Waiting[0].EarlierRead {
		t.Fatalf("the next job is queued: waiting %+v, want that job, read by this read", q.Waiting)
	}
}

// While the jobs of such a run can't be read, it is an unread run and holds
// every stop (#686).
func TestAnOldRunInProgressHoldsStopsUntilRead(t *testing.T) {
	e, hr := longRun(t, 5*24*time.Hour)
	e.read(2 * time.Minute)
	e.hub.next(hr, e.t0.Add(3*time.Minute))
	e.hub.edit(func() { e.hub.fail = func(path string) bool { return strings.HasSuffix(path, "/jobs") } })
	e.read(4 * time.Minute)
	e.read(6 * time.Minute)
	if q := e.status().Queue; q.RunsUnread != 1 || e.holds() == "" {
		t.Fatalf("its jobs could not be read: %+v, stops held: %q; want one unread run and a hold", q, e.holds())
	}
}

// Runs that GitHub lists as open for good get no request: one queued for five
// days, and one in progress for longer than GitHub lets a run go on (#686).
func TestRunsOpenForGoodAreNotRead(t *testing.T) {
	e := newQueueEnv(t, "acme/web")
	e.hub.byCreated = true
	e.hub.add("acme/web", 8, e.t0.Add(-5*24*time.Hour), "queued", selfHosted, "queued")
	e.hub.add("acme/web", 9, e.t0.Add(-40*24*time.Hour), "in_progress", selfHosted, "in_progress")
	e.full()
	e.hub.edit(func() { e.hub.paths = nil })
	for i := 1; i <= 6; i++ {
		e.read(time.Duration(i) * 2 * time.Minute)
	}
	if n8, n9 := e.hub.runReads("8"), e.hub.runReads("9"); n8 != 0 || n9 != 0 {
		t.Errorf("six fast reads asked %d times for the run queued for 5 days and %d times for the one in progress for 40, want 0 and 0", n8, n9)
	}
	if q := e.queue(); len(q.Waiting) != 0 || e.status().Queue.RunsUnread != 0 || e.holds() != "" {
		t.Errorf("waiting %+v, unread runs %d, stops held: %q; want none", q.Waiting, e.status().Queue.RunsUnread, e.holds())
	}
}

// The other form GitHub shows for the job after a long job (#686): the run
// is listed as queued, and its updated_at is when the new job was queued.
func TestAJobQueuedInAnOldRunThatGitHubMovedCounts(t *testing.T) {
	for _, age := range []time.Duration{5 * 24 * time.Hour, 30 * 24 * time.Hour} {
		e, hr := longRun(t, age)
		e.read(2 * time.Minute)
		at := e.t0.Add(3 * time.Minute)
		e.hub.next(hr, at)
		e.hub.edit(func() { hr.run.Status, hr.run.Updated = "queued", at })
		e.read(4 * time.Minute)
		if q := e.queue(); len(q.Waiting) != 1 || q.Waiting[0].ID != 71 || q.Waiting[0].EarlierRead || e.holds() != "" {
			t.Errorf("a run of %s, queued and changed now: waiting %+v, stops held: %q; want its new job, read by this read", age, q.Waiting, e.holds())
		}
	}
}

// heldRun puts a run on GitHub whose one job was held age ago, for an approval
// or by its concurrency group, has a sync of then read it, and makes a full sync.
func heldRun(t *testing.T, age time.Duration, held string) (*queueEnv, *hubRun) {
	t.Helper()
	e := newQueueEnv(t, "acme/web")
	e.hub.byCreated = true
	hr := e.hub.add("acme/web", 7, e.t0.Add(-age), held, selfHosted, held)
	began := e.t0.Add(-age)
	if err := e.s.Store.UpsertPollRun(t.Context(), "acme/web", hr.run); err != nil {
		t.Fatal(err)
	}
	if err := e.s.Store.SavePollJobs(t.Context(), "acme/web", hr.run, hr.jobs, began); err != nil {
		t.Fatal(err)
	}
	e.full()
	e.read(2 * time.Minute)
	return e, hr
}

// A job that an approval lets go after days counts as waiting from then (#686).
// GitHub keeps its created_at, and here it does not move the run's updated_at.
func TestAJobLetGoAfterDaysCounts(t *testing.T) {
	for _, age := range []time.Duration{time.Hour, 5 * 24 * time.Hour} {
		for _, held := range []string{"waiting", "pending"} {
			for _, status := range []string{"queued", "in_progress"} {
				e, hr := heldRun(t, age, held)
				e.hub.edit(func() { hr.run.Status, hr.jobs[0].Status = status, "queued" })
				e.read(4 * time.Minute)
				let := e.t0.Add(4 * time.Minute)
				q := e.queue()
				if len(q.Ready) != 1 || q.Ready[0].ID != 70 || q.Ready[0].EarlierRead || !q.Ready[0].CreatedAt.Equal(let) || e.holds() != "" {
					t.Errorf("%s for %s, then %s: ready %+v, stops held: %q; want its job, waiting since %s", held, age, status, q.Ready, e.holds(), let)
				}
				now := e.s.Now()
				live, err := e.s.Store.OpenJobTotals(t.Context(), now.Add(-waitingHorizon), now)
				if err != nil || live.Waiting != 1 || live.OldestCreatedAt == nil || !live.OldestCreatedAt.Equal(let) {
					t.Errorf("%s for %s, then %s: totals %+v, %v; want one waiting since %s", held, age, status, live, err, let)
				}
				if sum, err := e.s.Store.QueuedSummary(t.Context(), now.Add(-waitingHorizon), "", ""); err != nil || sum.Jobs != 1 {
					t.Errorf("%s for %s, then %s: queued %+v, %v; want 1", held, age, status, sum, err)
				}
				// It still waits at the next read, and once it runs it counts as running.
				e.read(6 * time.Minute)
				if q := e.queue(); len(q.Ready) != 1 || !q.Ready[0].CreatedAt.Equal(let) {
					t.Errorf("%s for %s, then %s: ready %+v at the next read, want it since %s", held, age, status, q.Ready, let)
				}
				e.hub.start(hr, 0, e.t0.Add(7*time.Minute))
				e.read(8 * time.Minute)
				now = e.s.Now()
				if live, err := e.s.Store.OpenJobTotals(t.Context(), now.Add(-waitingHorizon), now); err != nil || live.Running != 1 || live.Waiting != 0 {
					t.Errorf("%s for %s, then %s, started: totals %+v, %v; want it running", held, age, status, live, err)
				}
			}
		}
	}
}

// A job held for days is not counted before it is let go, and while the jobs of
// a run that was let go can't be read, every stop is held (#686).
func TestARunLetGoHoldsStopsUntilRead(t *testing.T) {
	e, hr := heldRun(t, 5*24*time.Hour, "waiting")
	if q := e.queue(); len(q.Waiting) != 0 || e.holds() != "" {
		t.Fatalf("held: waiting %+v, stops held: %q; want none", q.Waiting, e.holds())
	}
	e.hub.edit(func() {
		hr.run.Status, hr.jobs[0].Status = "queued", "queued"
		e.hub.fail = func(path string) bool { return strings.HasSuffix(path, "/jobs") }
	})
	e.read(4 * time.Minute)
	if q := e.status().Queue; q.RunsUnread != 1 || e.holds() == "" {
		t.Fatalf("its jobs could not be read: %+v, stops held: %q; want one unread run and a hold", q, e.holds())
	}
}
