package cloud

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func recoveryFiles(t *testing.T, dir string) func() {
	t.Helper()
	read := func() map[string][]byte {
		files := make(map[string][]byte)
		err := filepath.Walk(dir, func(path string, st os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if st.IsDir() {
				files[path] = nil
				return nil
			}
			files[path], err = os.ReadFile(path)
			return err
		})
		if err != nil {
			t.Fatal("cannot inspect fixture")
		}
		return files
	}
	before := read()
	return func() {
		t.Helper()
		after := read()
		if len(after) != len(before) {
			t.Fatal("file set changed on refusal")
		}
		for path, want := range before {
			if got, ok := after[path]; !ok || !bytes.Equal(got, want) {
				t.Fatal("storage changed on refusal")
			}
		}
	}
}

func TestControlPreflight(t *testing.T) {
	for _, damage := range []string{"absent", "zero", "unversioned", "incomplete", "empty", "partial", "sidecar", "owner", "newer", "missingFleet", "invalidDeletion"} {
		t.Run(damage, func(t *testing.T) {
			s := testServer(t)
			dir := s.Config.DataDir
			path := filepath.Join(dir, "control.db")
			a, b := strings.Repeat("a", 32), strings.Repeat("b", 32)
			opsExec(t, s.DB, "DROP INDEX team_audit_creation")
			seedStoredFleet(t, s, b)
			switch damage {
			case "partial":
				seedStoredFleet(t, s, a)
				opsExec(t, s.DB, "INSERT INTO workspaces VALUES(?,'',1,1)", a)
			case "unversioned":
				opsExec(t, s.DB, "PRAGMA user_version=0")
			case "newer":
				opsExec(t, s.DB, "PRAGMA user_version=2")
			case "owner":
				opsExec(t, s.DB, "INSERT INTO workspaces VALUES(?,'example',1,NULL)", b)
			case "incomplete":
				opsExec(t, s.DB, "INSERT INTO workspaces VALUES(?,'',1,1)", b)
				opsExec(t, s.DB, "DROP TABLE sessions")
			case "invalidDeletion":
				opsExec(t, s.DB, "INSERT INTO workspaces VALUES(?,'',1,0)", b)
			case "missingFleet":
				opsExec(t, s.DB, "INSERT INTO users VALUES(?1,1); INSERT INTO identities VALUES('google','one',?1)", a)
				opsExec(t, s.DB, "INSERT INTO workspaces VALUES(?,'example',1,NULL)", b)
				opsExec(t, s.DB, "INSERT INTO members VALUES(?,?,'owner')", b, a)
				opsExec(t, s.DB, "INSERT INTO device_credentials VALUES(?1,?2,'disabled:'||?1)", randomID(), b)
				if os.Remove(fleetDBPath(dir, b)) != nil {
					t.Fatal("remove fixture")
				}
			}
			if s.DB.Close() != nil {
				t.Fatal("close fixture")
			}
			switch damage {
			case "absent":
				if os.Remove(path) != nil {
					t.Fatal("remove control")
				}
			case "zero":
				if os.Truncate(path, 0) != nil {
					t.Fatal("truncate control")
				}
			case "sidecar":
				if os.Rename(fleetDBPath(dir, b), fleetDBPath(dir, b)+"-wal") != nil {
					t.Fatal("create orphan journal")
				}
			}
			unchanged := recoveryFiles(t, dir)
			for range 2 {
				if db, err := openControl(t.Context(), dir); err == nil {
					db.Close()
					t.Error("opened unsafe control")
				}
				unchanged()
			}
		})
	}
}

func TestSweepRequiresEvidence(t *testing.T) {
	s := testServer(t)
	a, b := strings.Repeat("a", 32), strings.Repeat("b", 32)
	opsExec(t, s.DB, "INSERT INTO workspaces VALUES(?,'',1,1)", a)
	seedStoredFleet(t, s, a)
	seedStoredFleet(t, s, b)
	for range 2 {
		if s.sweep(t.Context()) == nil {
			t.Error("accepted unaccounted fleet")
		}
		if s.destroyFleet(t.Context(), b) == nil {
			t.Error("accepted deletion without tombstone")
		}
		for _, id := range []string{a, b} {
			if _, err := os.Stat(fleetDBPath(s.Config.DataDir, id)); err != nil {
				t.Fatal("deleted before full inventory")
			}
		}
	}
	opsExec(t, s.DB, "INSERT INTO workspaces VALUES(?,'',1,1)", b)
	for range 2 {
		if err := s.sweep(t.Context()); err != nil {
			t.Fatal("resume deletion")
		}
	}
	for _, id := range []string{a, b} {
		if _, err := os.Stat(fleetDBPath(s.Config.DataDir, id)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("failed to finish deletion")
		}
	}
}

func TestInterruptedCloudStorage(t *testing.T) {
	for _, prefix := range []string{".cloud-snapshot-", verifyPrefix, restorePrefix} {
		t.Run(prefix, func(t *testing.T) {
			s := testServer(t)
			dir := s.Config.DataDir
			if s.DB.Close() != nil {
				t.Fatal("close fixture")
			}
			stage := filepath.Join(dir, prefix+"interrupted")
			if os.Mkdir(stage, 0700) != nil || os.WriteFile(filepath.Join(stage, "snapshot.db"), []byte("partial"), 0600) != nil {
				t.Fatal("prepare interrupted snapshot")
			}
			unchanged := recoveryFiles(t, dir)
			for range 2 {
				for _, path := range []string{dir, stage} {
					if unlock, err := lockData(path); err == nil {
						unlock()
						t.Error("locked interrupted storage")
					}
					if db, err := openControl(t.Context(), path); err == nil {
						db.Close()
						t.Error("initialized interrupted storage")
					}
				}
				unchanged()
			}
		})
	}
}

func TestRecoveryRequiresInventory(t *testing.T) {
	for _, damage := range []string{"current", "stage", "same", "empty"} {
		t.Run(damage, func(t *testing.T) {
			current, stage := t.TempDir(), t.TempDir()
			opsSource(t, current)
			opsSource(t, stage)
			dir := current
			if damage == "stage" {
				dir = stage
			}
			if damage == "same" {
				stage = current
			} else if damage == "empty" {
				if err := opsDB(filepath.Join(current, "control.db"), func(db *sql.DB) error {
					opsExec(t, db, "DELETE FROM workspaces; DELETE FROM users")
					return nil
				}); err != nil {
					t.Fatal("empty authority fixture")
				}
				if os.RemoveAll(filepath.Join(current, "fleets")) != nil {
					t.Fatal("prepare control-only fixture")
				}
			} else if os.WriteFile(fleetDBPath(dir, strings.Repeat("c", 32)), []byte("unclaimed"), 0600) != nil {
				t.Fatal("add unknown fleet")
			}
			currentIntact, stageIntact := recoveryFiles(t, current), recoveryFiles(t, stage)
			for range 2 {
				if reconcileBackup(stage, current) == nil {
					t.Error("accepted uncertain inventory")
				}
				currentIntact()
				stageIntact()
			}
		})
	}
}

func TestBackupRequiresInventory(t *testing.T) {
	dir := t.TempDir()
	opsSource(t, dir)
	if os.WriteFile(fleetDBPath(dir, strings.Repeat("c", 32))+"-journal", []byte("unknown"), 0600) != nil {
		t.Fatal("create unclaimed journal")
	}
	unchanged := recoveryFiles(t, dir)
	for range 2 {
		f, err := os.CreateTemp(t.TempDir(), "archive-")
		if err != nil {
			t.Fatal("create archive")
		}
		a, err := newArchive(f, make([]byte, 32), true)
		if err != nil {
			t.Fatal("create stream")
		}
		err = a.snapshot(dir)
		f.Close()
		if err == nil {
			t.Error("silently excluded unknown journal")
		}
		unchanged()
	}
}

func TestBackupPreservesSource(t *testing.T) {
	dir := t.TempDir()
	opsSource(t, dir)
	if err := opsDB(filepath.Join(dir, "control.db"), func(db *sql.DB) error {
		opsExec(t, db, "DELETE FROM workspaces WHERE id=?1; INSERT INTO workspaces VALUES(?1,'',1,1)", strings.Repeat("b", 32))
		return nil
	}); err != nil {
		t.Fatal("prepare tombstone")
	}
	intact := recoveryFiles(t, dir)
	f, err := os.CreateTemp(t.TempDir(), "archive-")
	if err != nil {
		t.Fatal("create archive")
	}
	defer f.Close()
	key := make([]byte, 32)
	a, err := newArchive(f, key, true)
	if err != nil || a.snapshot(dir) != nil {
		t.Fatal("backup with tombstone")
	}
	intact()
	stage := t.TempDir()
	if _, err = f.Seek(0, 0); err != nil || unpackBackup(f, key, stage) != nil {
		t.Fatal("unpack backup")
	}
	if entries, err := os.ReadDir(filepath.Join(stage, "fleets")); err != nil || len(entries) != 1 || entries[0].Name() != strings.Repeat("a", 32)+".db" {
		t.Fatal("unexpected backup inventory")
	}
}

func TestControlWALRestart(t *testing.T) {
	for _, action := range []string{"unknown", "tombstone"} {
		t.Run(action, func(t *testing.T) {
			s := testServer(t)
			id := strings.Repeat("a", 32)
			opsExec(t, s.DB, `INSERT INTO users VALUES(?1,1);
 INSERT INTO identities VALUES('google','one',?1);
 ALTER TABLE workspaces ADD COLUMN future TEXT;`, id)
			opsExec(t, s.DB, "INSERT INTO workspaces VALUES(?,'example',1,NULL,NULL)", id)
			opsExec(t, s.DB, "INSERT INTO members VALUES(?,?,'owner')", id, id)
			opsExec(t, s.DB, "PRAGMA wal_checkpoint(TRUNCATE)")
			opsExec(t, s.DB, "DELETE FROM workspaces")
			if action == "tombstone" {
				opsExec(t, s.DB, "INSERT INTO workspaces VALUES(?,'',1,1,NULL)", id)
			}
			// Model a stopped writer without a final checkpoint. The main
			// file still says live. Only the WAL carries the latest state.
			dir := filepath.Join(t.TempDir(), "restart")
			if os.Mkdir(dir, 0700) != nil || os.Mkdir(filepath.Join(dir, "fleets"), 0700) != nil {
				t.Fatal("prepare restart")
			}
			for _, name := range []string{"control.db", "control.db-wal"} {
				data, err := os.ReadFile(filepath.Join(s.Config.DataDir, name))
				if err != nil || len(data) == 0 || os.WriteFile(filepath.Join(dir, name), data, 0600) != nil {
					t.Fatal("copy restart fixture")
				}
			}
			path := fleetDBPath(dir, id)
			if action == "tombstone" {
				path += "-journal"
			}
			if os.WriteFile(path, []byte("remaining"), 0600) != nil {
				t.Fatal("create remaining file")
			}
			intact := recoveryFiles(t, dir)
			for range 2 {
				db, err := openControl(t.Context(), dir)
				if action == "unknown" {
					if err == nil {
						db.Close()
						t.Fatal("ignored WAL deletion")
					}
					intact()
					continue
				}
				if err != nil {
					t.Fatal("rejected explicit tombstone")
				}
				restarted := &Server{DB: db, Config: Config{DataDir: dir}}
				if restarted.sweep(t.Context()) != nil || db.Close() != nil {
					t.Fatal("failed restart cleanup")
				}
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("tombstone journal remains")
				}
			}
		})
	}
}

func TestRestorePublicationCollision(t *testing.T) {
	for _, name := range []string{"control.db", "fleets", "control.db-wal"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			stage, err := os.MkdirTemp(dir, restorePrefix)
			if err != nil {
				t.Fatal("create stage")
			}
			opsSource(t, stage)
			if os.WriteFile(filepath.Join(dir, name), []byte("existing"), 0600) != nil {
				t.Fatal("prepare collision")
			}
			intact := recoveryFiles(t, dir)
			for range 2 {
				if publishRestore(stage, dir) == nil {
					t.Fatal("published over partial target")
				}
				intact()
			}
		})
	}
}

func TestControlOnlyRecovery(t *testing.T) {
	current, stage := t.TempDir(), t.TempDir()
	opsSource(t, current)
	opsSource(t, stage)
	if os.RemoveAll(filepath.Join(current, "fleets")) != nil {
		t.Fatal("prepare control-only replica")
	}
	if err := opsDB(filepath.Join(current, "control.db"), func(db *sql.DB) error {
		opsExec(t, db, "DELETE FROM device_credentials WHERE device_id=?", strings.Repeat("a2", 16))
		return nil
	}); err != nil {
		t.Fatal("revoke device")
	}
	intact := recoveryFiles(t, current)
	for range 2 {
		if reconcileBackup(stage, current) != nil {
			t.Fatal("failed control-only recovery")
		}
		intact()
		if err := opsDB(fleetDBPath(stage, strings.Repeat("a", 32)), func(db *sql.DB) error {
			opsCount(t, db, "devices", 1)
			opsCount(t, db, "devices WHERE id='"+strings.Repeat("a1", 16)+"'", 1)
			return nil
		}); err != nil {
			t.Fatal("inspect recovered fleet")
		}
	}
}
