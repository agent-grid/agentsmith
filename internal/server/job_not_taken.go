package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
)

// Jobs that GitHub gave up on because no runner took them (SPEC.md §3.10,
// #910). They look like any job that was cancelled while it waited. Only
// GitHub's own message on the job tells them apart, and reading it costs a
// request.

const (
	jobNotTaken         = "job_not_taken"
	jobNotTakenText     = "GitHub gave up on a job because no runner took it. Run it again."
	notTakenKey         = "github_jobs_not_taken" // in the state table
	notTakenPerCycle    = 5                       // requests
	notTakenRefusedWait = time.Hour
)

// notTakenDelays are the waits after each failed read of a job. After the last
// one it is read once more, and then left as unknown.
var notTakenDelays = [...]time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour}

// notTakenState is what was read of the jobs that were cancelled while they
// waited. A job that isn't in it wasn't read yet.
type notTakenState struct {
	Jobs map[int64]notTakenJob `json:"jobs"`
	// Refused: GitHub doesn't let us read this repository's messages. It isn't
	// asked again before then.
	Refused map[string]time.Time `json:"refused,omitempty"`
}

type notTakenJob struct {
	Read   bool      `json:"read,omitempty"`
	GaveUp bool      `json:"gave_up,omitempty"`
	Tries  int       `json:"tries,omitempty"` // that failed
	NextAt time.Time `json:"next_at,omitzero"`
}

func (s *Server) notTaken(ctx context.Context) (notTakenState, error) {
	var st notTakenState
	_, err := s.Store.GetState(ctx, notTakenKey, &st)
	if st.Jobs == nil {
		st.Jobs = map[int64]notTakenJob{}
	}
	if st.Refused == nil {
		st.Refused = map[string]time.Time{}
	}
	return st, err
}

// readNotTaken asks GitHub why jobs were cancelled while they waited: each is
// read successfully at most once. true: stop the cycle.
func (p *pollCycle) readNotTaken(names []string) bool {
	if p.notTakenCap == 0 {
		return false
	}
	s, now := p.server, p.server.Now().UTC()
	jobs, err := s.Store.CancelledWaiting(p.ctx, now.Add(-scalerAlertKept))
	if err != nil {
		return p.record("", "read cancelled jobs", err)
	}
	st, err := s.notTaken(p.ctx)
	if err != nil {
		return p.record("", "read what is known of cancelled jobs", err)
	}
	for id := range st.Jobs { // too old to be told
		if !slices.ContainsFunc(jobs, func(j store.WaitingJobEnded) bool { return j.ID == id }) {
			delete(st.Jobs, id)
		}
	}
	asked := 0
	for _, j := range jobs {
		known := st.Jobs[j.ID]
		if known.Read || known.Tries > len(notTakenDelays) || now.Before(known.NextAt) || now.Before(st.Refused[j.Repo]) || !slices.Contains(names, j.Repo) {
			continue
		}
		if asked++; asked > p.notTakenCap {
			break
		}
		p.queueTurn()
		gaveUp, err := p.client.NotAcquired(p.ctx, j.Repo, j.ID)
		var failure *github.HTTPError
		if errors.As(err, &failure) && failure.Status == http.StatusForbidden {
			if _, throttled := failure.RetryAt(p.now); !throttled {
				// It is about the access, not about this job.
				s.Log.Warn("GitHub refuses to say why jobs were cancelled, so jobs that no runner took aren't found; a GitHub App needs Checks: read", "repo", j.Repo)
				st.Refused[j.Repo] = now.Add(notTakenRefusedWait)
				if p.record(j.Repo, "store cancelled jobs", s.Store.PutState(p.ctx, notTakenKey, st)) {
					return true
				}
				continue
			}
		}
		if p.record(j.Repo, "read why a job was cancelled", err) {
			return true // GitHub or the budget says wait: no try of this job
		}
		if err != nil {
			known.Tries++
			known.NextAt = now.Add(notTakenDelays[min(known.Tries, len(notTakenDelays))-1])
		} else {
			known = notTakenJob{Read: true, GaveUp: gaveUp}
			delete(st.Refused, j.Repo)
		}
		st.Jobs[j.ID] = known
		if p.record(j.Repo, "store cancelled jobs", s.Store.PutState(p.ctx, notTakenKey, st)) {
			return true
		}
	}
	return false
}

// notTakenAlerts is one alert for each job that GitHub gave up on, for a day.
// It doesn't need the start and stop of machines to be set up.
func (s *Server) notTakenAlerts(ctx context.Context, now time.Time) ([]api.ScalerAlert, error) {
	st, err := s.notTaken(ctx)
	if err != nil {
		return nil, err
	}
	jobs, err := s.Store.CancelledWaiting(ctx, now.Add(-scalerAlertKept))
	if err != nil {
		return nil, err
	}
	var out []api.ScalerAlert
	for _, j := range jobs {
		if st.Jobs[j.ID].GaveUp {
			out = append(out, api.ScalerAlert{Code: jobNotTaken, Severity: mcp.SeverityCritical, EventID: strconv.FormatInt(j.ID, 10),
				JobID: j.ID, Repo: j.Repo, Since: &j.Ended, Text: jobNotTakenText})
		}
	}
	return out, nil
}
