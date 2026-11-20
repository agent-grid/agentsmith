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

type jobsState struct {
	wake       chan struct{}
	githubBase string
	cycles     int
}

func (s *Server) initJobs() error {
	s.jobs = &jobsState{wake: make(chan struct{}, 1)}
	s.mux.HandleFunc("GET /api/ui/jobs", s.requireSession(s.listJobs))
	s.mux.HandleFunc("GET /api/ui/overview", s.requireSession(s.overview))
	s.mux.HandleFunc("GET /api/ui/repos", s.requireSession(s.repos))
	s.mux.HandleFunc("GET /api/ui/benchmarks", s.requireSession(s.benchmarks))
	s.mux.HandleFunc("GET /api/ui/capacity", s.requireSession(s.capacity))
	return nil
}

func (s *Server) startJobs(ctx context.Context) {
	go s.pollLoop(ctx)
}

func (s *Server) mintRegistrationToken(ctx context.Context, repo string) (string, time.Time, error) {
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		return "", time.Time{}, err
	}
	if !store.JobWatched(settings.WatchedRepos, repo) {
		return "", time.Time{}, errors.New("runner repository must be on the watch list")
	}
	token, found, err := s.Store.GetSecret(ctx, store.SecretGitHubProvisionToken)
	if err != nil {
		return "", time.Time{}, err
	}
	if !found || token == "" {
		token, _, err = s.Store.GetSecret(ctx, store.SecretGitHubToken)
		if err != nil {
			return "", time.Time{}, err
		}
	}
	if token == "" {
		return "", time.Time{}, errors.New("no GitHub token is configured for runner registration")
	}
	client, err := github.New(s.jobs.githubBase, token, api.Version)
	if err != nil {
		return "", time.Time{}, err
	}
	reg, err := client.Registration(ctx, repo)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("mint runner registration token: %w", err)
	}
	return reg.Token, reg.Expires.UTC(), nil
}

func (s *Server) onRunnersChanged(ctx context.Context, machineID string) {
	if err := s.Store.RetryAttribution(ctx, s.Now()); err != nil && ctx.Err() == nil {
		s.Log.Warn("could not retry job attribution")
	}
}

func (s *Server) onSettingsChanged(ctx context.Context) {
	select {
	case s.jobs.wake <- struct{}{}:
	default:
	}
}

func (s *Server) seedDemo(ctx context.Context) error { return nil }
