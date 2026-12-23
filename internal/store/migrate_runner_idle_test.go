package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// v27 adds idle_at and idle_since behind the burst pause (v26). A database that
// already ran v26 gets both, empty, keeps its rows, and the next idle report
// fills them in.
func TestMigrateRunnerIdle(t *testing.T) {
	const idleMigration = 27
	if len(migrations) < idleMigration || !strings.Contains(migrations[idleMigration-1], "ADD COLUMN idle_at ") ||
		!strings.Contains(migrations[idleMigration-2], "CREATE TABLE burst_pause ") {
		t.Fatal("the runner idle times are not v27, behind burst_pause")
	}
	path := filepath.Join(t.TempDir(), "agentsmith.db")
	all := migrations
	migrations = all[:idleMigration-1]
	old, err := Open(path)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO machines (id, display_name, token_hash, created_at, last_seen_at) VALUES ('m_1', 'build-1', 'hash-1', 1, 2)`,
		`INSERT INTO runners (machine_id, root_hash, name, scope, listener, busy, managed, version, labels_json, first_seen_at, last_seen_at)
		 VALUES ('m_1', 'r1', 'build-1-r1', 'acme/web', 1, 0, 0, '2.0', '[]', 1, 2)`,
		`INSERT INTO job_usage (machine_id, root_hash, agent_started_ms, started_ms, ended_ms, cpu_s, peak_cores, mem_peak, mem_avg)
		 VALUES ('m_1', 'r1', 1000, 1000, 2000, 1, 1, 1, 1)`,
	} {
		if _, err := old.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	idle := func() (at, since sql.NullInt64) {
		t.Helper()
		if err := s.DB.QueryRowContext(ctx, `SELECT idle_at, idle_since FROM runners WHERE root_hash = 'r1'`).Scan(&at, &since); err != nil {
			t.Fatal(err)
		}
		return at, since
	}
	if at, since := idle(); at.Valid || since.Valid {
		t.Fatalf("old row: idle_at %v, idle_since %v, want both empty", at, since)
	}
	var usage int
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM job_usage`).Scan(&usage); err != nil || usage != 1 {
		t.Fatalf("job_usage rows %d %v, want 1", usage, err)
	}
	now := time.Unix(200, 0).UTC()
	if _, err := s.ApplyHeartbeat(ctx, "m_1", now, api.Heartbeat{SentAt: now, Host: api.Host{Hostname: "build-1"},
		RunnersOK: true, Runners: []api.RunnerState{{RootHash: "r1", Name: "build-1-r1", Scope: "acme/web", Listener: true}}}); err != nil {
		t.Fatal(err)
	}
	if at, since := idle(); at.Int64 != 200 || since.Int64 != 200 {
		t.Fatalf("after an idle report: idle_at %v, idle_since %v, want 200", at, since)
	}
}
