package server

import (
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/github"
)

// oldRun puts a run on GitHub that was created 5 days before t0 and finished
// then, and makes the first full sync.
func oldRun(t *testing.T) (*queueEnv, *hubRun) {
	t.Helper()
	e := newQueueEnv(t, "acme/web")
	e.hub.byCreated = true
	created := e.t0.Add(-5 * 24 * time.Hour)
	done := created.Add(10 * time.Minute)
	hr := e.hub.add("acme/web", 7, created, "completed", selfHosted, "completed")
	e.hub.edit(func() {
		hr.run.Conclusion, hr.run.Updated, hr.run.Started = "failure", done, &created
		hr.jobs[0].Conclusion, hr.jobs[0].Completed = "failure", &done
	})
	e.full()
	return e, hr
}

// rerun starts the run again at at, as GitHub shows it: created_at stays,
// run_started_at and the attempt move, and the job is a new one.
func (h *queueHub) rerun(hr *hubRun, at time.Time) {
	h.edit(func() {
		hr.run.Status, hr.run.Conclusion, hr.run.Attempt, hr.run.Updated, hr.run.Started = "queued", "", hr.run.Attempt+1, at, &at
		hr.jobs = []github.Job{{ID: hr.run.ID*10 + int64(hr.run.Attempt), Attempt: hr.run.Attempt, Name: "job-0", Status: "queued", Created: at, Started: &at, Labels: selfHosted}}
	})
}

// runReads counts the requests for the run with id or its jobs.
func (h *queueHub) runReads(id string) (n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, p := range h.paths {
		if strings.Contains(p, "/actions/runs/"+id) {
			n++
		}
	}
	return n
}

// A run created over 72 hours ago that is started again now (#653): the fast
// read lists it as queued and reads its jobs, so its job counts as waiting
// and no run is left unread without it being said. When it finishes, it
// leaves the figures.
func TestFastReadReadsAnOldRunStartedAgain(t *testing.T) {
	e, hr := oldRun(t)
	e.hub.rerun(hr, e.t0.Add(time.Minute))
	e.read(2 * time.Minute)
	if q := e.queue(); len(q.Waiting) != 1 || len(q.Ready) != 1 || q.Waiting[0].ID != 72 || q.Waiting[0].EarlierRead {
		t.Fatalf("the run was started again: waiting %+v, want its one new job, read by this read", q.Waiting)
	}
	if q := e.status().Queue; q.RunsUnread != 0 || e.holds() != "" {
		t.Fatalf("after the read: %+v, stops held: %q", q, e.holds())
	}
	done := e.t0.Add(3 * time.Minute)
	e.hub.edit(func() {
		hr.run.Status, hr.run.Conclusion, hr.run.Updated = "completed", "success", done
		hr.jobs[0].Status, hr.jobs[0].Conclusion, hr.jobs[0].Completed = "completed", "success", &done
	})
	e.read(4 * time.Minute)
	if q := e.queue(); len(q.Waiting) != 0 {
		t.Fatalf("the run finished: waiting %+v, want none", q.Waiting)
	}
}

// While its jobs are not read, the old run that was started again counts as
// unread, so no machine is stopped (#653).
func TestAnOldRunStartedAgainHoldsStopsUntilRead(t *testing.T) {
	e, hr := oldRun(t)
	e.hub.rerun(hr, e.t0.Add(time.Minute))
	e.hub.edit(func() { e.hub.fail = func(path string) bool { return strings.HasSuffix(path, "/jobs") } })
	e.read(2 * time.Minute)
	if q := e.status().Queue; q.RunsUnread != 1 || e.holds() == "" {
		t.Fatalf("its jobs could not be read: %+v, stops held: %q; want one unread run and a hold", q, e.holds())
	}
}

// The full sync does not list the old run (it lists by creation), but reads
// it once a fast read has stored it as open, and its job counts (#653).
func TestFullSyncReadsAnOldRunStartedAgain(t *testing.T) {
	e, hr := oldRun(t)
	e.hub.rerun(hr, e.t0.Add(time.Minute))
	// The fast read gets the lists and no job: GitHub fails those.
	e.hub.edit(func() { e.hub.fail = func(path string) bool { return strings.HasSuffix(path, "/jobs") } })
	e.read(2 * time.Minute)
	e.hub.edit(func() { e.hub.fail = nil })
	e.now = e.t0.Add(3 * time.Minute)
	e.full()
	if q := e.queue(); len(q.Waiting) != 1 || q.Waiting[0].ID != 72 {
		t.Fatalf("after a full sync: waiting %+v, want the run's new job", q.Waiting)
	}
	if q := e.status().Queue; q.RunsUnread != 0 {
		t.Fatalf("after a full sync: %+v, want no unread run", q)
	}
	// The fast reads after it go on reading the run: the job is not left as
	// one that only an earlier read saw.
	e.hub.edit(func() { e.hub.paths = nil })
	e.read(4 * time.Minute)
	if q := e.queue(); len(q.Waiting) != 1 || q.Waiting[0].EarlierRead || e.hub.runReads("7") == 0 || e.holds() != "" {
		t.Fatalf("the fast read after the full sync: waiting %+v, %d requests for the run, stops held: %q; want the job read by this read",
			q.Waiting, e.hub.runReads("7"), e.holds())
	}
}

// A run created 5 days ago that GitHub still shows as queued, and one that is
// in neither list, are not read again and again, and their jobs stay out of
// the figures (#653).
func TestOldRunsNotStartedAgainAreNotRead(t *testing.T) {
	e := newQueueEnv(t, "acme/web")
	e.hub.byCreated = true
	created := e.t0.Add(-5 * 24 * time.Hour)
	e.hub.add("acme/web", 8, created, "queued", selfHosted, "queued") // GitHub lists it as queued forever
	e.full()
	// In neither list: stored as open, and GitHub no longer has it in a list.
	if _, err := e.s.Store.DB.Exec(`INSERT INTO runs(id,repo,workflow_name,status,run_attempt,created_at,run_started_at,updated_at)
		VALUES (9,'acme/web','CI','queued',1,?,?,?)`, created.Unix(), created.Unix(), created.Unix()); err != nil {
		t.Fatal(err)
	}
	e.hub.edit(func() { e.hub.paths = nil })
	for i := 1; i <= 6; i++ {
		e.read(time.Duration(i) * 2 * time.Minute)
	}
	if n8, n9 := e.hub.runReads("8"), e.hub.runReads("9"); n8 != 0 || n9 != 0 {
		t.Errorf("six fast reads asked %d times for the run listed as queued and %d times for the one in neither list, want 0 and 0", n8, n9)
	}
	if q := e.queue(); len(q.Waiting) != 0 || e.status().Queue.RunsUnread != 0 {
		t.Errorf("waiting %+v, unread runs %d; want none of either", q.Waiting, e.status().Queue.RunsUnread)
	}
}
