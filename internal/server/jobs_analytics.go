package server

import (
	"net/http"
	"time"

	"github.com/agent-grid/agentsmith/internal/analytics"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

func (s *Server) repos(w http.ResponseWriter, r *http.Request) {
	_, d, ok := parseWindow(w, r, "7d")
	if !ok {
		return
	}
	ctx := r.Context()
	now := s.Now().UTC()
	jobs, err := s.Store.QueryJobs(ctx, store.JobQuery{From: now.Add(-d), To: now})
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, api.List[api.RepoRollup]{Items: analytics.Repos(jobs, settings.WatchedRepos)})
}

func (s *Server) benchmarks(w http.ResponseWriter, r *http.Request) {
	window, d, ok := parseWindow(w, r, "7d")
	if !ok {
		return
	}
	now := s.Now().UTC()
	jobs, err := s.Store.QueryJobs(r.Context(), store.JobQuery{From: now.Add(-d), To: now, RanOn: api.RanOnFleet})
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	params := r.URL.Query()
	writeJSON(w, http.StatusOK, analytics.Benchmarks(jobs, window, params.Get("repo"), params.Get("workflow")))
}

func (s *Server) capacity(w http.ResponseWriter, r *http.Request) {
	window, d, ok := parseWindow(w, r, "7d")
	if !ok {
		return
	}
	ctx := r.Context()
	now := s.Now().UTC()
	from := now.Add(-d)
	sampleWindow := d
	if d > 7*24*time.Hour {
		window, sampleWindow = "7d", 7*24*time.Hour
	}
	jobs, err := s.Store.QueryJobs(ctx, store.JobQuery{From: from, To: now})
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	samples, err := s.Store.JobSamples(ctx, now.Add(-sampleWindow), now)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	machines, err := s.Store.JobMachines(ctx)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	merges, err := s.Store.JobMergeCount(ctx, settings.WatchedRepos, from, now)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	attempts, err := s.Store.JobWorkflowAttempts(ctx, from, now)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, analytics.Capacity(analytics.CapacityInput{Window: window, JobWindow: d, Jobs: jobs,
		Samples: samples, Machines: machines, Attempts: attempts, Merges: merges, Target: settings.MergesPerDayTarget}))
}
