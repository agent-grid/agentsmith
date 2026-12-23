package store

import (
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/github"
)

// A completed job without a runner never ran (#559): GitHub sends started_at
// = created_at for it, which is no start. Its queue time is the whole time to
// its completion, never 0, and it has no duration. One that did get a runner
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
	idZero, failed, atOnce, ran, equal := job(11, "cancelled", 0, 600), job(12, "failure", 0, 200), job(13, "cancelled", 0, 0), job(14, "cancelled", 20, 60), job(15, "success", 0, 90)
	idZero.RunnerID = &zero
	ran.RunnerID, ran.RunnerName = &runner, "runner-1"
	equal.RunnerID, equal.RunnerName = &runner, "runner-1" // picked up within its first second
	if err := st.SavePollJobs(ctx, "acme/web", run, []github.Job{idZero, failed, atOnce, ran, equal}, *at(700)); err != nil {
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
	check(12, true, true, f(200), nil)
	check(13, true, true, nil, nil) // never waited: no queue time, not 0
	check(14, false, false, f(20), f(40))
	check(15, false, false, f(0), f(90))

	// Rows already stored get the same answer: nothing is rewritten.
	if _, err := st.DB.ExecContext(ctx, `UPDATE jobs SET runner_id=0 WHERE id=12`); err != nil {
		t.Fatal(err)
	}
	check(12, true, true, f(200), nil)
	starts, err := st.JobStarts(ctx, created, created.Add(time.Hour), time.Hour)
	if err != nil || starts[0] != 2 {
		t.Fatalf("starts %v %v, want the 2 jobs that ran", starts, err)
	}
}

// Why a waiting job was cancelled, from the runs stored around it: a later
// run of the same repo, workflow and branch, created within 240 s of the
// last update of the job's run, with another commit or with the same one.
func TestCancelledWaitingNewerRun(t *testing.T) {
	ctx := t.Context()
	base := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	const updated = 600
	type newer struct {
		workflow     int64
		repo, branch string
		sha          string
		created      int
	}
	for name, c := range map[string]struct {
		runs []newer
		want NewerRun
	}{
		"none":                         {nil, NewerRunNone},
		"another commit":               {[]newer{{7, "acme/web", "feat/a", "bbb", 599}}, NewerRunOtherCommit},
		"same commit":                  {[]newer{{7, "acme/web", "feat/a", "aaa", 599}}, NewerRunSameCommit},
		"both":                         {[]newer{{7, "acme/web", "feat/a", "bbb", 500}, {7, "acme/web", "feat/a", "aaa", 599}}, NewerRunOtherCommit},
		"240 s before the update":      {[]newer{{7, "acme/web", "feat/a", "bbb", updated - 240}}, NewerRunOtherCommit},
		"241 s before the update":      {[]newer{{7, "acme/web", "feat/a", "bbb", updated - 241}}, NewerRunNone},
		"240 s after the update":       {[]newer{{7, "acme/web", "feat/a", "bbb", updated + 240}}, NewerRunOtherCommit},
		"241 s after the update":       {[]newer{{7, "acme/web", "feat/a", "bbb", updated + 241}}, NewerRunNone},
		"another branch":               {[]newer{{7, "acme/web", "feat/b", "bbb", 599}}, NewerRunNone},
		"another workflow":             {[]newer{{8, "acme/web", "feat/a", "bbb", 599}}, NewerRunNone},
		"another repo":                 {[]newer{{7, "acme/api", "feat/a", "bbb", 599}}, NewerRunNone},
		"an earlier run":               {[]newer{{7, "acme/web", "feat/a", "bbb", -5}}, NewerRunNone},
		"a later run, no commit known": {[]newer{{7, "acme/web", "feat/a", "", 599}}, NewerRunNone},
	} {
		t.Run(name, func(t *testing.T) {
			st, err := Open(Memory)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			at := func(s int) time.Time { return base.Add(time.Duration(s) * time.Second) }
			created, cancelled := at(0), at(598)
			run := github.Run{ID: 100, WorkflowID: new(int64(7)), Name: "CI", Event: "push", Branch: "feat/a", SHA: "aaa", Created: created, Updated: at(updated), Status: "completed", Conclusion: "cancelled", Attempt: 1}
			if err := st.UpsertPollRun(ctx, "acme/web", run); err != nil {
				t.Fatal(err)
			}
			for i, n := range c.runs {
				if err := st.UpsertPollRun(ctx, n.repo, github.Run{ID: 101 + int64(i), WorkflowID: &n.workflow, Name: "CI", Event: "push", Branch: n.branch, SHA: n.sha,
					Created: at(n.created), Updated: at(n.created), Status: "queued", Attempt: 1}); err != nil {
					t.Fatal(err)
				}
			}
			waiting := github.Job{ID: 1, Name: "test", Status: "completed", Conclusion: "cancelled", Created: created, Started: &created, Completed: &cancelled}
			runner := int64(100)
			ran := waiting
			ran.ID, ran.RunnerID, ran.RunnerName = 2, &runner, "runner-1"
			if err := st.SavePollJobs(ctx, "acme/web", run, []github.Job{waiting, ran}, at(updated)); err != nil {
				t.Fatal(err)
			}
			jobs, err := st.QueryJobs(ctx, JobQuery{})
			if err != nil || len(jobs) != 2 {
				t.Fatalf("%+v %v", jobs, err)
			}
			for _, j := range jobs {
				if want := map[int64]NewerRun{1: c.want, 2: NewerRunNone}[j.ID]; j.NewerRun != want {
					t.Errorf("job %d: newer run %v, want %v", j.ID, j.NewerRun, want)
				}
			}
		})
	}
}
