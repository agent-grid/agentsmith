package server

// Drain (#78, SPEC.md §3.4): the machine's drain view, its writes, and the
// one "safe to reboot" rule shared by the machine page, Overview,
// `server drain --wait` and revoke.

import (
	"context"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// drainSummaries is Overview.Draining: one entry per machine with a drain,
// by name.
func (s *Server) drainSummaries(ctx context.Context, now time.Time) ([]api.DrainSummary, error) {
	return []api.DrainSummary{}, nil
}
