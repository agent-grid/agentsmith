package store

import (
	"context"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// demoDrainMachine is the demo machine shown draining (`server --demo`).
const demoDrainMachine = "mini-2"

// SeedDemoDrain drains one demo machine until its next reboot, as if its
// agent had applied the drain: one managed runner being stopped and one
// read-only runner still listening.
func (s *Store) SeedDemoDrain(ctx context.Context, now time.Time) error {
	change, err := s.SetDrain(ctx, demoDrainMachine, api.UntilReboot, DrainActor{Actor: ActorCLI}, now.Add(-4*time.Minute), false)
	if err != nil {
		return err
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE machines SET drain_capable = 1, drain_reported_rev = ?, drain_reported_state = ?,
		drain_reported_at = last_seen_at, drain_boot = 'abcdefabcdef', drain_reported_boot = 'abcdefabcdef' WHERE id = ?`,
		change.Rev, api.ReportDraining, demoDrainMachine); err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `UPDATE runners SET drain = CASE WHEN managed = 1 THEN ? ELSE ? END,
		signalled_at = CASE WHEN managed = 1 THEN ? END WHERE machine_id = ?`,
		api.RunnerStopping, api.RunnerListening, Unix(now.Add(-20*time.Second)), demoDrainMachine)
	return err
}

// RefreshDemoDrain keeps the demo drain's report as fresh as its heartbeat.
func (s *Store) RefreshDemoDrain(ctx context.Context) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE machines SET drain_reported_at = last_seen_at
		WHERE id = ? AND drain_desired = 'drain' AND drain_reported_rev = drain_rev`, demoDrainMachine)
	return err
}
