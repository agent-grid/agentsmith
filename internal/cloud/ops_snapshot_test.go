package cloud

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func opsExec(t *testing.T, db *sql.DB, stmt string, params ...any) {
	t.Helper()
	if _, err := db.Exec(stmt, params...); err != nil {
		t.Fatal(err)
	}
}

func opsFixture(t *testing.T, path string) *sql.DB {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	opsExec(t, db, "PRAGMA journal_mode=WAL; PRAGMA user_version=1; PRAGMA wal_autocheckpoint=0;")
	return db
}

func TestOpsSnapshot(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "source.db")
	db := opsFixture(t, src)
	opsExec(t, db, controlSchema)
	id := strings.Repeat("a", 32)
	opsExec(t, db, "INSERT INTO workspaces VALUES(?,'one',1,NULL),(?,'',1,1),(?,'two',1,NULL)", id, strings.Repeat("b", 32), strings.Repeat("c", 32))
	opsExec(t, db, `INSERT INTO users VALUES(?1,1);
 INSERT INTO identities VALUES('google','one',?1);
 INSERT INTO members SELECT id,?1,'owner' FROM workspaces WHERE deleted_at IS NULL`, strings.Repeat("1", 32))
	opsExec(t, db, "INSERT INTO device_credentials VALUES(?,?,'first'),(?,?,'second')", strings.Repeat("a1", 16), id, strings.Repeat("a2", 16), id)
	if st, err := os.Stat(src + "-wal"); err != nil || st.Size() == 0 {
		t.Fatal("missing WAL fixture")
	}
	dst := filepath.Join(dir, "snapshot.db")
	if err := copySnapshot(src, dst); err != nil {
		t.Fatal(err)
	}
	if err := copySnapshot(src, dst); err == nil {
		t.Fatal("overwrote snapshot")
	}
	key := make([]byte, 32)
	rand.Read(key)
	f, err := os.CreateTemp(dir, "archive-")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	a, err := newArchive(f, key, true)
	if err != nil {
		t.Fatal(err)
	}
	source := t.TempDir()
	opsSource(t, source)
	if err := opsDB(dst, checkFleetSnapshot); err == nil {
		t.Fatal("accepted control as fleet")
	}
	for _, entry := range []struct{ label, path string }{{"control", dst}, {id, fleetDBPath(source, id)}, {strings.Repeat("c", 32), ""}, {"end", ""}} {
		if err := a.pack(entry.label, entry.path); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = f.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	stage := t.TempDir()
	if err := unpackBackup(f, key, stage); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(filepath.Join(stage, "fleets")); err != nil || len(entries) != 1 || entries[0].Name() != id+".db" {
		t.Fatal("unexpected fleet set")
	}
	if err := opsDB(filepath.Join(stage, "control.db"), func(db *sql.DB) error {
		ids, err := snapshotIDs(db)
		if err != nil || len(ids) != 2 || ids[0] != id {
			t.Fatal("lost WAL data or included a tombstone")
		}
		opsExec(t, db, "INSERT INTO workspaces VALUES('../outside','invalid',1,NULL)")
		if _, err = snapshotIDs(db); !errors.Is(err, errSnapshot) {
			t.Fatal("invalid workspace ID accepted")
		}
		opsExec(t, db, "PRAGMA user_version=2")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := opsDB(filepath.Join(stage, "control.db"), checkSnapshot); err == nil {
		t.Fatal("newer schema accepted")
	}
	opsExec(t, db, "INSERT INTO device_credentials VALUES(?,?,'old')", randomID(), id)
	missing := filepath.Join(dir, "missing.db")
	if err := copySnapshot(src, missing); err != nil {
		t.Fatal(err)
	}
	incomplete, err := os.CreateTemp(dir, "incomplete-")
	if err != nil {
		t.Fatal(err)
	}
	defer incomplete.Close()
	stream, err := newArchive(incomplete, key, true)
	if err != nil || stream.pack("control", missing) != nil || stream.pack(id, "") != nil || stream.pack(strings.Repeat("c", 32), "") != nil || stream.seal("end", 0) != nil {
		t.Fatal("cannot prepare missing fleet")
	}
	if _, err = incomplete.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	if err := unpackBackup(incomplete, key, t.TempDir()); !errors.Is(err, errSnapshot) {
		t.Fatal("missing registered fleet accepted")
	}
}
