package store

import (
	"context"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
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

// Windows attribution shipped in v13. Label freshness must upgrade both
// that database and the previous schema without replacing existing rows.
func TestMigrateRunnerLabelFreshness(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version int
	}{
		{"before Windows attribution", 12},
		{"with Windows attribution", 13},
		{"with runner-label freshness", 14},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			now := time.Date(2026, 1, 5, 16, 0, 0, 0, time.UTC)
			path := filepath.Join(t.TempDir(), "agentsmith.db")
			all := migrations
			migrations = all[:tc.version]
			old, err := Open(path)
			migrations = all
			if err != nil {
				t.Fatal(err)
			}
			exec := func(q string, args ...any) {
				t.Helper()
				if _, err := old.DB.ExecContext(ctx, q, args...); err != nil {
					old.Close()
					t.Fatal(err)
				}
			}
			exec(`INSERT INTO machines (id, display_name, os, token_hash, created_at, last_seen_at, runners_sent_at)
				VALUES ('m_1', 'Build 1', 'windows', 'hash-1', ?, ?, ?)`, now.Unix(), now.Unix(), now.Unix())
			exec(`INSERT INTO runners (machine_id, root_hash, name, listener, busy, labels_json, first_seen_at, last_seen_at)
				VALUES ('m_1', 'aaaaaaaaaaaa', 'build-1-pr', 1, 1, '["local-ci"]', ?, ?)`, now.Unix(), now.Unix())
			exec(`INSERT INTO jobs (id, run_id, repo, name, status, created_at, runner_id, runner_name, ran_on, machine_id)
				VALUES (7, 1, 'acme/web', 'Build', 'completed', ?, 42, 'build-1-pr', 'fleet', 'm_1')`, now.Unix())
			if tc.version >= 13 {
				exec(`UPDATE runners SET identity_source = 'service', service_scope_hint = 'acme-web' WHERE machine_id = 'm_1'`)
			}
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}

			s, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			groups, err := s.RunnerGroupSnapshots(ctx, []string{"acme"})
			if err != nil || len(groups) != 0 {
				t.Fatalf("group evidence after upgrade: %v, %v", groups, err)
			}
			var schema, indexes int
			if err := s.DB.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&schema); err != nil || schema != len(migrations) {
				t.Fatalf("migrated schema: %d, %v", schema, err)
			}
			if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index'
				AND name IN ('jobs_by_repo_runner', 'gh_runners_by_repo_name')`).Scan(&indexes); err != nil || indexes != 2 {
				t.Fatalf("Windows attribution indexes: %d, %v", indexes, err)
			}
			wantSource, wantHint := "", ""
			if tc.version >= 13 {
				wantSource, wantHint = "service", "acme-web"
			}
			runners, err := s.ListRunners(ctx, "m_1")
			if err != nil || len(runners) != 1 || runners[0].IdentitySource != wantSource || runners[0].ServiceScopeHint != wantHint {
				t.Fatalf("stored runner identity: %+v, %v", runners, err)
			}
			jobs, err := s.QueryJobs(ctx, JobQuery{ID: 7})
			if err != nil || len(jobs) != 1 || jobs[0].MachineID != "m_1" || jobs[0].RanOn != api.RanOnFleet {
				t.Fatalf("stored job attribution: %+v, %v", jobs, err)
			}
			runnerLabels, err := s.RunnerLabelSnapshots(ctx, now)
			if err != nil || len(runnerLabels) != 1 || !runnerLabels[0].Serving || runnerLabels[0].Current ||
				!slices.Equal(runnerLabels[0].Labels, []string{"local-ci"}) {
				t.Fatalf("retained inventory should have labels and unknown live status: %+v, %v", runnerLabels, err)
			}
		})
	}
}
