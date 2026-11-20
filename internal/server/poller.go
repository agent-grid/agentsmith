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

func (p *pollCycle) run(settings api.Settings) {
	st := p.server.Store
	// Retry outstanding work across the entire watch list before backfill.
	for _, repo := range settings.WatchedRepos {
		pending, err := st.PendingPollRuns(p.ctx, repo)
		if p.record("read pending runs", err) {
			return
		}
		for _, row := range pending {
			run, err := p.client.Run(p.ctx, repo, row.ID)
			if p.response("get workflow run", err) {
				return
			}
			if err == nil && p.sync(repo, run) {
				return
			}
		}
	}
	for _, repo := range settings.WatchedRepos {
		if p.pollRepo(repo, settings.BackfillHours) {
			return
		}
	}
	if p.server.jobs.cycles%5 == 0 {
		for _, repo := range settings.WatchedRepos {
			runners, err := p.client.Runners(p.ctx, repo)
			if p.response("list repository runners", err) {
				return
			}
			if err == nil && p.record("store repository runners", st.SaveGitHubRunners(p.ctx, repo, runners, p.now)) {
				return
			}
		}
	}
}

func (p *pollCycle) pollRepo(repo string, backfillHours int) bool {
	st := p.server.Store
	info, err := st.JobRepo(p.ctx, repo)
	if p.record("read repository poll state", err) {
		return true
	}
	if err != nil {
		return false
	}
	from := p.now.Add(-24 * time.Hour)
	if info.FirstPoll == nil {
		from = p.now.Add(-time.Duration(max(1, min(backfillHours, 168))) * time.Hour)
	}
	runs, err := p.client.Runs(p.ctx, repo, from, p.now)
	if p.response("list workflow runs", err) {
		return true
	}
	if err != nil {
		return p.record("store repository poll state", st.SaveRepoPoll(p.ctx, repo, p.now, p.status.LastError))
	}
	// Upsert every listed run before syncing any jobs. This preserves a
	// checkpoint for the rest of the listing if a jobs request is throttled.
	type unsyncedRun struct{ run github.Run }
	var pending []unsyncedRun
	for _, run := range runs {
		synced, err := st.UpsertPollRun(p.ctx, repo, run)
		if p.record("store workflow run", err) {
			return true
		}
		if err == nil && !synced {
			pending = append(pending, unsyncedRun{run})
		}
	}
	if p.record("store repository poll state", st.SaveRepoPoll(p.ctx, repo, p.now, "")) {
		return true
	}
	for _, row := range pending {
		if p.syncJobs(repo, row.run) {
			return true
		}
	}
	key := "github_branch_refreshed/" + repo
	var refreshed time.Time
	_, err = st.GetState(p.ctx, key, &refreshed)
	if p.record("read branch refresh state", err) {
		return true
	}
	if err == nil && (info.DefaultBranch == "" || p.now.Sub(refreshed) >= 24*time.Hour) {
		info, err := p.client.Repo(p.ctx, repo)
		if p.response("get repository default branch", err) {
			return true
		}
		if err == nil {
			err = st.SaveJobRepoBranch(p.ctx, repo, info.DefaultBranch)
			if p.record("store repository default branch", err) {
				return true
			}
			if err == nil {
				return p.record("store branch refresh state", st.PutState(p.ctx, key, p.now))
			}
		}
	}
	return false
}

func (p *pollCycle) sync(repo string, run github.Run) bool {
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
