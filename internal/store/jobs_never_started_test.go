package store

import (
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/github"
)

// A completed job without a runner never ran (#559): GitHub sends started_at
// = created_at for it, which is no start, and it has no duration. Cancelled,
// its queue time is the whole time to the cancel, never 0; with any other
// conclusion it has none. One that did get a runner
// keeps its start, its queue time and its duration.
func TestNeverStartedJobTimes(t *testing.T) {
	ctx := t.Context()
	st, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	created := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	at := func(s int) *time.Time { v := created.Add(time.Duration(s) * time.Second); return &v }
	zero, runner := int64(0), int64(100)
	selfHosted := []string{"self-hosted", "linux"}
	run := github.Run{ID: 1, WorkflowID: new(int64(7)), Name: "CI", Event: "push", Branch: "main", SHA: "aaa", Created: created, Updated: *at(600), Status: "completed", Conclusion: "cancelled", Attempt: 1}
	if err := st.UpsertPollRun(ctx, "acme/web", run); err != nil {
		t.Fatal(err)
	}
	job := func(id int64, conclusion string, started, completed int) github.Job {
		return github.Job{ID: id, Attempt: 1, Name: "test", Status: "completed", Conclusion: conclusion, Created: created,
			Started: at(started), Completed: at(completed), Labels: selfHosted}
	}
	// A check made through the Checks API: a success without a runner.
	passed, backwards := job(16, "success", 0, 600), job(17, "cancelled", 0, -5)
	idZero, failed, atOnce, ran, equal := job(11, "cancelled", 0, 600), job(12, "failure", 0, 200), job(13, "cancelled", 0, 0), job(14, "cancelled", 20, 60), job(15, "success", 0, 90)
	idZero.RunnerID = &zero
	ran.RunnerID, ran.RunnerName = &runner, "runner-1"
	equal.RunnerID, equal.RunnerName = &runner, "runner-1" // picked up within its first second
	if err := st.SavePollJobs(ctx, "acme/web", run, []github.Job{idZero, failed, atOnce, ran, equal, passed, backwards}, *at(700)); err != nil {
		t.Fatal(err)
	}
	f := func(v float64) *float64 { return &v }
	check := func(id int64, never, fleetWait bool, queue, duration *float64) {
		t.Helper()
		jobs, err := st.QueryJobs(ctx, JobQuery{ID: id, Limit: 1})
		if err != nil || len(jobs) != 1 {
			t.Fatalf("%+v %v", jobs, err)
		}
		j := jobs[0]
		same := func(a, b *float64) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
		if j.NeverStarted() != never || (j.StartedAt == nil) != never || j.AsksSelfHosted != fleetWait || !same(j.QueueS, queue) || !same(j.DurationS, duration) {
			t.Errorf("job %d: never started %v, started_at %v, asks self-hosted %v, queue_s %v, duration_s %v", id, j.NeverStarted(), j.StartedAt, j.AsksSelfHosted, j.QueueS, j.DurationS)
		}
	}
	check(11, true, true, f(600), nil)
	check(12, true, true, nil, nil)
	check(16, true, true, nil, nil)
	check(17, true, true, nil, nil) // GitHub can send an end before the creation
	check(13, true, true, nil, nil) // never waited: no queue time, not 0
	check(14, false, false, f(20), f(40))
	check(15, false, false, f(0), f(90))

	// Rows already stored get the same answer: nothing is rewritten.
	if _, err := st.DB.ExecContext(ctx, `UPDATE jobs SET runner_id=0 WHERE id=12`); err != nil {
		t.Fatal(err)
	}
	check(12, true, true, nil, nil)
	starts, err := st.JobStarts(ctx, created, created.Add(time.Hour), time.Hour)
	if err != nil || starts[0] != 2 {
		t.Fatalf("starts %v %v, want the 2 jobs that ran", starts, err)
	}
}

// Whether a newer run replaced a job cancelled while it waited: one of the same
// repo, branch, workflow name and event, created after the job's run and at
// most 60 s after the job completed, however long the cancel took. The run's
// last update, long after (a re-run), says nothing.
func TestCancelledWaitingSuperseded(t *testing.T) {
	ctx := t.Context()
	base := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	const done = 598
	type newer struct {
		id                                 int64
		workflow, event, repo, branch, sha string
		created                            int
	}
	for name, c := range map[string]struct {
		run  newer
		want bool
	}{
		"another commit":            {newer{7, "CI", "push", "acme/web", "feat/a", "bbb", done - 1}, true},
		"the same commit":           {newer{7, "CI", "push", "acme/web", "feat/a", "aaa", done - 1}, true},
		"a cancel of 10 minutes":    {newer{7, "CI", "push", "acme/web", "feat/a", "bbb", 1}, true},
		"60 s after":                {newer{7, "CI", "push", "acme/web", "feat/a", "bbb", done + 60}, true},
		"61 s after":                {newer{7, "CI", "push", "acme/web", "feat/a", "bbb", done + 61}, false},
		"created with the run":      {newer{7, "CI", "push", "acme/web", "feat/a", "bbb", 0}, false},
		"an earlier run":            {newer{7, "CI", "push", "acme/web", "feat/a", "bbb", -5}, false},
		"another event":             {newer{7, "CI", "pull_request", "acme/web", "feat/a", "bbb", done}, false},
		"another branch":            {newer{7, "CI", "push", "acme/web", "feat/b", "bbb", done}, false},
		"no branch":                 {newer{7, "CI", "push", "acme/web", "", "bbb", done}, false},
		"another workflow":          {newer{8, "Lint", "push", "acme/web", "feat/a", "bbb", done}, false},
		"the workflow's name again": {newer{8, "CI", "push", "acme/web", "feat/a", "bbb", done}, true},
		"another repo":              {newer{7, "CI", "push", "acme/api", "feat/a", "bbb", done}, false},
	} {
		t.Run(name, func(t *testing.T) {
			st, err := Open(Memory)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			at := func(s int) time.Time { return base.Add(time.Duration(s) * time.Second) }
			created, cancelled, updated := at(0), at(done), at(5000)
			branch := "feat/a"
			if c.run.branch == "" {
				branch = "" // neither run has one
			}
			run := github.Run{ID: 100, WorkflowID: new(int64(7)), Name: "CI", Event: "push", Branch: branch, SHA: "aaa", Created: created, Updated: updated, Status: "completed", Conclusion: "cancelled", Attempt: 2}
			n := c.run
			if err := st.UpsertPollRun(ctx, "acme/web", run); err != nil {
				t.Fatal(err)
			}
			if err := st.UpsertPollRun(ctx, n.repo, github.Run{ID: 101, WorkflowID: &n.id, Name: n.workflow, Event: n.event, Branch: n.branch, SHA: n.sha,
				Created: at(n.created), Updated: at(n.created), Status: "queued", Attempt: 1}); err != nil {
				t.Fatal(err)
			}
			waiting := github.Job{ID: 1, Attempt: 1, Name: "test", Status: "completed", Conclusion: "cancelled", Created: created, Started: &created, Completed: &cancelled}
			runner := int64(100)
			ran, copied := waiting, waiting
			ran.ID, ran.RunnerID, ran.RunnerName = 2, &runner, "runner-1"
			copied.ID, copied.Attempt, copied.Created = 3, 2, at(4000) // GitHub's copy of it in the re-run
			if err := st.SavePollJobs(ctx, "acme/web", run, []github.Job{waiting, ran, copied}, updated); err != nil {
				t.Fatal(err)
			}
			jobs, err := st.QueryJobs(ctx, JobQuery{})
			if err != nil || len(jobs) != 2 {
				t.Fatalf("%+v %v, want the two jobs without the copy", jobs, err)
			}
			for _, j := range jobs {
				if want := c.want && j.ID == 1; j.Superseded != want {
					t.Errorf("job %d: superseded %v, want %v", j.ID, j.Superseded, want)
				}
			}
		})
	}
}
