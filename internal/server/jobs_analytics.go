package server

import (
	"net/http"
	"strings"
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
	writeJSON(w, http.StatusOK, api.List[api.RepoRollup]{Items: analytics.Repos(jobs, store.CanonicalJobRepos(settings.WatchedRepos))})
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
	writeJSON(w, http.StatusOK, analytics.Benchmarks(jobs, window, strings.ToLower(params.Get("repo")), params.Get("workflow")))
}

func (s *Server) capacity(w http.ResponseWriter, r *http.Request) {
	window, d, ok := jobDashboardWindow(w, r, "7d")
	if !ok {
		return
	}
	ctx := r.Context()
	now := s.Now().UTC()
	from := now.Add(-d)
	jobs, err := s.Store.QueryJobs(ctx, store.JobQuery{From: from, To: now})
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	samples, err := s.Store.JobSamples(ctx, from, now)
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
	intervals, err := s.Store.DrainIntervals(ctx, from, now)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	draining, err := s.Store.JobDrainingMachines(ctx)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, analytics.Capacity(analytics.CapacityInput{Window: window, JobWindow: d, Jobs: jobs,
		Samples: samples, Machines: machines, Attempts: attempts, Merges: merges, Target: settings.MergesPerDayTarget,
		End: now, Drains: intervals, Draining: draining}))
}

func jobDashboardWindow(w http.ResponseWriter, r *http.Request, def string) (string, time.Duration, bool) {
	name, d, ok := parseWindow(w, r, def)
	if d > windows["7d"] {
		return "7d", windows["7d"], ok
	}
	return name, d, ok
}
