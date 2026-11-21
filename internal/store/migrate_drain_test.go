package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// TestMigrateV2ToV3 is the drain migration (SPEC.md §10): a populated v2
// database migrates, reopens, keeps its samples, jobs and runner identities,
// and every machine serves at rev 0 with no report and no streak. The v2
// binary then refuses it.
func TestMigrateV2ToV3(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "agentsmith.db")
	all := migrations
	defer func() { migrations = all }()

	migrations = all[:2]
	old, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO machines (id, display_name, token_hash, created_at, last_seen_at, protocol_version) VALUES ('m_1', 'build-1', 'h1', 1, 2, 2)`,
		`INSERT INTO runners (machine_id, root_hash, name, github_runner_id, listener, managed, first_seen_at, last_seen_at) VALUES ('m_1', 'aaaaaaaaaaaa', 'build-1-abcd', 77, 1, 1, 1, 2)`,
		`INSERT INTO samples (machine_id, t, cpu_pct, load1, load5, load15, mem_used, swap_used, disk_total, disk_used) VALUES ('m_1', 100, 5, 0, 0, 0, 1, 0, 10, 1)`,
		`INSERT INTO jobs (id, run_id, repo, name, status, created_at, machine_id, runner_id) VALUES (9, 1, 'acme/web', 'build', 'completed', 50, 'm_1', 77)`,
	} {
		if _, err := old.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	old.Close()

	migrations = all
	for range 2 { // migrate, then reopen
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		d, err := s.MachineDrain(ctx, "m_1")
		if err != nil {
			t.Fatal(err)
		}
		if d.Desired != api.DesiredServe || d.Rev != 0 || d.ReportedRev != nil || d.ReadyRev != nil || d.ReadyScans != 0 || d.Until != "" {
			t.Fatalf("defaults: %+v", d)
		}
		var samples, jobs int
		var gid int64
		_ = s.DB.QueryRow(`SELECT COUNT(*) FROM samples`).Scan(&samples)
		_ = s.DB.QueryRow(`SELECT COUNT(*) FROM jobs`).Scan(&jobs)
		_ = s.DB.QueryRow(`SELECT github_runner_id FROM runners WHERE root_hash = 'aaaaaaaaaaaa'`).Scan(&gid)
		if samples != 1 || jobs != 1 || gid != 77 {
			t.Fatalf("lost data: samples %d jobs %d runner id %d", samples, jobs, gid)
		}
		if ready, err := s.DrainReady(ctx, "m_1", time.Unix(3, 0)); err != nil || ready {
			t.Fatal("a migrated machine reads drained")
		}
		s.Close()
	}
	migrations = all[:2]
	if s, err := Open(path); err == nil {
		s.Close()
		t.Fatal("the v2 binary opened the v3 database")
	}
}

// TestDrainBackupUnderWALAndRestore is the backup note of SPEC.md §10: with
// the server writing and the WAL not checkpointed, a row committed just before
// the backup is in a VACUUM INTO backup and in a stop, checkpoint and copy
// backup, and missing from a plain copy of agentsmith.db. The verified backup,
// put back with the three live files moved aside, opens with the old server
// and the old CLI (both open the store the same way), which see schema v2
// and that row.
func TestDrainBackupUnderWALAndRestore(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "agentsmith.db")
	all := migrations
	defer func() { migrations = all }()

	migrations = all[:2]
	live, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := live.DB.ExecContext(ctx, `INSERT INTO machines (id, display_name, token_hash, created_at) VALUES ('m_last', 'build-9', 'h', 1)`); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path + "-wal"); err != nil || info.Size() == 0 {
		t.Fatalf("setup: the row should still be in the WAL (%v)", err)
	}
	plain := filepath.Join(t.TempDir(), "agentsmith.db")
	copyFile(t, path, plain)
	vacuumed := filepath.Join(t.TempDir(), "agentsmith.db")
	if _, err := live.DB.ExecContext(ctx, `VACUUM INTO ?`, vacuumed); err != nil {
		t.Fatal(err)
	}
	if _, err := live.DB.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	live.Close()
	stopped := filepath.Join(t.TempDir(), "agentsmith.db")
	copyFile(t, path, stopped)

	// The new binary migrates the live database.
	migrations = all
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()

	has := func(backup string) (bool, int) {
		t.Helper()
		var n, version int
		b, err := Open(backup)
		if err != nil {
			t.Fatalf("open %s: %v", backup, err)
		}
		defer b.Close()
		var check string
		if err := b.DB.QueryRow(`PRAGMA integrity_check`).Scan(&check); err != nil || check != "ok" {
			t.Fatalf("integrity_check %q %v", check, err)
		}
		_ = b.DB.QueryRow(`SELECT COUNT(*) FROM machines WHERE id = 'm_last'`).Scan(&n)
		_ = b.DB.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&version)
		return n == 1, version
	}
	migrations = all[:2] // the old server and the old CLI
	if ok, _ := has(plain); ok {
		t.Fatal("a plain copy kept the row still in the WAL; the negative case did not reproduce")
	}
	for _, backup := range []string{vacuumed, stopped} {
		if ok, version := has(backup); !ok || version != 2 {
			t.Fatalf("%s: row %t, schema v%d", backup, ok, version)
		}
	}

	// Restore: move the three live files aside, put the backup in place.
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if _, err := os.Stat(path + suffix); err == nil {
			if err := os.Rename(path+suffix, path+suffix+".aside"); err != nil {
				t.Fatal(err)
			}
		}
	}
	copyFile(t, vacuumed, path)
	if ok, version := has(path); !ok || version != 2 {
		t.Fatalf("restored: row %t, schema v%d", ok, version)
	}
}
