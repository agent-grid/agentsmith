package server

import (
	"context"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/scaler"
)

// observeStarts reuses the decision's fleet and the lists already read.
// Timing failures never change a decision or cause another provider call.
func (s *Server) observeStarts(ctx context.Context, p waitPicture) {
	starts, err := s.Store.WaitingStarts(ctx)
	if err != nil {
		s.Log.Warn("could not look up starts waiting for runners", "err", err)
		return
	}
	if len(starts) == 0 {
		return
	}
	now := s.Now()
	s.newestLists(now, &p, true)
	byID := map[string]routeMachine{}
	for _, m := range p.machines {
		byID[m.row.ID] = m
	}
	for _, a := range starts {
		var ready, matching time.Time
		need := newNeed(a.Trigger.Repo, a.Trigger.Labels)
		m := byID[a.Machine]
		called := m.row.LastSeenAt != nil && m.row.LastSeenAt.Truncate(time.Second).After(a.After)
		for _, r := range m.runners {
			list := p.listing.lists[strings.ToLower(r.scope)]
			at := list.at.Truncate(time.Second)
			if !r.listed || !r.ghOnline || !list.fresh || list.old || at.After(now) || !at.After(a.After) {
				continue
			}
			// A runner from the previous boot may still be listed online.
			if !called && !a.Off.IsZero() && at.Sub(a.Off) <= scaler.LateOffline {
				continue
			}
			if ready.IsZero() || at.Before(ready) {
				ready = at
			}
			if !list.noAccess && need.meets(r.routing(a.Machine)) && (matching.IsZero() || at.Before(matching)) {
				matching = at
			}
		}
		if !ready.IsZero() {
			if err := s.Store.ObserveRunners(ctx, a.ID, ready, matching); err != nil {
				s.Log.Warn("could not record when runners came online", "row", a.ID, "err", err)
			}
		}
	}
}
