package cloud

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func swapTestFleets(t *testing.T, dir, a, b string) {
	t.Helper()
	first, second := fleetDBPath(dir, a), fleetDBPath(dir, b)
	if os.Rename(first, first+".swap") != nil || os.Rename(second, first) != nil || os.Rename(first+".swap", second) != nil {
		t.Fatal("swap fixtures")
	}
}

func TestFleetBindingPreflight(t *testing.T) {
	for _, damage := range []string{"swap", "emptySwap", "tombstone", "falseDeletion", "owner", "lostHistory", "lostGrant", "lostDisabled", "foreignJournal"} {
		t.Run(damage, func(t *testing.T) {
			f := newDeviceFixture(t)
			a := f.wid
			first := f.pair("personal")
			b := extraWorkspace(f)
			f.wid = b
			second := f.pair("personal")
			switch damage {
			case "emptySwap":
				f.exec("DELETE FROM device_credentials")
				deviceFleetExec(t, f, "DELETE FROM devices")
				f.wid = a
				deviceFleetExec(t, f, "DELETE FROM devices")
			case "falseDeletion":
				f.exec("UPDATE workspaces SET deleted_at=1 WHERE id=?", a)
			case "tombstone":
				f.exec("DELETE FROM workspaces WHERE id=?", a)
				f.exec("INSERT INTO workspaces VALUES(?,'',1,1)", a)
			case "owner":
				_, other, _ := f.owner()
				f.exec("UPDATE members SET user_id=? WHERE workspace_id=?", other, b)
			case "lostHistory", "lostDisabled":
				deviceFleetExec(t, f, "DELETE FROM devices")
				if damage == "lostDisabled" {
					f.exec("UPDATE device_credentials SET token_hash='disabled:'||device_id WHERE device_id=?", second.DeviceID)
				}
			case "lostGrant":
				f.exec("DELETE FROM device_credentials WHERE device_id=?", second.DeviceID)
			case "foreignJournal":
				deviceFleetExec(t, f, "INSERT INTO devices(id,alias,mode,os,arch) VALUES(?,'build-1','ci','linux','amd64')", first.DeviceID)
				deviceFleetExec(t, f, "INSERT INTO device_changes VALUES(?)", first.DeviceID)
			}
			f.exec("DROP INDEX team_audit_creation")
			if f.s.DB.Close() != nil {
				t.Fatal("close control")
			}
			dir := f.s.Config.DataDir
			if damage == "swap" || damage == "emptySwap" || damage == "tombstone" {
				swapTestFleets(t, dir, a, b)
			}
			intact := recoveryFiles(t, dir)
			for range 2 {
				if _, err := inspectStorage(t.Context(), dir, false); err == nil {
					t.Error("backup accepted uncertain fleet")
				}
				intact()
				if db, err := openControl(t.Context(), dir); err == nil {
					db.Close()
					t.Error("opened uncertain fleet")
				}
				intact()
			}
		})
	}
}

func TestRestoreRejectsSwappedFleets(t *testing.T) {
	for _, side := range []string{"stage", "current"} {
		t.Run(side, func(t *testing.T) {
			stage, current := t.TempDir(), t.TempDir()
			opsSource(t, stage)
			opsSource(t, current)
			dir := stage
			if side == "current" {
				dir = current
			}
			swapTestFleets(t, dir, strings.Repeat("a", 32), strings.Repeat("b", 32))
			intact, source := recoveryFiles(t, stage), recoveryFiles(t, current)
			for range 2 {
				if reconcileBackup(stage, current) == nil {
					t.Error("restored swapped fleet")
				}
				intact()
				source()
			}
		})
	}
}

func TestVerifyRejectsMislabelledFleet(t *testing.T) {
	dir := t.TempDir()
	opsSource(t, dir)
	file, err := os.CreateTemp(t.TempDir(), "archive-")
	if err != nil {
		t.Fatal("create archive")
	}
	defer file.Close()
	key := make([]byte, 32)
	stream, err := newArchive(file, key, true)
	a, b := strings.Repeat("a", 32), strings.Repeat("b", 32)
	if err != nil || stream.pack("control", filepath.Join(dir, "control.db")) != nil ||
		stream.pack(a, fleetDBPath(dir, b)) != nil || stream.pack(b, fleetDBPath(dir, a)) != nil || stream.seal("end", 0) != nil {
		t.Fatal("pack mislabeled archive")
	}
	if _, err := file.Seek(0, 0); err != nil {
		t.Fatal("rewind archive")
	}
	if unpackBackup(file, key, t.TempDir()) == nil {
		t.Fatal("authenticated archive bypassed binding")
	}
}

func TestFleetBindingWALRestart(t *testing.T) {
	for _, mode := range []string{"mismatched", "tombstone", "afterUnlink"} {
		t.Run(mode, func(t *testing.T) {
			f := newTeamTest(t)
			u := f.signup(t)
			if mode != "mismatched" {
				opsExec(t, f.DB, "DELETE FROM workspaces WHERE id=?1; INSERT INTO workspaces VALUES(?1,'',1,1)", u.wid)
			}
			if f.DB.Close() != nil {
				t.Fatal("close control")
			}
			src := filepath.Join(t.TempDir(), "source.db")
			db := opsFixture(t, src)
			opsExec(t, db, fleetSchema)
			if mode == "mismatched" {
				if err := bindLegacy(t.Context(), db, u.wid, u.id); err != nil {
					t.Fatal("seed marker")
				}
			}
			opsExec(t, db, "PRAGMA wal_checkpoint(TRUNCATE)")
			if mode == "mismatched" {
				opsExec(t, db, "UPDATE fleet_binding SET workspace=?", randomID())
			} else if err := bindLegacy(t.Context(), db, u.wid, u.id); err != nil {
				t.Fatal("commit marker")
			}
			dir := f.Config.DataDir
			path := fleetDBPath(dir, u.wid)
			for _, suffix := range []string{"", "-wal"} {
				if err := copyDatabaseFile(src+suffix, path+suffix); err != nil {
					t.Fatal("copy stopped fleet")
				}
			}
			if mode == "afterUnlink" && os.Remove(path) != nil {
				t.Fatal("interrupt removal")
			}
			intact := recoveryFiles(t, dir)
			for range 2 {
				control, err := openControl(t.Context(), dir)
				if mode == "mismatched" {
					if err == nil {
						control.Close()
						t.Fatal("ignored committed change")
					}
					intact()
					continue
				}
				if err != nil {
					t.Fatal("refused committed binding")
				}
				s := &Server{DB: control, Config: Config{DataDir: dir}}
				if s.sweep(t.Context()) != nil || control.Close() != nil {
					t.Fatal("resume deletion")
				}
				for _, suffix := range sqliteFiles {
					if _, err := os.Lstat(path + suffix); !os.IsNotExist(err) {
						t.Fatal("retained tombstoned file")
					}
				}
			}
		})
	}
}

func TestDeviceUnknownRowsPreserved(t *testing.T) {
	f := newDeviceFixture(t)
	d := f.pair("personal")
	deviceFleetExec(t, f, "DELETE FROM devices WHERE id=?", d.DeviceID)
	deviceFleetExec(t, f, "INSERT INTO devices(id,alias,mode,os,arch) VALUES(?,'build-1','ci','linux','amd64')", randomID())
	for range 2 {
		if f.s.reconcileDevices(t.Context()) == nil {
			t.Error("accepted unmatched rows")
		}
		opsCount(t, f.s.DB, "device_credentials", 1)
		if err := opsDB(fleetDBPath(f.s.Config.DataDir, f.wid), func(db *sql.DB) error { opsCount(t, db, "devices", 1); return nil }); err != nil {
			t.Fatal("inspect history")
		}
	}
}

func TestDeviceOrphanJournalPreserved(t *testing.T) {
	f := newDeviceFixture(t)
	f.pair("personal")
	// A partial schema can lack the FK that would normally reject this.
	deviceFleetExec(t, f, `DROP TABLE device_changes;
 CREATE TABLE device_changes(device_id TEXT PRIMARY KEY);
 INSERT INTO device_changes VALUES(?)`, randomID())
	for range 2 {
		if f.s.reconcileDevices(t.Context()) == nil {
			t.Error("accepted orphan journal")
		}
		if err := inspectSource(fleetDBPath(f.s.Config.DataDir, f.wid), func(db *sql.DB) error {
			opsCount(t, db, "device_changes", 1)
			opsCount(t, db, "devices", 1)
			return nil
		}); err != nil {
			t.Fatal("inspect journal")
		}
	}
}

func TestRestoreDeviceContinuity(t *testing.T) {
	stage, current := t.TempDir(), t.TempDir()
	opsSource(t, stage)
	opsSource(t, current)
	if os.RemoveAll(filepath.Join(current, "fleets")) != nil {
		t.Fatal("prepare control-only replica")
	}
	if err := opsDB(filepath.Join(current, "control.db"), func(db *sql.DB) error {
		opsExec(t, db, "UPDATE device_credentials SET workspace_id=? WHERE device_id=?", strings.Repeat("b", 32), strings.Repeat("a1", 16))
		return nil
	}); err != nil {
		t.Fatal("prepare conflicting device")
	}
	intact, source := recoveryFiles(t, stage), recoveryFiles(t, current)
	for range 2 {
		if reconcileBackup(stage, current) == nil {
			t.Error("treated conflicting device as revocation")
		}
		intact()
		source()
	}
}

func TestLegacyFleetEvidence(t *testing.T) {
	for _, kind := range []string{"matching", "empty", "github", "mixed", "swapped"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			opsSource(t, dir)
			a, b := strings.Repeat("a", 32), strings.Repeat("b", 32)
			for _, id := range []string{a, b} {
				if err := opsDB(fleetDBPath(dir, id), func(db *sql.DB) error {
					opsExec(t, db, "DROP TABLE fleet_binding")
					if id == b {
						switch kind {
						case "empty", "github":
							opsExec(t, db, "DELETE FROM devices")
							if kind == "github" {
								opsExec(t, db, "INSERT INTO gh_repos(id,name) VALUES(1,'acme/web')")
							}
						case "mixed":
							opsExec(t, db, "INSERT INTO devices(id,alias,mode,os,arch) VALUES(?,'build-1','ci','linux','amd64')", randomID())
						}
					}
					return nil
				}); err != nil {
					t.Fatal("legacy fixture")
				}
			}
			if kind == "empty" || kind == "github" {
				if err := opsDB(filepath.Join(dir, "control.db"), func(db *sql.DB) error {
					opsExec(t, db, "DELETE FROM device_credentials WHERE workspace_id=?", b)
					return nil
				}); err != nil {
					t.Fatal("remove grants")
				}
			}
			if kind == "swapped" {
				swapTestFleets(t, dir, a, b)
			}
			intact := recoveryFiles(t, dir)
			for range 2 {
				db, err := openControl(t.Context(), dir)
				if kind != "matching" {
					if err == nil {
						db.Close()
						t.Fatal("adopted unproven legacy fleet")
					}
					intact()
					continue
				}
				if err != nil || db.Close() != nil {
					t.Fatal("legacy migration failed")
				}
				for _, id := range []string{a, b} {
					if err := inspectSource(fleetDBPath(dir, id), func(db *sql.DB) error { return checkBinding(t.Context(), db, id, strings.Repeat("1", 32)) }); err != nil {
						t.Fatal("missing marker")
					}
				}
			}
		})
	}
}

func TestRestorePendingWork(t *testing.T) {
	dir, stage := t.TempDir(), t.TempDir()
	opsSource(t, dir)
	if err := opsDB(filepath.Join(dir, "control.db"), func(db *sql.DB) error {
		opsExec(t, db, ghChangeSchema+`INSERT INTO gh_changes SELECT id,CAST('{"Replace":{},"Remove":null}' AS BLOB) FROM workspaces WHERE deleted_at IS NULL`)
		return nil
	}); err != nil {
		t.Fatal("seed pending control work")
	}
	id := strings.Repeat("a", 32)
	if err := opsDB(fleetDBPath(dir, id), func(db *sql.DB) error {
		opsExec(t, db, "INSERT INTO gh_repos(id,name) VALUES(1,'acme/web')")
		return stageDevice(t.Context(), db, strings.Repeat("a1", 16), nil)
	}); err != nil {
		t.Fatal("seed pending changes")
	}
	intact := recoveryFiles(t, dir)
	file, err := os.CreateTemp(t.TempDir(), "backup-")
	if err != nil {
		t.Fatal("create archive")
	}
	defer file.Close()
	key := make([]byte, 32)
	a, err := newArchive(file, key, true)
	if err != nil || a.snapshot(dir) != nil {
		t.Fatal("snapshot pending changes")
	}
	if _, err := file.Seek(0, 0); err != nil || unpackBackup(file, key, stage) != nil {
		t.Fatal("unpack pending changes")
	}
	for range 2 {
		if err := reconcileBackup(stage, dir); err != nil {
			t.Fatal("recover pending changes")
		}
		intact()
		if err := opsDB(filepath.Join(stage, "control.db"), func(db *sql.DB) error {
			opsCount(t, db, "gh_changes", 0)
			return nil
		}); err != nil {
			t.Fatal("inspect pending work")
		}
		if err := opsDB(fleetDBPath(stage, id), func(db *sql.DB) error {
			opsCount(t, db, "device_changes", 0)
			opsCount(t, db, "gh_repos", 0)
			opsCount(t, db, "devices", 2)
			return checkBinding(t.Context(), db, id, strings.Repeat("1", 32))
		}); err != nil {
			t.Fatal("inspect recovered fleet")
		}
	}
}
