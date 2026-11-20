package server

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
)

const backfillRequestsPerCycle = 8
const runSyncMaxAge = 7 * 24 * time.Hour
const liveJobHorizon = time.Hour

func (s *Server) pollLoop(ctx context.Context) {
	for ctx.Err() == nil {
		delay, err := s.pollCycle(ctx)
		if err != nil && ctx.Err() == nil {
			s.Log.Warn("could not run GitHub poll cycle")
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
		case <-s.jobs.wake:
		case <-timer.C:
		}
		timer.Stop()
	}
}

type pollCycle struct {
	server    *Server
	ctx       context.Context
	client    *github.Client
	now       time.Time
	status    api.GitHubStatus
	budgetKey string
	requests  int
	liveOK    bool
}

func (s *Server) pollCycle(ctx context.Context) (time.Duration, error) {
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		return time.Minute, err
	}
	delay := time.Duration(max(settings.PollIntervalS, 1)) * time.Second
	token, _, err := s.Store.GetSecret(ctx, store.SecretGitHubToken)
	if err != nil {
		return delay, err
	}
	status, err := s.Store.JobGitHubStatus(ctx)
	if err != nil {
		return delay, err
	}
	now := s.Now().UTC().Truncate(time.Second)
	repos := store.CanonicalJobRepos(settings.WatchedRepos)
	status.Configured, status.WatchedRepos = token != "", len(repos)
	if token == "" || len(repos) == 0 {
		status.NextRetryAt, status.RateRemaining, status.LastError = nil, nil, ""
		return delay, s.Store.PutState(ctx, "github_status", status)
	}
	key := budgetKey(token)
	var previous string
	if _, err := s.Store.GetState(ctx, "github_poll_budget_key", &previous); err != nil {
		return delay, err
	}
	if previous != key {
		status.NextRetryAt, status.RateRemaining, status.LastError = nil, nil, ""
		if err := s.Store.PutState(ctx, "github_poll_budget_key", key); err != nil {
			return delay, err
		}
	}
	budget, err := s.readGitHubBudget(ctx, key)
	if err != nil {
		return delay, err
	}
	if pause := budget.pause(now, s.jobs.requestLimit); pause != nil {
		status.NextRetryAt, status.RateRemaining = &pause.at, budget.Remaining
		if status.LastError == "" {
			status.LastError = pause.Error()
		}
		return max(time.Second, pause.at.Sub(now)), s.Store.PutState(ctx, "github_status", status)
	}
	status.NextRetryAt, status.LastError = nil, ""
	client, err := github.New(s.jobs.githubBase, token, api.Version)
	if err != nil {
		return delay, err
	}
	cycle := pollCycle{server: s, ctx: ctx, client: client, now: now, status: status, budgetKey: key}
	s.configureGitHubBudget(client, key, func() { cycle.requests++ })
	s.jobs.cycles++
	cycle.run(repos, settings.BackfillHours)
	if cycle.liveOK {
		cycle.status.LastSuccessAt = &now
	}
	budget, err = s.readGitHubBudget(ctx, key)
	if err != nil {
		return delay, err
	}
	cycle.status.RateRemaining = budget.Remaining
	if pause := budget.pause(s.Now().UTC(), s.jobs.requestLimit); pause != nil {
		cycle.status.NextRetryAt = &pause.at
		if cycle.status.LastError == "" {
			cycle.status.LastError = pause.Error()
		}
		delay = max(time.Second, pause.at.Sub(s.Now()))
	} else if cycle.status.LastError == "" && budget.SecondaryFailures > 0 {
		if err := s.editGitHubBudget(ctx, key, func(b *githubBudget) error { b.SecondaryFailures = 0; return nil }); err != nil {
			return delay, err
		}
	}
	return delay, s.Store.PutState(ctx, "github_status", cycle.status)
}

type repoCycle struct {
	name                string
	info                store.RepoPoll
	liveFrom            time.Time
	live, history       github.RunListing
	historyDone         bool
	active, recent, old []github.Run
	refreshed, listed   map[int64]bool
}

type repoListingState struct {
	Live, History  github.RunListing
	HistoryStarted bool
}

func (p *pollCycle) run(names []string, backfillHours int) {
	st := p.server.Store
	repos := make([]*repoCycle, 0, len(names))
	// Rotate the starting repo so one consistently busy repo cannot monopolize
	// the next opportunity after a shared quota reset.
	for i := range names {
		name := names[(i+p.server.jobs.cycles-1)%len(names)]
		info, err := st.JobRepo(p.ctx, name)
		if p.record(name, "read repository poll state", err) {
			return
		}
		if err != nil {
			continue
		}
		if info.FirstPoll == nil {
			err = st.SaveRepoPoll(p.ctx, name, p.now, "")
			if p.record(name, "anchor repository history", err) {
				return
			}
			if err != nil {
				continue
			}
			info.FirstPoll = &p.now
		}
		repo := &repoCycle{name: name, info: info, refreshed: make(map[int64]bool), listed: make(map[int64]bool), liveFrom: p.now.Add(-24 * time.Hour)}
		if err := p.loadListings(repo, backfillHours); err != nil {
			if p.record(name, "load listing progress", err) {
				return
			}
			continue
		}
		repos = append(repos, repo)
	}
	// Service the already-known jobs outside the recent listing first.
	for _, repo := range repos {
		runs, err := st.PendingPollRuns(p.ctx, repo.name)
		if p.record(repo.name, "read pending runs", err) {
			return
		}
		for _, run := range runs {
			if run.Status != "completed" && run.Created.Before(repo.liveFrom) {
				repo.refreshed[run.ID] = true
				repo.active = append(repo.active, run)
			}
		}
	}

	if p.syncQueues(repos, func(r *repoCycle) *[]github.Run { return &r.active }, true, 0) {
		return
	}

	// Persist one page at a time, sharing turns across repositories.
	for more := true; more; {
		more = false
		for _, repo := range repos {
			if len(repo.live.Slices) == 0 {
				continue
			}
			stop, advanced := p.listPage(repo, false)
			if stop {
				return
			}
			if !advanced {
				// A permission/transport failure retries the persisted cursor
				// on the next cycle, while other repos continue this cycle.
				repo.live.Slices = nil
			} else if len(repo.live.Slices) > 0 {
				more = true
			}
		}
	}
	for _, repo := range repos {
		runs, err := st.PendingPollRuns(p.ctx, repo.name)
		if p.record(repo.name, "read pending runs", err) {
			return
		}
		for _, run := range runs {
			if repo.refreshed[run.ID] {
				continue
			}
			if run.Status != "completed" {
				repo.active = append(repo.active, run)
			} else if !run.Created.Before(repo.liveFrom) &&
				!maxTime(run.Created, run.Updated).Before(p.now.Add(-liveJobHorizon)) {
				repo.recent = append(repo.recent, run)
			} else {
				repo.old = append(repo.old, run)
			}
		}
	}
	if p.syncQueues(repos, func(r *repoCycle) *[]github.Run { return &r.active }, true, 0) ||
		p.syncQueues(repos, func(r *repoCycle) *[]github.Run { return &r.recent }, false, 0) {
		return
	}

	for _, repo := range repos {
		if p.refreshBranch(repo) {
			return
		}
	}
	p.liveOK = p.status.LastError == ""
	if p.server.jobs.cycles%5 == 1 {
		for _, repo := range repos {
			if p.refreshRunners(repo.name) {
				return
			}
		}
	}
	p.backfill(repos)
}

func listingKey(repo string) string { return "github_run_listing/" + repo }

func (p *pollCycle) loadListings(repo *repoCycle, hours int) error {
	var state repoListingState
	if _, err := p.server.Store.GetState(p.ctx, listingKey(repo.name), &state); err != nil {
		return err
	}
	backfillFrom := repo.info.FirstPoll.Add(-time.Duration(min(max(hours, 1), 168)) * time.Hour)
	repo.liveFrom = maxTime(repo.liveFrom, backfillFrom)
	if len(state.Live.Slices) == 0 {
		state.Live = github.NewRunListing(repo.liveFrom, p.now)

	}
	if !state.HistoryStarted {
		historyEnd := repo.info.FirstPoll.Add(-24*time.Hour - time.Second)
		state.History = github.NewRunListing(backfillFrom, historyEnd)
		state.HistoryStarted = true
	}
	repo.live, repo.history = state.Live, state.History
	return p.server.Store.PutState(p.ctx, listingKey(repo.name), state)
}

func (p *pollCycle) listPage(repo *repoCycle, historical bool) (stop, advanced bool) {
	listing := &repo.live
	if historical {
		listing = &repo.history
	}
	runs, err := p.client.RunPage(p.ctx, repo.name, listing)
	if len(runs) > 0 {
		saveErr := p.server.Store.SaveRunPage(p.ctx, repo.name, runs)
		if saveErr != nil {
			p.record(repo.name, "store workflow run page", saveErr)
			return true, false
		}
	}
	if !historical {
		for _, run := range runs {
			repo.listed[run.ID] = true
		}
	}
	if err != nil {
		return p.record(repo.name, "list workflow runs", err), false
	}
	// During a failed live listing keep its saved cursor while history advances.
	var state repoListingState
	if _, err := p.server.Store.GetState(p.ctx, listingKey(repo.name), &state); err != nil {
		p.record(repo.name, "read listing progress", err)
		return true, false
	}
	if historical {
		state.History = *listing
	} else {
		state.Live = *listing
	}
	if err := p.server.Store.PutState(p.ctx, listingKey(repo.name), state); err != nil {
		p.record(repo.name, "save listing progress", err)
		return true, false
	}
	var note string
	if listing.Truncated {
		note = "workflow runs truncated in a five-minute listing window"
		p.status.LastError = repo.name + ": " + note
	}
	if note != "" || (!historical && len(listing.Slices) == 0) {
		if err := p.server.Store.SaveRepoPoll(p.ctx, repo.name, p.now, note); err != nil {
			p.record(repo.name, "store repository poll result", err)
			return true, false
		}
	}
	return false, true
}

func (p *pollCycle) backfill(repos []*repoCycle) {
	end := p.requests + backfillRequestsPerCycle
	// Drain stored historical jobs and page through old listings in separate
	// slices so a large backlog cannot starve discovery (or the reverse).
	if p.syncQueues(repos, func(r *repoCycle) *[]github.Run { return &r.old }, false, p.requests+backfillRequestsPerCycle/2) {
		return
	}
	for p.requests < end {
		more := false
		for _, repo := range repos {
			if p.requests >= end {
				return
			}
			if repo.historyDone || len(repo.history.Slices) == 0 {
				continue
			}
			stop, advanced := p.listPage(repo, true)
			if stop {
				return
			}
			if !advanced {
				repo.historyDone = true
			} else {
				more = true
			}
		}
		if !more {
			break
		}
	}
	_ = p.syncQueues(repos, func(r *repoCycle) *[]github.Run { return &r.old }, false, end)
}

func (p *pollCycle) syncQueues(repos []*repoCycle, queue func(*repoCycle) *[]github.Run, active bool, requestEnd int) bool {
	for more := true; more; {
		more = false
		for _, repo := range repos {
			pending := queue(repo)
			if len(*pending) == 0 {
				continue
			}
			if requestEnd > 0 && p.requests >= requestEnd {
				return false
			}
			more = true
			run := (*pending)[0]
			*pending = (*pending)[1:]
			if active && !repo.listed[run.ID] {
				if p.refreshRun(repo.name, run) {
					return true
				}
			} else if p.syncJobs(repo.name, run) {
				return true
			}
		}
	}
	return false
}

func (p *pollCycle) refreshBranch(repo *repoCycle) bool {
	st := p.server.Store
	key := "github_branch_refreshed/" + repo.name
	var refreshed time.Time
	_, err := st.GetState(p.ctx, key, &refreshed)
	if p.record(repo.name, "read branch refresh state", err) {
		return true
	}
	if err != nil || (repo.info.DefaultBranch != "" && p.now.Sub(refreshed) < 24*time.Hour) {
		return false
	}
	info, err := p.client.Repo(p.ctx, repo.name)
	if err != nil {
		return p.record(repo.name, "get repository default branch", err)
	}
	if err := st.SaveJobRepoBranch(p.ctx, repo.name, info.DefaultBranch); err != nil {
		return p.record(repo.name, "store repository default branch", err)
	}
	return p.record(repo.name, "store branch refresh state", st.PutState(p.ctx, key, p.now))
}

type runnerPollStatus struct {
	CheckedAt time.Time
	Error     string
}

func (p *pollCycle) refreshRunners(repo string) bool {
	st := p.server.Store
	runners, err := p.client.Runners(p.ctx, repo)
	checked := runnerPollStatus{CheckedAt: p.now}
	var failure *github.HTTPError
	if errors.As(err, &failure) {
		_, throttled := failure.RetryAt(p.now)
		if !throttled && (failure.Status == 403 || failure.Status == 404) {
			checked.Error = failure.Error()
			// Drop stale metadata on a definitive permission or missing-repo
			// response so readers do not display it as fresh.
			if err := st.SaveGitHubRunners(p.ctx, repo, nil, p.now); err != nil {
				return p.record(repo, "clear inaccessible runners", err)
			}
			return p.record(repo, "save runner capability", st.PutState(p.ctx, "github_runners_status/"+repo, checked))
		}
	}
	if err != nil {
		return p.record(repo, "list repository runners", err)
	}
	if err := st.SaveGitHubRunners(p.ctx, repo, runners, p.now); err != nil {
		return p.record(repo, "store repository runners", err)
	}
	return p.record(repo, "save runner capability", st.PutState(p.ctx, "github_runners_status/"+repo, checked))
}

func (p *pollCycle) refreshRun(repo string, prev github.Run) bool {
	run, err := p.client.Run(p.ctx, repo, prev.ID)
	var failure *github.HTTPError
	if errors.As(err, &failure) && failure.Status == 404 {
		return p.record(repo, "close deleted workflow run", p.server.Store.MarkPollRunGone(p.ctx, prev.ID))
	}
	if err != nil {
		return p.record(repo, "get workflow run", err)
	}
	if err := p.server.Store.UpsertPollRun(p.ctx, repo, run); err != nil {
		return p.record(repo, "store workflow run", err)
	}
	return p.syncJobs(repo, run)
}

func (p *pollCycle) syncJobs(repo string, run github.Run) bool {
	if run.Status == "completed" && (run.Conclusion == "gone" || run.Created.Before(p.now.Add(-runSyncMaxAge))) {
		return false
	}
	st := p.server.Store
	failKey := store.JobRunFailureKey(run.ID)
	var failures store.JobRunFailures
	if _, err := st.GetState(p.ctx, failKey, &failures); err != nil {
		return p.record(repo, "read run retry state", err)
	}
	run.Attempt = max(1, run.Attempt)
	if failures.Attempt != run.Attempt || !failures.Updated.Equal(run.Updated) {
		failures = store.JobRunFailures{Attempt: run.Attempt, Updated: run.Updated}
	}
	if run.Status == "completed" && failures.Count >= 5 {
		return false
	}
	jobs, err := p.client.Jobs(p.ctx, repo, run.ID)
	operation := "list workflow jobs"
	if err == nil {
		operation = "store workflow jobs"
		err = st.SavePollJobs(p.ctx, repo, run, jobs, p.now)
	}
	if err == nil {
		return false
	}
	if p.record(repo, operation, err) {
		return true
	}
	if run.Status == "completed" {
		failures.Count++
		return p.record(repo, "save run retry state", st.PutState(p.ctx, failKey, failures))
	}
	return false
}

func (p *pollCycle) record(repo, operation string, err error) bool {
	if err == nil {
		return false
	}
	if p.ctx.Err() != nil {
		return true
	}
	var pause *githubPause
	if errors.As(err, &pause) {
		p.status.LastError = repo + ": " + pause.Error()
		p.status.NextRetryAt = &pause.at
		return true
	}
	var failure *github.HTTPError
	category := "storage or internal error"
	switch {
	case errors.As(err, &failure):
		category = failure.Error()
		if _, throttled := failure.RetryAt(p.now); throttled {
			if budget, err := p.server.readGitHubBudget(p.ctx, p.budgetKey); err == nil {
				pause = &githubPause{budget.RetryAt, budget.RetryReason}
				p.status.LastError = fmt.Sprintf("%s: %s: %s", repo, operation, pause)
				p.status.NextRetryAt = &pause.at
			}
			return true
		}
	case errors.Is(err, github.ErrPagination), errors.Is(err, github.ErrDecode), errors.Is(err, github.ErrTransport),
		errors.Is(err, store.ErrInvalidPollRun), errors.Is(err, store.ErrInvalidPollJob):
		category = err.Error()
	}
	p.status.LastError = fmt.Sprintf("%s: %s: %s", repo, operation, category)
	return false
}
