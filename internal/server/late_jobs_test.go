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
