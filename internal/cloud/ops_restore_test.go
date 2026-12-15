package cloud

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func opsCount(t *testing.T, db *sql.DB, table string, want int) {
	t.Helper()
	var got int
	if err := db.QueryRow("SELECT count(*) FROM " + table).Scan(&got); err != nil || got != want {
		t.Fatalf("%s count=%d want %d: %v", table, got, want, err)
	}
}

func opsSource(t *testing.T, dir string) {
	t.Helper()
	if err := os.Mkdir(filepath.Join(dir, "fleets"), 0700); err != nil {
		t.Fatal(err)
	}
	db := opsFixture(t, filepath.Join(dir, "control.db"))
	opsExec(t, db, controlSchema)
	opsExec(t, db, `CREATE TABLE future_credentials(id TEXT);
 ALTER TABLE users ADD COLUMN future_field TEXT;
 INSERT INTO users(id,created_at) VALUES('owner',1),('viewer',1),('former',1);
 INSERT INTO identities VALUES('google','one','owner'),('github','two','owner'),('google','three','viewer'),('github','four','former');
 INSERT INTO sessions VALUES ('stale','owner','disabled',1,2,1);
 INSERT INTO recovery_codes VALUES ('old','owner');
 INSERT INTO future_credentials VALUES ('old');`)
	for _, ch := range []string{"a", "b"} {
		id := strings.Repeat(ch, 32)
		opsExec(t, db, "INSERT INTO workspaces VALUES(?,'example',1,NULL)", id)
		opsExec(t, db, "INSERT INTO members VALUES(?,'owner','owner'),(?,'viewer','viewer')", id, id)
		opsExec(t, db, "INSERT INTO device_credentials(workspace_id,device_id,token_hash) VALUES(?,?,?),(?,?,?)", id, ch+"1", ch+"first", id, ch+"2", ch+"second")
		fleet := opsFixture(t, fleetDBPath(dir, id))
		opsExec(t, fleet, `CREATE TABLE devices(id TEXT PRIMARY KEY,last_seen INTEGER,cpu_pct REAL,mem_pct REAL,disk_pct REAL,discovery TEXT,runners TEXT);
 CREATE TABLE device_samples(device_id TEXT REFERENCES devices(id) ON DELETE CASCADE,at INTEGER);
 CREATE TABLE jobs(id TEXT);
 INSERT INTO jobs VALUES('old');`)
		opsExec(t, fleet, "INSERT INTO devices(id,last_seen,discovery) VALUES(?,1,'known'),(?,1,'known')", ch+"1", ch+"2")
		opsExec(t, fleet, "INSERT INTO device_samples VALUES(?,unixepoch()),(?,1),(?,unixepoch())", ch+"1", ch+"1", ch+"2")
		if err := fleet.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestOpsReconcile(t *testing.T) {
	stage, current := t.TempDir(), t.TempDir()
	opsSource(t, stage)
	opsSource(t, current)
	if err := opsDB(filepath.Join(current, "control.db"), func(db *sql.DB) error {
		opsExec(t, db, "DELETE FROM users WHERE id='former'; DELETE FROM identities WHERE subject='two'; DELETE FROM members WHERE role='viewer'; DELETE FROM device_credentials WHERE device_id='a2'")
		opsExec(t, db, "UPDATE workspaces SET deleted_at=1 WHERE id=?", strings.Repeat("b", 32))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := reconcileBackup(stage, current); err != nil {
		t.Fatal(err)
	}
	if err := opsDB(filepath.Join(stage, "control.db"), func(db *sql.DB) error {
		for table, n := range map[string]int{"users": 2, "identities": 2, "workspaces": 1, "members": 1, "sessions": 0, "recovery_codes": 0, "device_credentials": 1, "device_credentials WHERE token_hash='disabled:a1'": 1, "future_credentials": 0} {
			opsCount(t, db, table, n)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(fleetDBPath(stage, strings.Repeat("b", 32))); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("deleted workspace reappeared")
	}
	if err := opsDB(fleetDBPath(stage, strings.Repeat("a", 32)), func(db *sql.DB) error {
		opsCount(t, db, "devices", 1)
		opsCount(t, db, "devices WHERE id='a1' AND discovery='unknown' AND runners='[]' AND last_seen=0", 1)
		opsCount(t, db, "device_samples", 1)
		opsCount(t, db, "jobs", 0)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := opsDB(filepath.Join(current, "control.db"), func(db *sql.DB) error {
		opsCount(t, db, "sessions", 1)
		return nil
	}); err != nil {
		t.Fatal("modified current control state")
	}
}
