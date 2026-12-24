package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// Who replaces whose mark, a user's removal holding against the others, and a
// heartbeat ending all of it.
func TestMachineStopMark(t *testing.T) {
	t.Parallel()
	s, ctx := openTokens(t), context.Background()
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO machines (id, display_name, token_hash, created_at, last_seen_at) VALUES ('m_1', 'build-1', 'h', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	mark := func() string {
		var by string
		var at int64
		if err := s.DB.QueryRowContext(ctx, `SELECT stopped_at, stopped_by FROM machines WHERE id = 'm_1'`).Scan(&at, &by); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%d %s", at, by)
	}
	set := func(by string, at int64) func() error {
		return func() error { return s.SetMachineStopped(ctx, "m_1", by, at) }
	}
	user := func(on bool) func() error {
		return func() error { return s.UserStopMark(ctx, "m_1", on, DrainActor{Actor: ActorDashboard}) }
	}
	s.Clock = func() time.Time { return time.Unix(50, 0) }
	for i, step := range []struct {
		do   func() error
		want string
	}{
		{set(api.StoppedByRunners, 10), "10 runners"},
		{set(api.StoppedByRunners, 11), "10 runners"},
		{set(api.StoppedByScaler, 20), "20 scaler"},
		{set(api.StoppedByRunners, 21), "20 scaler"},
		{user(true), "50 user"},
		{set(api.StoppedByScaler, 60), "50 user"},
		{set(api.StoppedByRunners, 61), "50 user"},
		{user(false), "0 user"},
		{set(api.StoppedByRunners, 70), "0 user"},
		{set(api.StoppedByScaler, 71), "0 user"},
		{user(true), "50 user"},
		{func() error { return s.ClearMachineStopped(ctx, "m_1") }, "0 "},
		{set(api.StoppedByRunners, 80), "80 runners"},
		{func() error {
			_, err := s.ApplyHeartbeat(ctx, "m_1", time.Unix(100, 0), api.Heartbeat{SentAt: time.Unix(100, 0)})
			return err
		}, "0 "},
	} {
		if err := step.do(); err != nil {
			t.Fatal(i, err)
		}
		if got := mark(); got != step.want {
			t.Fatalf("step %d: %q, want %q", i, got, step.want)
		}
	}
	if err := s.SetMachineStopped(ctx, "m_1", "other", 1); err == nil {
		t.Error("an unknown source was stored")
	}
	if err := s.SetMachineStopped(ctx, "m_none", api.StoppedByScaler, 1); err != ErrNotFound {
		t.Error("missing machine:", err)
	}
	if got, err := s.HoldLabels(ctx); err != nil || len(got) != 0 {
		t.Error("unset hold labels:", got, err)
	}
	if err := s.PutSetting(ctx, "scaler", map[string]any{"mode": "off", "hold_labels": []string{"hold"}}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.HoldLabels(ctx); err != nil || len(got) != 1 || got[0] != "hold" {
		t.Error("hold labels:", got, err)
	}
}
