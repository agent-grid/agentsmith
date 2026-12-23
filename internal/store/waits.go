package store

import (
	"context"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// Wait is one job of the wait set: how long it waited for one of the
// operator's own runners, and when that wait ended.
type Wait struct {
	Job     *JobRecord
	Seconds float64
	Ended   time.Time
}

// Wait is the one rule for which jobs count in a wait figure (SPEC.md §6
// "Which waits count"). In: a job that started on one of the operator's own
// runners, with or without an agent, whether or not it has finished; and a
// job cancelled before a runner took it, unless its labels name a runner
// that is not the operator's. Out: every other job, among them one still
// waiting, one cancelled the second it was created, one that ran on GitHub's
// or a third party's runner, a re-run copy and a skipped job.
func (r *JobRecord) Wait() (Wait, bool) {
	if !r.Counted() || r.QueueS == nil {
		return Wait{}, false
	}
	var ended *time.Time
	switch {
	case r.NeverStarted(): // before RanOn: a runner group's name alone is stored as other
		if r.AskedOwn {
			ended = r.CompletedAt
		}
	case r.RanOn == api.RanOnFleet, r.RanOn == api.RanOnOwnNoAgent:
		ended = r.StartedAt
	}
	if ended == nil {
		return Wait{}, false
	}
	return Wait{Job: r, Seconds: *r.QueueS, Ended: *ended}, true
}

// maxWait is the longest a job can wait: GitHub ends a workflow run after 35
// days, waiting included.
const maxWait = 35 * 24 * time.Hour

// Waits returns the waits that ended in [from, to], whole seconds like every
// job window. created are the jobs created in [from, to] as QueryJobs returns
// them for q's repo and workflow filters; the jobs created earlier whose wait
// ended in the window are read here.
func (s *Store) Waits(ctx context.Context, created []JobRecord, from, to time.Time, q JobQuery) ([]Wait, error) {
	earlier, err := s.QueryJobs(ctx, JobQuery{Repo: q.Repo, Repos: q.Repos, Workflow: q.Workflow,
		From: from.Add(-maxWait), To: from.Add(-time.Second), WaitEndedFrom: from})
	if err != nil {
		return nil, err
	}
	out := make([]Wait, 0, len(created)+len(earlier))
	for _, jobs := range [][]JobRecord{created, earlier} {
		for i := range jobs {
			if w, ok := jobs[i].Wait(); ok && w.Ended.Unix() >= from.Unix() && w.Ended.Unix() <= to.Unix() {
				out = append(out, w)
			}
		}
	}
	return out, nil
}
