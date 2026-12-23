package store

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/provider"
	"github.com/agent-grid/agentsmith/internal/routing"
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
// job cancelled before a runner took it that was not for someone else's
// (AskedOwn). Out: every other job, among them one still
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

// Waits returns the waits that ended in [from, to], whole seconds and both
// ends included, like every job window. created are the jobs created in [from, to] as QueryJobs returns
// them for q's repo and workflow filters; the jobs created earlier whose wait
// ended in the window are read here.
func (s *Store) Waits(ctx context.Context, created []JobRecord, from, to time.Time, q JobQuery) ([]Wait, error) {
	earlier, err := s.QueryJobs(ctx, JobQuery{Repo: q.Repo, Repos: q.Repos, Workflow: q.Workflow,
		From: from.Add(-maxWait), To: from.Add(-time.Second), WaitEndedFrom: from})
	if err != nil {
		return nil, err
	}
	var fleet []RunnerLabelSnapshot // read once, for the rare job that needs it
	fleetRead := false
	out := make([]Wait, 0, len(created)+len(earlier))
	for _, jobs := range [][]JobRecord{created, earlier} {
		for i := range jobs {
			j := &jobs[i]
			if j.NeverStarted() && j.QueueS != nil && !j.AskedOwn && !provider.NamesGitHub(j.Labels, j.RunnerGroup) {
				if !fleetRead {
					if fleet, err = s.RunnerLabelSnapshots(ctx, s.now()); err != nil {
						return nil, err
					}
					fleetRead = true
				}
				j.AskedOwn = fleetCarries(fleet, j)
			}
			if w, ok := j.Wait(); ok && w.Ended.Unix() >= from.Unix() && w.Ended.Unix() <= to.Unix() {
				out = append(out, w)
			}
		}
	}
	return out, nil
}

// fleetCarries reports whether a fleet runner registered to the job's repo has
// every label the job asked for: a third party's label on the operator's own
// runner, where the job would have counted once started. A job without labels
// matches none: every runner would do. An organisation's runners are not
// looked at: their labels are GitHub's runner group data, which is not read
// here.
func fleetCarries(fleet []RunnerLabelSnapshot, j *JobRecord) bool {
	if len(j.Labels) == 0 {
		return false
	}
	return slices.ContainsFunc(fleet, func(r RunnerLabelSnapshot) bool {
		ok, _ := routing.Match(r.Labels, j.Labels)
		return ok && strings.EqualFold(r.Scope, j.Repo)
	})
}
