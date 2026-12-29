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
	jobNotTaken      = "job_not_taken"
	jobNotTakenText  = "GitHub gave up on a job because no runner took it. Run it again."
	jobNotTakenAgain = "GitHub gave up on a job because no runner took it. The run was started again afterwards."
	notTakenKey      = "github_jobs_not_taken" // in the state table
	notTakenPerCycle = 5                       // requests
	// notTakenTries is how often a job is asked about whose messages can't be
	// read for a reason of its own.
	notTakenTries       = 5
	notTakenRefusedWait = time.Hour
	// notTakenLoud: a job that ended longer ago is shown and sounds no alarm.
	notTakenLoud = time.Hour
)

// notTakenDelays are the waits after failed reads, one after the other, of a
// job and of a repository. The last one stays, until the job is a day old.
var notTakenDelays = [...]time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute}

func notTakenDelay(fails int) time.Duration {
	return notTakenDelays[min(max(fails, 1), len(notTakenDelays))-1]
}

// notTakenState is what was read of the jobs that were cancelled while they
// waited. A job that isn't in it wasn't read yet.
type notTakenState struct {
	Credential string                  `json:"credential,omitempty"` // the budget key of the sign-in all but Read and GaveUp is about
	Jobs       map[int64]notTakenJob   `json:"jobs,omitempty"`
	Repos      map[string]notTakenRepo `json:"repos,omitempty"`
}

type notTakenJob struct {
	Read   bool      `json:"read,omitempty"`
	GaveUp bool      `json:"gave_up,omitempty"`
	Tries  int       `json:"tries,omitempty"` // that failed for a reason of the job
	Fails  int       `json:"fails,omitempty"` // all that failed, but for refusals
	Asked  time.Time `json:"asked,omitzero"`  // the last time
	NextAt time.Time `json:"next_at,omitzero"`
	Own    bool      `json:"own,omitempty"` // NextAt is for a reason of the job
}

// notTakenRepo is kept for each repository, not for the sign-in: one user's App
// token can reach installations of which only some have the permission.
type notTakenRepo struct {
	Refused bool      `json:"refused,omitempty"` // for lack of the permission, and no read worked since
	Works   bool      `json:"works,omitempty"`   // the last read that says anything of the permission worked
	Fails   int       `json:"fails,omitempty"`   // in a row, for a reason that isn't the job's
	NextAt  time.Time `json:"next_at,omitzero"`
}

// notTakenHeld: until is still to come. One further ahead than any wait is
// from before the clock was set back, or damaged.
func notTakenHeld(now, until time.Time) bool {
	return now.Before(until) && until.Sub(now) <= 2*notTakenRefusedWait
}

// notTaken reads the state. One that can't be understood is as good as none:
// broken says so, and the next sync writes it anew. No page fails because of it.
func (s *Server) notTaken(ctx context.Context) (st notTakenState, broken bool, err error) {
	found, err := s.Store.GetState(ctx, notTakenKey, &st)
	if err != nil && found {
		st, broken, err = notTakenState{}, true, nil
	}
	if st.Jobs == nil {
		st.Jobs = map[int64]notTakenJob{}
	}
	if st.Repos == nil {
		st.Repos = map[string]notTakenRepo{}
	}
	return st, broken, err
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
	st, broken, err := s.notTaken(p.ctx)
	if err != nil {
		return p.record("", "read what is known of cancelled jobs", err)
	}
	save := func(repo string) bool {
		return p.record(repo, "store cancelled jobs", s.Store.PutState(p.ctx, notTakenKey, st))
	}
	if broken {
		s.Log.Warn("what was known of cancelled jobs could not be read, so they are asked about again")
		if save("") {
			return true
		}
	}
	recent := map[int64]bool{}
	for _, j := range jobs {
		recent[j.ID] = true
	}
	for id, job := range st.Jobs {
		if !recent[id] || !job.Read && st.Credential != p.budgetKey { // another sign-in is asked at once
			delete(st.Jobs, id)
		}
	}
	readable, back := map[string]bool{}, false
	for _, r := range repos {
		readable[r.name] = r.listedOK
	}
	for name, repo := range st.Repos {
		if listed, watched := readable[name]; !watched || st.Credential != p.budgetKey {
			delete(st.Repos, name)
		} else if !listed && !repo.NextAt.IsZero() { // none of it can be read: ask as soon as it is back
			repo.NextAt, back = time.Time{}, true
			st.Repos[name] = repo
		}
	}
	for _, j := range jobs { // so are the jobs' pauses that weren't their own
		if job := st.Jobs[j.ID]; !readable[j.Repo] && !job.Own && !job.NextAt.IsZero() {
			job.NextAt, back = time.Time{}, true
			st.Jobs[j.ID] = job
		}
	}
	st.Credential = p.budgetKey
	if back && save("") {
		return true
	}
	// Those that were never asked about first, the newest of them first, then the
	// one that was asked about longest ago: one that always fails, and pauses its
	// repository each time, would hold up all the others.
	slices.SortStableFunc(jobs, func(a, b store.WaitingJobEnded) int { return st.Jobs[a.ID].Asked.Compare(st.Jobs[b.ID].Asked) })
	asked := 0
	for _, j := range jobs {
		job, repo := st.Jobs[j.ID], st.Repos[j.Repo]
		// Nothing is asked of a repository whose runs can't be read now: that
		// would fail for the same reason, and say nothing about this read.
		if job.Read || job.Tries >= notTakenTries || !readable[j.Repo] || notTakenHeld(now, job.NextAt) || notTakenHeld(now, repo.NextAt) {
			continue
		}
		if asked++; asked > p.notTakenCap {
			break
		}
		p.queueTurn()
		job.Asked = now
		gaveUp, err := p.client.NotAcquired(p.ctx, j.Repo, j.ID)
		var failure *github.HTTPError
		status, throttled := 0, false
		if errors.As(err, &failure) {
			_, throttled = failure.RetryAt(p.now)
			status = failure.Status
		}
		// GitHub hides what a sign-in may not see behind a 404 too. Where one has
		// read such messages, those of this job are gone.
		if status == http.StatusForbidden && !throttled || status == http.StatusNotFound && !repo.Works {
			if !repo.Refused {
				s.Log.Warn("GitHub won't say why jobs were cancelled, so jobs that no runner took aren't found. A GitHub App needs Checks: read.", "repo", j.Repo)
			}
			st.Repos[j.Repo] = notTakenRepo{Refused: true, NextAt: now.Add(notTakenRefusedWait)}
			st.Jobs[j.ID] = job
			if save(j.Repo) {
				return true
			}
			continue
		}
		own := errors.Is(err, github.ErrDecode) || status == http.StatusNotFound || status == http.StatusGone || status == http.StatusUnprocessableEntity
		if !own && p.record(j.Repo, "read why a job was cancelled", err) {
			return true // GitHub or the budget says wait: no try of this job
		}
		switch {
		case err == nil:
			job, repo = notTakenJob{Read: true, GaveUp: gaveUp}, notTakenRepo{Works: true}
		case own: // one job says nothing about the sync, so it isn't recorded as its failure
			job.Tries++
			job.Fails++
			job.NextAt, job.Own = now.Add(notTakenDelay(job.Fails)), true
		default: // the sign-in, the network or GitHub itself
			job.Fails++
			repo.Fails++
			repo.NextAt = now.Add(notTakenDelay(repo.Fails))
			job.NextAt, job.Own = now.Add(notTakenDelay(job.Fails)), false
		}
		st.Jobs[j.ID], st.Repos[j.Repo] = job, repo
		if save(j.Repo) {
			return true
		}
	}
	return false
}

// notTakenAlerts is one alert for each job that GitHub gave up on, for a day.
// It doesn't need the start and stop of machines to be set up.
func (s *Server) notTakenAlerts(ctx context.Context, now time.Time) ([]api.ScalerAlert, error) {
	st, _, err := s.notTaken(ctx)
	if err != nil {
		return nil, err
	}
	watched, err := s.watchedRepos(ctx)
	if err != nil {
		return nil, err
	}
	jobs, err := s.Store.CancelledWaiting(ctx, now.Add(-scalerAlertKept))
	if err != nil {
		return nil, err
	}
	var out []api.ScalerAlert
	for _, j := range jobs {
		if st.Jobs[j.ID].GaveUp && slices.Contains(watched, j.Repo) {
			a := api.ScalerAlert{Code: jobNotTaken, Severity: mcp.SeverityCritical, EventID: strconv.FormatInt(j.ID, 10),
				JobID: j.ID, Repo: j.Repo, Since: &j.Ended, Text: jobNotTakenText}
			if j.Again { // nothing left to do
				a.Severity, a.Text = mcp.SeverityWarning, jobNotTakenAgain
			}
			out = append(out, a)
		}
	}
	return out, nil
}

// checksRefused is whether GitHub refused to say why a job of a watched
// repository was cancelled, though this sign-in reads the repository's runs, and
// no read of that repository's messages worked since. unread is how many jobs of
// the last day couldn't be checked for that.
func (s *Server) checksRefused(ctx context.Context, credential string, watched []string) (refused bool, unread int, err error) {
	st, _, err := s.notTaken(ctx)
	if err != nil || st.Credential != credential ||
		!slices.ContainsFunc(watched, func(repo string) bool { return st.Repos[repo].Refused }) {
		return false, 0, err
	}
	jobs, err := s.Store.CancelledWaiting(ctx, s.Now().UTC().Add(-scalerAlertKept))
	for _, j := range jobs {
		if slices.Contains(watched, j.Repo) && st.Repos[j.Repo].Refused && !st.Jobs[j.ID].Read {
			unread++
		}
	}
	return true, unread, err
}
