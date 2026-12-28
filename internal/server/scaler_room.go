package server

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/scaler"
)

// A negative fit must be conclusive for every waiting route. In particular,
// the organization list can refresh labels but cannot refresh access. An
// omitted repo of the same owner is still possible under routing.Access.
func roomRoutes(now time.Time, m routeMachine, demand []scaler.Demand, needs map[string]need, ambiguous map[string]bool) bool {
	for _, r := range m.runners {
		if r.githubID <= 0 || r.scope == "" || r.hinted || len(r.labels) == 0 ||
			m.current && (m.row.LastSeenAt == nil || r.snapshotAt != m.row.LastSeenAt.Unix()) ||
			!strings.Contains(r.scope, "/") && !recent(now, r.accessAt) {
			return false
		}
		for _, w := range demand {
			n := needs[w.Requires]
			if _, possible := routing.Access(r.scope, r.repos, n.repo); possible || ambiguous[w.Requires] || n.repo == "" {
				return false
			}
		}
	}
	return len(m.runners) > 0
}

// A cap stop has one waiting job, unlike a normal stop. Its ID is evidence
// to check, never an assignment or a promise that it will still be waiting.
func roomStop(row *api.ScalerAction) bool {
	return row.Action == "stop" && len(row.Demand) > 0
}

func (s *Server) roomJob(ctx context.Context, client *github.Client, row *api.ScalerAction, jobs stopJobs) error {
	repo, _, ok := strings.Cut(row.Requires, ": ")
	if !ok || len(row.Demand) != 1 || !slices.Contains([]string{scaler.MaxOn, scaler.MaxUSD}, row.Detail) {
		return errNewRun
	}
	id, err := strconv.ParseInt(row.Demand[0], 10, 64)
	if err != nil || id <= 0 {
		return errNewRun
	}
	// The trigger can belong to a repository this machine cannot serve.
	// If we did see it, even an assignment elsewhere breaks the deadlock.
	for _, j := range jobs[repo] {
		if j.ID == id && (j.Status != "queued" || j.RunnerID != nil && *j.RunnerID != 0 ||
			j.RunnerName != "" || newNeed(repo, j.Labels).String() != row.Requires) {
			return errNewRun
		}
	}
	state, err := s.jobWaits(ctx, client, repo, id, row.Requires)
	if err == nil && state != jobReady {
		return errNewRun
	}
	return err
}
