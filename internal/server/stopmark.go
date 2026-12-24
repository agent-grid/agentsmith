package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// stopMarkEvery is how often offline machines are checked against the runner
// rule (SPEC.md §3.2).
const stopMarkEvery = 30 * time.Second

func (s *Server) keepStopMarks(ctx context.Context) {
	t := time.NewTicker(stopMarkEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := s.markStopped(ctx); err != nil && ctx.Err() == nil {
				s.Log.Warn("could not mark stopped machines", "err", err)
			}
		}
	}
}

// markStopped marks each offline, unmarked machine whose every last reported
// runner is stopped on purpose or has a hold label on GitHub now. The mark
// stays when the label goes later.
func (s *Server) markStopped(ctx context.Context) error {
	now := s.Now()
	rows, err := s.Store.ListMachines(ctx)
	if err != nil {
		return err
	}
	candidates := map[string]bool{}
	for _, m := range rows {
		if m.LastSeenAt != nil && !m.Current(now) && m.Rejected == nil && m.Stopped == nil {
			candidates[m.ID] = true
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	hold, err := s.Store.HoldLabels(ctx)
	if err != nil {
		return err
	}
	machines, listing, err := s.loadFleet(ctx, nil)
	if err != nil {
		return err
	}
	held := func(r routeRunner) bool {
		// Only what GitHub says now: not the agent's labels, not an old list.
		if !listing.lists[strings.ToLower(r.scope)].fresh {
			return false
		}
		return slices.ContainsFunc(r.ghLabels, func(l string) bool {
			return slices.ContainsFunc(hold, func(h string) bool { return strings.EqualFold(h, l) })
		})
	}
	for _, m := range machines {
		if !candidates[m.row.ID] || len(m.runners) == 0 ||
			slices.ContainsFunc(m.runners, func(r routeRunner) bool { return !r.stopped && !held(r) }) {
			continue
		}
		if err := s.Store.SetMachineStopped(ctx, m.row.ID, api.StoppedByRunners, store.Unix(now)); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	return nil
}

// handleStopMark: POST and DELETE /api/ui/machines/{id}/stop-mark.
func (s *Server) handleStopMark(w http.ResponseWriter, r *http.Request) {
	id, on := r.PathValue("id"), r.Method == http.MethodPost
	if on {
		m, err := s.Store.GetMachine(r.Context(), id)
		if err == nil && m.Current(s.Now()) {
			writeError(w, http.StatusConflict, "machine_online", "This machine is online.")
			return
		}
	}
	err := s.Store.UserStopMark(r.Context(), id, on, store.DrainActor{Actor: store.ActorDashboard, IP: clientIP(r)})
	if errors.Is(err, store.ErrNotFound) {
		notFound(w)
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	if m, ok := s.machineOr404(w, r); ok {
		writeJSON(w, http.StatusOK, m)
	}
}
