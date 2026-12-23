package server

import (
	"context"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/store"
)

// registeredFleet is the fleet's runner snapshots with their Scope where
// GitHub has them registered (runnerGroupsInventory.registrations): the one
// reader of a runner's scope for matching, counting and advice. Job
// attribution keeps the reported scope (internal/store).
type registeredFleet struct {
	rows     []store.RunnerRow
	ids      []runnerIdentity // per row, for groups.matcher
	reported []string         // per row, the agent's scope when GitHub's differs
	groups   runnerGroupsInventory
}

func (s *Server) registeredRunners(ctx context.Context, now time.Time) (registeredFleet, error) {
	rows, err := s.Store.AllRunners(ctx)
	if err != nil {
		return registeredFleet{}, err
	}
	// Groups are extra evidence: an unreadable credential or snapshot leaves
	// what the agents report, never a failed fleet page.
	groups, err := s.runnerGroupInventory(ctx, now)
	if err != nil {
		s.Log.Warn("runner group inventory unavailable; org runner labels are unknown", "err", err)
		groups = runnerGroupsInventory{}
	}
	ids := make([]runnerIdentity, len(rows))
	for i, r := range rows {
		owner := r.Scope
		if r.ServiceHint != "" {
			owner = r.ServiceHint
		}
		ids[i] = runnerIdentity{owner: strings.ToLower(owner), name: r.Name, listed: r.Listed}
		if r.GitHubID != nil {
			ids[i].id = *r.GitHubID
		}
	}
	out := registeredFleet{rows: rows, ids: groups.registrations(ids), reported: make([]string, len(rows)), groups: groups}
	for i := range rows {
		if out.ids[i].owner != ids[i].owner {
			out.reported[i] = rows[i].Scope
			rows[i].Scope, _, _ = strings.Cut(rows[i].Scope, "/")
		}
	}
	return out, nil
}

// registeredRows is registeredRunners' rows.
func (s *Server) registeredRows(ctx context.Context) ([]store.RunnerRow, error) {
	reg, err := s.registeredRunners(ctx, s.Now())
	return reg.rows, err
}
