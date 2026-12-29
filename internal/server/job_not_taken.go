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
	// Refused: GitHub doesn't let Credential read this repository's messages. It
	// isn't asked again before then. The first read that works ends them all,
	// because a permission is the credential's, not a repository's.
	Refused    map[string]time.Time `json:"refused,omitempty"`
	Credential string               `json:"credential,omitempty"` // its budget key
	Works      bool                 `json:"works,omitempty"`      // it has read some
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
func (p *pollCycle) readNotTaken(repos []*repoCycle) bool {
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
	if st.Credential != p.budgetKey {
		st.Credential, st.Works = p.budgetKey, false
		clear(st.Refused)
	}
	listed := map[string]bool{} // watched, and whether its runs were read in this cycle
	for _, r := range repos {
		listed[r.name] = r.listedOK
	}
	asked := 0
	for _, j := range jobs {
		known := st.Jobs[j.ID]
		readable, watched := listed[j.Repo]
		if known.Read || known.Tries > len(notTakenDelays) || now.Before(known.NextAt) || now.Before(st.Refused[j.Repo]) || !watched {
			continue
		}
		if asked++; asked > p.notTakenCap {
			break
		}
		p.queueTurn()
		gaveUp, err := p.client.NotAcquired(p.ctx, j.Repo, j.ID)
		var failure *github.HTTPError
		if errors.As(err, &failure) {
			// GitHub hides what a credential may not see behind a 404 too. One that
			// has read other messages may see them: then this job's are gone.
			_, throttled := failure.RetryAt(p.now)
			if failure.Status == http.StatusForbidden && !throttled || failure.Status == http.StatusNotFound && readable && !st.Works {
				if _, before := st.Refused[j.Repo]; !before {
					s.Log.Warn("GitHub won't say why jobs were cancelled, so jobs that no runner took aren't found. A GitHub App needs Checks: read.", "repo", j.Repo)
				}
				st.Refused[j.Repo], st.Works = now.Add(notTakenRefusedWait), false
				known.NextAt = now.Add(notTakenRefusedWait + time.Minute) // another job first: it may be about this one
				st.Jobs[j.ID] = known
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
			st.Works = true
			clear(st.Refused)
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

// checksRefused: GitHub refused to say why a job of a watched repository was
// cancelled, and no read worked since with this credential.
func (s *Server) checksRefused(ctx context.Context, credential string, watched []string) (bool, error) {
	st, err := s.notTaken(ctx)
	return st.Credential == credential && slices.ContainsFunc(watched, func(repo string) bool { return !st.Refused[repo].IsZero() }), err
}
