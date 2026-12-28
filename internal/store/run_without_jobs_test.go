package store

import (
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/github"
)

// The re-runs have the shape GitHub answers for a finished re-run of the failed
// jobs only: the jobs of the first attempt, then copies of those that passed and
// the one that ran again, all with the second attempt's number.
func TestRunWithoutJobs(t *testing.T) {
	began := time.Unix(1_800_000_000, 0).UTC()
	first := began.Add(-time.Hour)
	job := func(attempt int, created, started time.Time) github.Job {
		return github.Job{Attempt: attempt, Status: "completed", Created: created, Started: &started}
	}
	old, copied := job(1, first, first.Add(2*time.Second)), job(2, began.Add(2*time.Second), first.Add(2*time.Second))
	waits := job(2, began.Add(2*time.Second), began.Add(2*time.Second))
	waits.Status = "queued"
	noStart := waits
	noStart.Started = nil
	run := github.Run{Status: "queued", Attempt: 1, Created: began, Started: &began}
	again := github.Run{Status: "queued", Attempt: 2, Created: first, Started: &began}
	with := func(run github.Run, edit func(*github.Run)) github.Run { edit(&run); return run }

	for _, tc := range []struct {
		name string
		run  github.Run
		jobs []github.Job
		age  time.Duration
		want bool
	}{
		{"new", run, nil, 3 * time.Second, true},
		{"just under 10 minutes", run, nil, RunJobsWait - time.Second, true},
		{"10 minutes", run, nil, RunJobsWait, false},
		{"GitHub's clock is ahead", run, nil, -2 * time.Second, true},
		{"its jobs", run, []github.Job{old}, 3 * time.Second, false},
		{"its jobs without a start or an attempt", run, []github.Job{{Status: "queued", Created: began}}, 3 * time.Second, false},
		{"no attempt number", with(run, func(r *github.Run) { r.Attempt = 0 }), []github.Job{old}, 3 * time.Second, false},
		{"in progress", with(run, func(r *github.Run) { r.Status = "in_progress" }), nil, 3 * time.Second, true},
		{"finished", with(run, func(r *github.Run) { r.Status = "completed" }), nil, 3 * time.Second, false},
		{"no start time", with(run, func(r *github.Run) { r.Started = nil }), nil, 3 * time.Second, true},
		{"no time at all", with(run, func(r *github.Run) { r.Started, r.Created = nil, time.Time{} }), nil, time.Hour, true},
		{"again, nothing", again, nil, 3 * time.Second, true},
		{"again, the first attempt's jobs", again, []github.Job{old}, 3 * time.Second, true},
		{"again, copies too", again, []github.Job{old, copied}, 3 * time.Second, true},
		{"again, copies for 10 minutes", again, []github.Job{old, copied}, RunJobsWait, false},
		{"again, and the job that waits", again, []github.Job{old, copied, waits}, 3 * time.Second, false},
		{"again, a job without a start time", again, []github.Job{noStart}, 3 * time.Second, true},
		{"again, a job without an attempt", again, []github.Job{{Created: began, Started: &began}}, 3 * time.Second, true},
	} {
		if got := RunWithoutJobs(tc.run, tc.jobs, began.Add(tc.age)); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}
