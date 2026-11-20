package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
)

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
	server *Server
	ctx    context.Context
	client *github.Client
	now    time.Time
	status api.GitHubStatus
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
	now := s.Now().UTC()
	status.Configured = token != ""
	status.WatchedRepos = len(settings.WatchedRepos)
	if token == "" || len(settings.WatchedRepos) == 0 {
		status.NextRetryAt, status.RateRemaining, status.LastError = nil, nil, ""
		return delay, s.Store.PutState(ctx, "github_status", status)
	}
	if status.NextRetryAt != nil && status.NextRetryAt.After(now) {
		return status.NextRetryAt.Sub(now), s.Store.PutState(ctx, "github_status", status)
	}
	status.NextRetryAt, status.LastError = nil, ""
	client, err := github.New(s.jobs.githubBase, token, api.Version)
	if err != nil {
		return delay, err
	}
	cycle := pollCycle{server: s, ctx: ctx, client: client, now: now, status: status}
	s.jobs.cycles++
	cycle.run(settings)
	if cycle.status.LastError == "" {
		cycle.status.LastSuccessAt = &now
	}
	if cycle.status.NextRetryAt != nil {
		delay = max(time.Second, cycle.status.NextRetryAt.Sub(s.Now()))
	}
	return delay, s.Store.PutState(ctx, "github_status", cycle.status)
}

type repoCycle struct {
	name    string
	info    store.RepoPoll
	from    time.Time
	pending []store.PendingRun
}

func (p *pollCycle) run(settings api.Settings) {
	st := p.server.Store
	repos := make([]repoCycle, 0, len(settings.WatchedRepos))
	for _, name := range settings.WatchedRepos {
		info, err := st.JobRepo(p.ctx, name)
		if p.record("read repository poll state", err) {
			return
		}
		if err != nil {
			continue
		}
		from := p.now.Add(-24 * time.Hour)
		if info.FirstPoll == nil {
			from = p.now.Add(-time.Duration(max(1, min(settings.BackfillHours, 168))) * time.Hour)
		}
		repo := repoCycle{name: name, info: info, from: from.Truncate(time.Second)}
		pending, err := st.PendingPollRuns(p.ctx, name)
		if p.record("read pending runs", err) {
			return
		}
		for _, row := range pending {
			if row.Created.Before(repo.from) {
				if p.refreshRun(name, row.ID) {
					return
				}
			} else {
				repo.pending = append(repo.pending, row)
			}
		}
		repos = append(repos, repo)
	}
	// Revisit watched repos before listing a newly added repo's history.
	slices.SortStableFunc(repos, func(a, b repoCycle) int {
		switch {
		case a.info.FirstPoll != nil && b.info.FirstPoll == nil:
			return -1
		case a.info.FirstPoll == nil && b.info.FirstPoll != nil:
			return 1
		default:
			return 0
		}
	})
	for _, repo := range repos {
		if p.pollRepo(repo) {
			return
		}
	}
	if p.server.jobs.cycles%5 == 0 {
		for _, repo := range repos {
			runners, err := p.client.Runners(p.ctx, repo.name)
			if p.response("list repository runners", err) {
				return
			}
			if err == nil && p.record("store repository runners", st.SaveGitHubRunners(p.ctx, repo.name, runners, p.now)) {
				return
			}
		}
	}
}

func (p *pollCycle) pollRepo(repo repoCycle) bool {
	st := p.server.Store
	runs, err := p.client.Runs(p.ctx, repo.name, repo.from, p.now)
	if p.response("list workflow runs", err) {
		return true
	}
	var listProblem string
	if err != nil {
		listProblem = p.status.LastError
	}
	// Store the full listing before any jobs requests. A throttled job sync
	// can then resume from the persisted run metadata in the next cycle.
	listed := make(map[int64]github.Run, len(runs))
	for _, run := range runs {
		listed[run.ID] = run
	}
	var pending []github.Run
	for _, row := range repo.pending {
		run, ok := listed[row.ID]
		if !ok {
			if p.refreshRun(repo.name, row.ID) {
				return true
			}
			continue
		}
		pending = append(pending, run)
		delete(listed, row.ID)
	}
	for _, run := range runs {
		if _, ok := listed[run.ID]; !ok {
			continue
		}
		pending = append(pending, run)
		delete(listed, run.ID)
	}
	slices.SortStableFunc(pending, func(a, b github.Run) int {
		if (a.Status == "completed") == (b.Status == "completed") {
			return 0
		}
		if a.Status == "completed" {
			return 1
		}
		return -1
	})
	var jobs []github.Run
	for _, run := range pending {
		synced, err := st.UpsertPollRun(p.ctx, repo.name, run)
		if p.record("store workflow run", err) {
			return true
		}
		if err != nil {
			listProblem = p.status.LastError
		} else if !synced {
			jobs = append(jobs, run)
		}
	}
	if p.record("store repository poll state", st.SaveRepoPoll(p.ctx, repo.name, p.now, listProblem)) {
		return true
	}
	for _, run := range jobs {
		if p.syncJobs(repo.name, run) {
			return true
		}
	}
	return p.refreshBranch(repo)
}

func (p *pollCycle) refreshBranch(repo repoCycle) bool {
	st := p.server.Store
	key := "github_branch_refreshed/" + repo.name
	var refreshed time.Time
	_, err := st.GetState(p.ctx, key, &refreshed)
	if p.record("read branch refresh state", err) {
		return true
	}
	if err != nil || (repo.info.DefaultBranch != "" && p.now.Sub(refreshed) < 24*time.Hour) {
		return false
	}
	info, err := p.client.Repo(p.ctx, repo.name)
	if p.response("get repository default branch", err) {
		return true
	}
	if err != nil {
		return false
	}
	err = st.SaveJobRepoBranch(p.ctx, repo.name, info.DefaultBranch)
	if p.record("store repository default branch", err) {
		return true
	}
	if err != nil {
		return false
	}
	return p.record("store branch refresh state", st.PutState(p.ctx, key, p.now))
}

func (p *pollCycle) refreshRun(repo string, id int64) bool {
	run, err := p.client.Run(p.ctx, repo, id)
	if p.response("get workflow run", err) {
		return true
	}
	if err != nil {
		return false
	}
	synced, err := p.server.Store.UpsertPollRun(p.ctx, repo, run)
	if p.record("store workflow run", err) {
		return true
	}
	return err == nil && !synced && p.syncJobs(repo, run)
}

func (p *pollCycle) syncJobs(repo string, run github.Run) bool {
	jobs, err := p.client.Jobs(p.ctx, repo, run.ID)
	if p.response("list workflow jobs", err) {
		return true
	}
	if err != nil {
		return false
	}
	return p.record("store workflow jobs", p.server.Store.SavePollJobs(p.ctx, repo, run, jobs, p.now))
}

func (p *pollCycle) response(operation string, err error) bool {
	p.status.RateRemaining = p.client.Remaining
	return p.record(operation, err)
}

func (p *pollCycle) record(operation string, err error) bool {
	if err == nil {
		return false
	}
	if p.ctx.Err() != nil {
		return true
	}
	p.status.LastError = operation + " failed"
	var failure *github.HTTPError
	if errors.As(err, &failure) {
		p.status.LastError = fmt.Sprintf("%s: %s", operation, failure)
		if retry, ok := failure.RetryAt(p.server.Now().UTC()); ok {
			p.status.NextRetryAt = &retry
			return true
		}
	}
	return false
}
