package cloud

import (
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"

	_ "modernc.org/sqlite"
)

var archiveWorkspaceID = regexp.MustCompile("^[a-f0-9]{32}$")

var sqliteFiles = [...]string{"", "-wal", "-shm", "-journal"}

// Check the SQLite sidecars as well as the main file before SQLite can
// access them. Only the service account may write in these directories.
func checkDBFiles(path string) error {
	for _, suffix := range sqliteFiles {
		st, err := os.Lstat(path + suffix)
		if suffix != "" && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !st.Mode().IsRegular() || !privateObject(path+suffix, st) {
			return errSnapshot
		}
	}
	return nil
}

func opsDB(path string, fn func(*sql.DB) error) error {
	if err := checkDBFiles(path); err != nil {
		return err
	}
	name := filepath.ToSlash(path)
	if runtime.GOOS == "windows" {
		name = "/" + name
	}
	u := url.URL{Scheme: "file", Path: name, RawQuery: "mode=rw&_pragma=foreign_keys(1)&_pragma=secure_delete(1)&_pragma=trusted_schema(0)&_pragma=temp_store(2)"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	var version int
	if db.QueryRow("PRAGMA user_version").Scan(&version) != nil || version != 1 {
		return errSnapshot
	}
	return fn(db)
}

func checkSnapshot(db *sql.DB) error {
	var status string
	if db.QueryRow("PRAGMA integrity_check").Scan(&status) != nil || status != "ok" {
		return errSnapshot
	}
	var n int
	if db.QueryRow("SELECT count(*) FROM pragma_foreign_key_check").Scan(&n) != nil || n != 0 {
		return errSnapshot
	}
	return nil
}

// user_version is shared across the control and fleet databases. Check the
// role too, so a misplaced file cannot pass verification and be published.
func checkControlSnapshot(db *sql.DB) error {
	if _, err := db.Exec(`SELECT u.id,i.provider,i.subject,i.user_id,m.workspace_id,m.user_id,m.role,
 w.id,w.deleted_at,c.device_id,c.workspace_id,c.token_hash FROM users u,identities i,
 members m,workspaces w,device_credentials c LIMIT 0`); err != nil {
		return errSnapshot
	}
	return checkSnapshot(db)
}

func checkFleetSnapshot(db *sql.DB) error {
	if _, err := db.Exec(`SELECT d.id,d.last_seen,d.cpu_pct,d.mem_pct,d.disk_pct,d.runners,d.discovery,
 s.device_id,s.at FROM devices d,device_samples s LIMIT 0`); err != nil {
		return errSnapshot
	}
	return checkSnapshot(db)
}

func snapshotIDs(db *sql.DB) ([]string, error) {
	rows, err := db.Query("SELECT id FROM workspaces WHERE deleted_at IS NULL ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) != nil || !archiveWorkspaceID.MatchString(id) {
			return nil, errSnapshot
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func fleetDBPath(dir, id string) string {
	return filepath.Join(dir, "fleets", id+".db")
}

// VACUUM INTO incorporates committed WAL frames and leaves out free pages.
// Precreate the empty target with private permissions even under a loose umask.
func copySnapshot(src, dst string) error {
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return opsDB(src, func(db *sql.DB) error {
		_, err := db.Exec("VACUUM INTO ?", dst)
		return err
	})
}

func (a *archiveStream) snapshot(dir string) error {
	if !opsPrivateDir(filepath.Join(dir, "fleets")) {
		return errSnapshot
	}
	tmp, err := os.MkdirTemp(dir, ".cloud-snapshot-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	path := filepath.Join(tmp, "snapshot.db")
	if err = copySnapshot(filepath.Join(dir, "control.db"), path); err != nil {
		return err
	}
	var ids []string
	if err = opsDB(path, func(db *sql.DB) error {
		var err error
		ids, err = snapshotIDs(db)
		return err
	}); err != nil {
		return err
	}
	if err = a.pack("control", path); err != nil {
		return err
	}
	if err = os.Remove(path); err != nil {
		return err
	}
	for _, id := range ids {
		src := fleetDBPath(dir, id)
		if _, err := os.Lstat(src); errors.Is(err, os.ErrNotExist) {
			for _, suffix := range []string{"-wal", "-shm", "-journal"} {
				if _, err := os.Lstat(src + suffix); !errors.Is(err, os.ErrNotExist) {
					return errSnapshot
				}
			}
			if err = a.pack(id, ""); err != nil {
				return err
			}
			continue
		}
		if err = copySnapshot(src, path); err != nil {
			return err
		}
		if err = a.pack(id, path); err != nil {
			return err
		}
		if err = os.Remove(path); err != nil {
			return err
		}
	}
	return a.seal("end", 0)
}

func unpackBackup(f *os.File, key []byte, dir string) error {
	a, err := newArchive(f, key, false)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, "control.db")
	if found, err := a.unpack("control", path); err != nil || !found {
		return errArchive
	}
	return opsDB(path, func(db *sql.DB) error {
		if err := checkControlSnapshot(db); err != nil {
			return err
		}
		ids, err := snapshotIDs(db)
		if err != nil {
			return err
		}
		if err = os.Mkdir(filepath.Join(dir, "fleets"), 0700); err != nil {
			return err
		}
		for _, id := range ids {
			path := fleetDBPath(dir, id)
			found, err := a.unpack(id, path)
			if err != nil {
				return err
			}
			if !found {
				// Empty workspaces are lazy. A registered device proves a
				// store was created and its absence is data loss.
				var registered bool
				if db.QueryRow("SELECT EXISTS(SELECT 1 FROM device_credentials WHERE workspace_id=?)", id).Scan(&registered) != nil || registered {
					return errSnapshot
				}
				continue
			}
			if err = opsDB(path, checkFleetSnapshot); err != nil {
				return err
			}
		}
		return a.finish()
	})
}
