package server

import (
	"context"
	"net/http"
	"slices"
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
	repos, ok := s.projectFilter(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	now := s.Now().UTC()
	jobs, err := s.Store.QueryJobs(ctx, store.JobQuery{From: now.Add(-d), To: now, Repos: repos})
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	waits, err := s.Store.Waits(ctx, jobs, now.Add(-d), now, store.JobQuery{Repos: repos})
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	watched := store.CanonicalJobRepos(settings.WatchedRepos)
	if len(repos) > 0 {
		// Only the selected repos are listed (SPEC §7.1).
		watched = repos
	}
	writeJSON(w, http.StatusOK, api.List[api.RepoRollup]{Items: analytics.Repos(jobs, waits, watched)})
}

func (s *Server) benchmarks(w http.ResponseWriter, r *http.Request) {
	window, d, ok := parseWindow(w, r, "7d")
	if !ok {
		return
	}
	params := r.URL.Query()
	// repo= picks the benchmark's repo, as before, and with repos= it must
	// be one of them (SPEC §7.1); the choices are the filtered repos.
	pick := strings.ToLower(params.Get("repo"))
	raw := params.Get("repos")
	one := pick
	if raw != "" {
		one = ""
	}
	repos, ok := s.parseProjectFilter(w, r, raw, one)
	if !ok {
		return
	}
	if raw != "" && pick != "" && !slices.Contains(repos, pick) {
		badRequest(w, "repo must be one of repos")
		return
	}
	if raw == "" {
		repos = nil // repo= alone picks; it doesn't narrow the choices
	}
	now := s.Now().UTC()
	query := store.JobQuery{From: now.Add(-d), To: now, Repos: repos}
	if params.Get("scheduled") == "1" {
		query.Event = "schedule"
	}
	jobs, err := s.Store.QueryJobs(r.Context(), query)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, analytics.Benchmarks(jobs, window, pick, params.Get("workflow")))
}

func (s *Server) capacity(w http.ResponseWriter, r *http.Request) {
	window, d, ok := parseWindow(w, r, "7d")
	if !ok {
		return
	}
	// Built from machine samples: 14d and 30d are answered for the last 7
	// days, with effective_window saying so (SPEC.md §5.2).
	eff, ed := sampleSpan(window, d)
	repos, ok := s.projectFilter(w, r)
	if !ok {
		return
	}
	out, err := s.computeCapacity(r.Context(), eff, ed, nil, true, repos...)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	out.Window = window
	writeJSON(w, http.StatusOK, out)
}

// computeCapacity is GET /api/ui/capacity for one window (at most 7 days).
// target, when set, replaces the saved merges-a-day target for this answer
// only (the MCP what-if); it is never saved. demand computes
// Capacity.demand; callers that don't read it pass false.
//
// repos, when set, is the project filter (SPEC §7.1). The answer is still
// the fleet's, from all demand: load, headroom, the pools and the hints
// don't move with a filter, so it never hides a capacity warning. Only
// queue_by_labels narrows to those repos, and project gives their own
// demand and their share of the fleet's.
func (s *Server) computeCapacity(ctx context.Context, window string, d time.Duration, target *float64, demand bool, repos ...string) (api.Capacity, error) {
	now := s.requestNow(ctx)
	from := now.Add(-d)
	jobs, err := s.Store.QueryJobs(ctx, store.JobQuery{From: from, To: now})
	if err != nil {
		return api.Capacity{}, err
	}
	waits, err := s.Store.Waits(ctx, jobs, from, now, store.JobQuery{})
	if err != nil {
		return api.Capacity{}, err
	}
	// Demand also counts fleet jobs created up to demandLookback before the
	// window that were running when it opened or started in it (SPEC §6).
	// Created-at seconds split exactly as the query above.
	var earlier []store.JobRecord
	if demand {
		earlier, err = s.Store.QueryJobs(ctx, store.JobQuery{From: from.Add(-demandLookback), To: from.Add(-time.Second),
			RanOn: api.RanOnFleet, RunningAfter: from})
		if err != nil {
			return api.Capacity{}, err
		}
	}
	step(ctx, "cap_jobs")
	samples, err := s.jobSamples(ctx, from, now)
	if err != nil {
		return api.Capacity{}, err
	}
	step(ctx, "cap_samples")
	machines, err := s.Store.JobMachines(ctx)
	if err != nil {
		return api.Capacity{}, err
	}
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		return api.Capacity{}, err
	}
	merges, err := s.Store.JobMergeCount(ctx, settings.WatchedRepos, from, now)
	if err != nil {
		return api.Capacity{}, err
	}
	attempts, err := s.Store.JobWorkflowAttempts(ctx, from, now)
	if err != nil {
		return api.Capacity{}, err
	}
	intervals, err := s.Store.DrainIntervals(ctx, from, now)
	if err != nil {
		return api.Capacity{}, err
	}
	draining, err := s.Store.JobDrainingMachines(ctx)
	if err != nil {
		return api.Capacity{}, err
	}
	step(ctx, "cap_reads")
	t := settings.MergesPerDayTarget
	if target != nil {
		t = *target
	}
	in := analytics.CapacityInput{Window: window, JobWindow: d, Jobs: jobs, Waits: waits,
		Samples: samples, Machines: machines, Attempts: attempts, Merges: merges, Target: t,
		End: now, Drains: intervals, Draining: draining, Earlier: earlier, NoDemand: !demand}
	out := analytics.Capacity(in)
	out.EffectiveWindow = window // callers set Window to the window asked for
	step(ctx, "cap_model")
	if demand { // the attention list reads only the pools' load
		_, listing, err := s.loadFleet(ctx, nil)
		if err != nil {
			return api.Capacity{}, err
		}
		sync, err := s.Store.JobGitHubStatus(ctx)
		if err != nil {
			return api.Capacity{}, err
		}
		listing.capacityNoAgent(&out, sync.Stale)
	}
	for _, j := range jobs {
		if j.StartedAt != nil && j.QueueS != nil {
			out.JobsStarted++
		}
	}
	if len(repos) == 0 {
		return out, nil
	}

	// The selected repos' demand against the same supply, for their share
	// and their queue rows only.
	in.NoDemand = true // demand is the fleet's, from the pass above
	in.Jobs = slices.DeleteFunc(slices.Clone(jobs), func(j store.JobRecord) bool { return !slices.Contains(repos, strings.ToLower(j.Repo)) })
	in.Waits = slices.DeleteFunc(slices.Clone(waits), func(w store.Wait) bool { return !slices.Contains(repos, strings.ToLower(w.Job.Repo)) })
	in.Attempts = slices.DeleteFunc(slices.Clone(attempts), func(a store.WorkflowAttempt) bool { return !slices.Contains(repos, strings.ToLower(a.Repo)) })
	if in.Merges, err = s.Store.JobMergeCount(ctx, repos, from, now); err != nil {
		return api.Capacity{}, err
	}
	part := analytics.Capacity(in)
	out.QueueByLabels = part.QueueByLabels
	p := &api.CapacityProject{
		MergesPerDayObserved:  part.Fleet.MergesPerDayObserved,
		RunnerMinutesPerMerge: part.Fleet.RunnerMinutesPerMerge,
		RunnerMinutesPerDay:   part.Fleet.RunnerMinutesPerDay,
	}
	if all := out.Fleet.RunnerMinutesPerDay; all > 0 {
		share := 100 * part.Fleet.RunnerMinutesPerDay / all
		p.SharePct = &share
		if out.Fleet.LoadPct != nil {
			pts := *out.Fleet.LoadPct * share / 100
			p.LoadPts = &pts
		}
	}
	out.Repos, out.FleetWide, out.Project = repos, capacityFleetWide, p
	return out, nil
}

// capacityFleetWide: the Capacity fields a project filter can't narrow
// (SPEC §7.1): all of them but queue_by_labels and project. Demand is
// always the full analytics answer's: the project pass's is dropped.
// demandLookback: how far before a window Capacity.demand looks for jobs
// still running when it opens, as the Overview's outside series does.
const demandLookback = 72 * time.Hour

var capacityFleetWide = []string{"merges_per_day_target", "fleet", "pools", "wall_workflow", "wall_p95_s", "jobs_started", "hints", "demand"}
