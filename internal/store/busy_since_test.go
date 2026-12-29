package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// v49 adds busy_since. A runner that was busy before has none, until the next
// heartbeat that has it busy.
func TestMigrateBusySince(t *testing.T) {
	const version = 49
	if len(migrations) < version || !strings.Contains(migrations[version-1], "ALTER TABLE runners ADD COLUMN busy_since ") {
		t.Fatalf("runners.busy_since must be migration v%d, among %d", version, len(migrations))
	}
	path := filepath.Join(t.TempDir(), "agentsmith.db")
	all := migrations
	migrations = all[:version-1]
	old, err := Open(path)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO machines (id, display_name, token_hash, created_at, last_seen_at) VALUES ('m_a', 'build-1', 'hash-1', 1, 2)`,
		`INSERT INTO runners (machine_id, root_hash, name, scope, listener, busy, managed, version, labels_json, first_seen_at, last_seen_at)
		 VALUES ('m_a', 'r1', 'build-1-a', 'acme/web', 1, 1, 0, '2.0', '[]', 1, 195)`,
	} {
		if _, err := old.DB.Exec(q); err != nil {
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
	if since := busySince(t, s); since.Valid {
		t.Fatalf("old row: busy since %d, want not known", since.Int64)
	}
	now := time.Unix(200, 0)
	if _, err := s.ApplyHeartbeat(t.Context(), "m_a", now, api.Heartbeat{SentAt: now, RunnersOK: true,
		Runners: []api.RunnerState{{RootHash: "r1", Name: "build-1-a", Scope: "acme/web", Listener: true, Busy: true}}}); err != nil {
		t.Fatal(err)
	}
	if since := busySince(t, s); since.Int64 != 200 {
		t.Fatalf("after a heartbeat: busy since %v, want 200", since)
	}
}

func busySince(t *testing.T, s *Store) (since sql.NullInt64) {
	t.Helper()
	if err := s.DB.QueryRow(`SELECT busy_since FROM runners`).Scan(&since); err != nil {
		t.Fatal(err)
	}
	return since
}

// busy_since is the first of the busy reports in a row: an idle one, a silence
// over 30 s, a boot, another runner in the same directory and a clock that was set
// back each end the row.
func TestBusySince(t *testing.T) {
	s, at, _ := listFixture(t)
	const idle = -1
	name := "build-1-a"
	for i, c := range []struct {
		what         string
		now          int
		busy         bool
		uptime, want int
	}{
		{"idle", 0, false, 0, idle},
		{"busy", 10, true, 0, 10},
		{"busy again", 20, true, 0, 10},
		{"after 30 s", 50, true, 0, 10},
		{"after 31 s", 81, true, 0, 81},
		{"idle again", 90, false, 0, idle},
		{"busy after it", 100, true, 1000, 100},
		{"booted since", 120, true, 5, 120},
		{"no boot since", 130, true, 15, 120},
		{"another runner", 140, true, 25, 140},
		{"the clock was set back", 125, true, 0, 125},
		{"goes on", 150, true, 0, 125},
		{"set back to after it began", 130, true, 0, 130},
	} {
		if c.what == "another runner" {
			name = "build-1-b"
		}
		s.Clock = func() time.Time { return at(c.now) }
		if _, err := s.ApplyHeartbeat(t.Context(), "m_a", at(c.now), api.Heartbeat{SentAt: at(200 + i), Host: api.Host{OS: "linux", UptimeS: uint64(c.uptime)}, RunnersOK: true,
			Runners: []api.RunnerState{{RootHash: "000000000001", Name: name, Listener: true, Busy: c.busy}}}); err != nil {
			t.Fatal(err)
		}
		got := idle
		if since := busySince(t, s); since.Valid {
			got = int(since.Int64 - at(0).Unix())
		}
		if got != c.want {
			t.Errorf("%s, at %d: busy since %d, want %d", c.what, c.now, got, c.want)
		}
	}
}
