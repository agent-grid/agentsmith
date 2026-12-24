package server

// Repo exposure (SPEC.md §3.5 "Limits → Repos"): the check at mint is not
// enough, because the runners it guards are persistent. For every repo
// where an order registered runners, the poller re-reads visibility and the
// fork pull request policy with its own read-only credential, hourly. A
// repo that turned public or runs fork-PR workflows is critical in
// what_needs_attention and on Overview, with an offer to drain its
// machines; a read that fails is unknown, never safe. Nothing is stopped
// automatically.

import (
	"context"
	"errors"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
)

const (
	exposureEvery        = time.Hour       // re-read a safe repo this often
	exposureRetryUnknown = 5 * time.Minute // retry an unknown one this often
	// A safe reading older than this is unknown: the poller is not running
	// (GitHub disconnected, a pause) so nothing confirms it.
	exposureStale = 2*exposureEvery + 15*time.Minute
)

type exposureState struct {
	State     string    `json:"state"` // api.Exposure*
	CheckedAt time.Time `json:"checked_at"`
}

func exposureKey(repo string) string { return "repo_exposure/" + repo }

func (s *Server) saveExposure(ctx context.Context, repo, state string, at time.Time) error {
	return s.Store.PutState(ctx, exposureKey(repo), exposureState{State: state, CheckedAt: at.UTC()})
}

// readExposure reads a repo's visibility and fork-PR policy. Any failure
// is unknown, and so is an answer without the policy; err is returned too so
// the caller can stop on a throttle.
func readExposure(ctx context.Context, client *github.Client, repo string) (string, error) {
	info, err := client.Repo(ctx, repo)
	if err != nil {
		return api.ExposureUnknown, err
	}
	if !info.Private || info.Visibility == "public" {
		return api.ExposurePublic, nil
	}
	forkPRs, err := client.RunsForkPRs(ctx, repo)
	if err != nil || forkPRs == nil {
		return api.ExposureUnknown, err
	}
	if *forkPRs {
		return api.ExposureForkPR, nil
	}
	return api.ExposureSafe, nil
}

// checkExposure runs in each poll cycle; it reads only repos that are due.
// It returns true when the cycle must stop (a throttle or pause).
func (p *pollCycle) checkExposure() bool {
	st := p.server.Store
	repos, err := st.ProvisionedRepos(p.ctx)
	if p.record("", "read provisioned repositories", err) {
		return true
	}
	for _, repo := range repos {
		var prev exposureState
		found, err := st.GetState(p.ctx, exposureKey(repo), &prev)
		if p.record(repo, "read repository exposure", err) {
			return true
		}
		age := p.now.Sub(prev.CheckedAt)
		if found && ((prev.State == api.ExposureUnknown && age < exposureRetryUnknown) || (prev.State != api.ExposureUnknown && age < exposureEvery)) {
			continue
		}
		state, rerr := readExposure(p.ctx, p.client, repo)
		if err := p.server.saveExposure(p.ctx, repo, state, p.now); p.record(repo, "store repository exposure", err) {
			return true
		}
		if state != prev.State && state != api.ExposureSafe {
			p.server.Log.Warn("repository with fleet runners is not known to be private", "repo", repo, "state", state)
		}
		if rerr != nil && throttled(rerr, p.now) {
			return p.record(repo, "check repository exposure", rerr)
		}
	}
	return false
}

// throttled reports a rate limit or a budget pause: the cycle stops.
func throttled(err error, now time.Time) bool {
	var pause *githubPause
	if errors.As(err, &pause) {
		return true
	}
	var failure *github.HTTPError
	if errors.As(err, &failure) {
		_, t := failure.RetryAt(now)
		return t
	}
	return false
}

// repoExposures lists the repos with order-created runners that are not
// known to be safe now: public, fork-PR, unread, failed or stale.
func (s *Server) repoExposures(ctx context.Context) ([]api.RepoExposure, error) {
	out := []api.RepoExposure{}
	repos, err := s.Store.ProvisionedRepos(ctx)
	if err != nil || len(repos) == 0 {
		return out, err
	}
	now := s.Now()
	for _, repo := range repos {
		var st exposureState
		found, err := s.Store.GetState(ctx, exposureKey(repo), &st)
		if err != nil {
			return out, err
		}
		state := st.State
		if !found || state == "" || (state == api.ExposureSafe && now.Sub(st.CheckedAt) > exposureStale) {
			state = api.ExposureUnknown
		}
		if state == api.ExposureSafe {
			continue
		}
		e := api.RepoExposure{Repo: repo, State: state, Machines: []api.ExposureMachine{}}
		if found {
			at := st.CheckedAt
			e.CheckedAt = &at
		}
		machines, err := s.Store.ProvisionedMachines(ctx, repo)
		if err != nil {
			return out, err
		}
		for _, m := range machines {
			// Not the intent alone: undrained on the machine itself, it takes
			// jobs again, so it has to be offered (#683).
			md, _, err := drainView(ctx, s.Store, m.ID, m.Current(now), now)
			if err != nil {
				return out, err
			}
			e.Machines = append(e.Machines, api.ExposureMachine{ID: m.ID, Name: m.DisplayName, Draining: drainHolds(md)})
		}
		out = append(out, e)
	}
	return out, nil
}
