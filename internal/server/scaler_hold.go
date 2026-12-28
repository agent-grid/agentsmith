package server

import (
	"context"

	"github.com/agent-grid/agentsmith/internal/store"
)

// openHold is the hold under which the machine may be stopped, 0 for none. Who
// owns the machine's runners puts it on; AgentSmith changes none (SPEC.md §3.10
// "The hold before a stop").
func (s *Server) openHold(ctx context.Context, machine string) (int64, error) {
	holds, err := s.Store.ScalerHolds(ctx)
	for _, h := range holds {
		if h.MachineID == machine && h.Phase == store.HoldWanted {
			return h.ID, nil
		}
	}
	return 0, err
}
