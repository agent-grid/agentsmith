package store

import (
	"context"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// TestMigrateV1ToV2 opens a populated v1 database with this binary: v2 is
// applied, existing rows read as protocol 1 with no refusal, and the
// credential, runner rows and job attribution are untouched across reopens.
func TestMigrateV1ToV2(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agentsmith.db")
	all := migrations
	migrations = all[:1]
	s1, err := Open(path)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO machines (id, display_name, token_hash, agent_version, created_at, last_seen_at) VALUES ('m_1', 'build-1', 'hash-1', 'v0.3.0', 1, 2)`,
		`INSERT INTO runners (machine_id, root_hash, name, github_runner_id, listener, first_seen_at, last_seen_at) VALUES ('m_1', 'aaaaaaaaaaaa', 'build-1-a', 42, 1, 1, 2)`,
		`INSERT INTO jobs (id, run_id, repo, name, status, created_at, runner_id, ran_on, machine_id) VALUES (7, 1, 'acme/web', 'test', 'completed', 1, 42, 'fleet', 'm_1')`,
	} {
		if _, err := s1.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	var v int
	_ = s1.DB.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&v)
	if v != 1 {
		t.Fatalf("setup schema v%d", v)
	}
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}

	// A consistent backup of the v1 database, taken before the upgrade.
	backup := path + ".v1"
	copyFile(t, path, backup)

	for i := 0; i < 2; i++ { // migrate, then reopen
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		_ = s.DB.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&v)
		if v != len(migrations) || v < 2 {
			t.Fatalf("schema v%d", v)
		}
		id, err := s.MachineIDByTokenHash(ctx, "hash-1")
		if err != nil || id != "m_1" {
			t.Fatalf("credential: %q %v", id, err)
		}
		m, err := s.GetMachine(ctx, "m_1")
		if err != nil || m.ProtocolVersion != 1 || m.Rejected != nil || m.Host.AgentVersion != "v0.3.0" {
			t.Fatalf("machine: %+v %v", m, err)
		}
		runners, err := s.ListRunners(ctx, "m_1")
		if err != nil || len(runners) != 1 || runners[0].GitHubRunnerID != 42 {
			t.Fatalf("runners: %+v %v", runners, err)
		}
		var machine sql.NullString
		_ = s.DB.QueryRow(`SELECT machine_id FROM jobs WHERE id = 7`).Scan(&machine)
		if machine.String != "m_1" {
			t.Fatalf("job attribution: %+v", machine)
		}
		s.Close()
	}

	// The old binary (v1 only) refuses the migrated database, and opens the
	// backup taken before the upgrade.
	migrations = all[:1]
	defer func() { migrations = all }()
	if s, err := Open(path); err == nil {
		s.Close()
		t.Fatal("a v1 binary opened a v2 database")
	}
	s, err := Open(backup)
	if err != nil {
		t.Fatalf("v1 binary with its backup: %v", err)
	}
	s.Close()
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	in, err := os.Open(from)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		t.Fatal(err)
	}
}
