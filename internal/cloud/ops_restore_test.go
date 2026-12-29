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
 INSERT INTO users(id,created_at) VALUES(?1,1),(?2,1),(?3,1);
 INSERT INTO identities VALUES('google','one',?1),('github','2',?1),('google','three',?2),('google','four',?3);
 INSERT INTO sessions VALUES ('stale',?1,'disabled',1,2,1);
 INSERT INTO recovery_codes VALUES ('old',?1);
 INSERT INTO future_credentials VALUES ('old');`, strings.Repeat("1", 32), strings.Repeat("2", 32), strings.Repeat("3", 32))
	for _, ch := range []string{"a", "b"} {
		id := strings.Repeat(ch, 32)
		opsExec(t, db, "INSERT INTO workspaces VALUES(?,'example',1,NULL)", id)
		opsExec(t, db, "INSERT INTO members VALUES(?,?,'owner'),(?,?,'viewer')", id, strings.Repeat("1", 32), id, strings.Repeat("2", 32))
		first, second := strings.Repeat(ch+"1", 16), strings.Repeat(ch+"2", 16)
		opsExec(t, db, "INSERT INTO device_credentials(workspace_id,device_id,token_hash) VALUES(?,?,?),(?,?,?)", id, first, ch+"first", id, second, ch+"second")
		fleet := opsFixture(t, fleetDBPath(dir, id))
		opsExec(t, fleet, boundSchema(id, strings.Repeat("1", 32)))
		opsExec(t, fleet, `CREATE TABLE jobs(id TEXT);
 INSERT INTO jobs VALUES('old');`)
		opsExec(t, fleet, "INSERT INTO devices(id,alias,mode,os,arch,last_seen,discovery) VALUES(?,'build-1','ci','linux','amd64',1,'known'),(?,'build-2','ci','linux','amd64',1,'known')", first, second)
		opsExec(t, fleet, "INSERT INTO device_samples(device_id,minute,at) VALUES(?,2,unixepoch()),(?,1,1),(?,2,unixepoch())", first, first, second)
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
		opsExec(t, db, "DELETE FROM users WHERE id=(SELECT user_id FROM identities WHERE subject='four'); DELETE FROM identities WHERE subject='2'; DELETE FROM members WHERE role='viewer'; DELETE FROM device_credentials WHERE device_id=?", strings.Repeat("a2", 16))
		opsExec(t, db, "DELETE FROM workspaces WHERE id=?1; INSERT INTO workspaces VALUES(?1,'',1,1)", strings.Repeat("b", 32))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := opsDB(fleetDBPath(current, strings.Repeat("a", 32)), func(db *sql.DB) error {
		return stageDevice(t.Context(), db, strings.Repeat("a2", 16), nil)
	}); err != nil {
		t.Fatal("stage interrupted revocation")
	}
	if err := reconcileBackup(stage, current); err != nil {
		t.Fatal(err)
	}
	if err := opsDB(filepath.Join(stage, "control.db"), func(db *sql.DB) error {
		for table, n := range map[string]int{"users": 2, "identities": 2, "workspaces": 1, "members": 1, "sessions": 0, "recovery_codes": 0, "device_credentials": 1, "device_credentials WHERE token_hash='disabled:'||device_id": 1, "future_credentials": 0} {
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
		opsCount(t, db, "devices WHERE id='"+strings.Repeat("a1", 16)+"' AND discovery='unknown' AND runners='[]' AND last_seen=0", 1)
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
