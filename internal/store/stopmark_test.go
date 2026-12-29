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
		{set(api.StoppedByRunners, 1000), "1000 runners"},
		{set(api.StoppedByRunners, 1001), "1000 runners"},
		{set(api.StoppedByScaler, 2000), "2000 scaler"},
		{set(api.StoppedByRunners, 2001), "2000 scaler"},
		{user(true), "50 user"},
		{set(api.StoppedByScaler, 3000), "50 user"},
		{set(api.StoppedByRunners, 3001), "50 user"},
		{user(false), "0 user"},
		{set(api.StoppedByRunners, 4000), "0 user"},
		// The scaler's machine will not report, so a removal does not block it.
		{set(api.StoppedByScaler, 4001), "4001 scaler"},
		{user(true), "50 user"},
		{func() error { return s.ClearMachineStopped(ctx, "m_1") }, "0 "},
		{set(api.StoppedByRunners, 5000), "5000 runners"},
		{func() error {
			_, err := s.ApplyHeartbeat(ctx, "m_1", time.Unix(6000, 0), api.Heartbeat{SentAt: time.Unix(6000, 0)})
			return err
		}, "0 "},
		// The rule read the machine as offline before this report: it loses.
		{set(api.StoppedByRunners, 5999), "0 "},
		{set(api.StoppedByRunners, 6030), "0 "},
		{set(api.StoppedByRunners, 6031), "6031 runners"},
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

// A report ends the stop mark whatever the refusal beside it, and the refusal
// only when it is from an earlier second.
func TestHeartbeatEndsStopMarkBesideRefusal(t *testing.T) {
	t.Parallel()
	s, ctx := openTokens(t), context.Background()
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO machines (id, display_name, token_hash, created_at) VALUES ('m_1', 'build-1', 'h', 1)`); err != nil {
		t.Fatal(err)
	}
	const refused, kept = "0  protocol 90 100", "0   0 0"
	for i, tc := range []struct {
		stoppedAt int64
		stoppedBy string
		refusal   bool
		at        int64
		want      string
	}{
		{80, api.StoppedByScaler, true, 100, refused}, // the same second
		{80, api.StoppedByScaler, true, 99, refused},
		{80, api.StoppedByScaler, true, 101, kept},
		{0, api.StoppedByUser, true, 100, refused}, // a user's removal
		{0, "", true, 100, refused},
		{0, "", true, 101, kept},
		{80, api.StoppedByRunners, false, 100, kept},
	} {
		var reason string
		var since, last any
		if tc.refusal {
			reason, since, last = "protocol", 90, 100
		}
		if _, err := s.DB.ExecContext(ctx, `UPDATE machines SET last_seen_at = NULL, heartbeat_received_ns = NULL, stopped_at = ?, stopped_by = ?,
			rejected_reason = ?, rejected_since = ?, rejected_last_at = ? WHERE id = 'm_1'`, tc.stoppedAt, tc.stoppedBy, reason, since, last); err != nil {
			t.Fatal(err)
		}
		at := time.Unix(tc.at, 0)
		s.Clock = func() time.Time { return at }
		if _, err := s.ApplyHeartbeat(ctx, "m_1", at, api.Heartbeat{SentAt: at}); err != nil {
			t.Fatal(i, err)
		}
		var got string
		if err := s.DB.QueryRowContext(ctx, `SELECT stopped_at || ' ' || stopped_by || ' ' || rejected_reason || ' ' ||
			ifnull(rejected_since, 0) || ' ' || ifnull(rejected_last_at, 0) FROM machines WHERE id = 'm_1'`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != tc.want {
			t.Errorf("case %d: %q, want %q", i, got, tc.want)
		}
	}
}
