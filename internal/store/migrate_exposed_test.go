package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// exposedMigration is the version that adds runners.exposed (SPEC.md §3.6).
const exposedMigration = 18

func schemaVersion(t *testing.T, s *Store) int {
	t.Helper()
	var v int
	if err := s.DB.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func hasColumn(t *testing.T, s *Store, table, column string) bool {
	t.Helper()
	rows, err := s.DB.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		if name == column {
			return true
		}
	}
	return false
}

// The exposure column is the last migration, after v17 (nullable load
// averages), and applies in order both to a fresh database and to one
// already at v17, keeping that database's runner rows.
func TestMigrateExposedAfterV17(t *testing.T) {
	if len(migrations) != exposedMigration || !strings.Contains(migrations[exposedMigration-1], "ADD COLUMN exposed ") {
		t.Fatalf("runners.exposed must be migration v%d, the last of %d", exposedMigration, len(migrations))
	}
	if !strings.Contains(migrations[exposedMigration-2], "samples_v17") {
		t.Fatal("v17 must be the samples rebuild for nullable load averages")
	}
	ctx := context.Background()

	fresh, err := Open(filepath.Join(t.TempDir(), "fresh.db"))
	if err != nil {
		t.Fatal(err)
	}
	if v := schemaVersion(t, fresh); v != exposedMigration || !hasColumn(t, fresh, "runners", "exposed") {
		t.Fatalf("fresh database at v%d", v)
	}
	fresh.Close()

	path := filepath.Join(t.TempDir(), "v17.db")
	all := migrations
	migrations = all[:exposedMigration-1]
	old, err := Open(path)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	if v := schemaVersion(t, old); v != exposedMigration-1 || hasColumn(t, old, "runners", "exposed") {
		t.Fatalf("setup database at v%d", v)
	}
	for _, q := range []string{
		`INSERT INTO machines (id, display_name, token_hash, agent_version, created_at, last_seen_at) VALUES ('m_1', 'build-1', 'hash-1', 'v0.3.0', 1, 2)`,
		`INSERT INTO runners (machine_id, root_hash, name, listener, first_seen_at, last_seen_at) VALUES ('m_1', 'aaaaaaaaaaaa', 'build-1-a', 1, 1, 2)`,
	} {
		if _, err := old.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	old.Close()

	for range 2 { // migrate, then reopen
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if v := schemaVersion(t, s); v != exposedMigration || !hasColumn(t, s, "runners", "exposed") {
			t.Fatalf("migrated database at v%d", v)
		}
		runners, err := s.ListRunners(ctx, "m_1")
		if err != nil || len(runners) != 1 || runners[0].Name != "build-1-a" || runners[0].Exposed != nil {
			t.Fatalf("runners after migration: %+v %v", runners, err)
		}
		s.Close()
	}
}
