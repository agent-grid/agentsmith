package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestBackupUnderWALIsConsistent is the backup step of SPEC §9.1 "Server
// upgrade, and the order". The live database is in WAL mode, so committed rows
// can sit in agentsmith.db-wal: a plain copy of agentsmith.db alone loses them
// (the negative case). VACUUM INTO on the live database, and stop + checkpoint
// + copy, both keep every row, pass integrity_check, and open under the old
// (v1) binary after the new binary has migrated the live database to v2.
func TestBackupUnderWALIsConsistent(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "agentsmith.db")
	all := migrations
	defer func() { migrations = all }()

	// The old server (schema v1) is running and has committed rows.
	migrations = all[:1]
	live, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	const rows = 200
	for i := range rows {
		if _, err := live.DB.ExecContext(ctx,
			`INSERT INTO machines (id, display_name, token_hash, created_at) VALUES (?, ?, ?, 1)`,
			fmt.Sprintf("m_%04d", i), "build", fmt.Sprintf("hash-%04d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if info, err := os.Stat(path + "-wal"); err != nil || info.Size() == 0 {
		t.Fatalf("setup: the committed rows should still be in the WAL (%v)", err)
	}

	// Negative case: a plain copy of agentsmith.db while the server runs.
	plain := filepath.Join(t.TempDir(), "agentsmith.db")
	copyFile(t, path, plain)

	// Online: VACUUM INTO while the server runs.
	vacuumed := filepath.Join(t.TempDir(), "agentsmith.db")
	if _, err := live.DB.ExecContext(ctx, `VACUUM INTO ?`, vacuumed); err != nil {
		t.Fatal(err)
	}

	// Offline: stop the writer, checkpoint, check the WAL is empty, then copy.
	if _, err := live.DB.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	if err := live.Close(); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path + "-wal"); err == nil && info.Size() != 0 {
		t.Fatalf("WAL holds %d bytes after the checkpoint and stop", info.Size())
	}
	stopped := filepath.Join(t.TempDir(), "agentsmith.db")
	copyFile(t, path, stopped)

	// The new server migrates the live database to v2; the old one then refuses it.
	migrations = all
	upgraded, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	upgraded.Close()
	migrations = all[:1]
	if s, err := Open(path); err == nil {
		s.Close()
		t.Fatal("the v1 binary opened the migrated database")
	}

	count := func(t *testing.T, backup string) int {
		t.Helper()
		// Restore: the backup alone, with no -wal or -shm beside it, opened by
		// the old (v1) binary.
		for _, suffix := range []string{"-wal", "-shm"} {
			if _, err := os.Stat(backup + suffix); err == nil {
				t.Fatalf("%s left beside the backup", suffix)
			}
		}
		s, err := Open(backup)
		if err != nil {
			t.Fatalf("old binary with the backup: %v", err)
		}
		defer s.Close()
		var check string
		if err := s.DB.QueryRow(`PRAGMA integrity_check`).Scan(&check); err != nil || check != "ok" {
			t.Fatalf("integrity_check: %q %v", check, err)
		}
		var n int
		if err := s.DB.QueryRow(`SELECT COUNT(*) FROM machines`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(t, plain); n == rows {
		t.Fatalf("a plain copy of a live WAL database kept all %d rows; the negative case did not reproduce", n)
	}
	if n := count(t, vacuumed); n != rows {
		t.Fatalf("VACUUM INTO backup has %d of %d rows", n, rows)
	}
	if n := count(t, stopped); n != rows {
		t.Fatalf("stop + checkpoint + copy backup has %d of %d rows", n, rows)
	}
}
