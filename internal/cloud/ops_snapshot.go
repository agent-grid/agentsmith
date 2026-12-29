package cloud

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	_ "modernc.org/sqlite"
)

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
	return inspectDB(path, "mode=rw", fn)
}

func inspectDB(path, mode string, fn func(*sql.DB) error) error {
	if err := checkDBFiles(path); err != nil {
		return err
	}
	name := filepath.ToSlash(path)
	if runtime.GOOS == "windows" {
		name = "/" + name
	}
	u := url.URL{Scheme: "file", Path: name, RawQuery: mode + "&_pragma=foreign_keys(1)&_pragma=secure_delete(1)&_pragma=trusted_schema(0)&_pragma=temp_store(2)"}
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

// The directory lock fences writers. Even a read-only WAL connection may
// create shared memory. Use immutable reads only for a clean main file.
// Recover journals on a private copy, rebuilding the transient WAL index.
func inspectSource(path string, fn func(*sql.DB) error) (result error) {
	if checkDBFiles(path) != nil {
		return errSnapshot
	}
	files := []string{""}
	for _, suffix := range []string{"-wal", "-journal"} {
		if _, err := os.Lstat(path + suffix); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return errSnapshot
		}
		files = append(files, suffix)
	}
	if len(files) == 1 {
		return inspectDB(path, "mode=ro&immutable=1", fn)
	}
	tmp, err := os.MkdirTemp("", verifyPrefix)
	if err != nil {
		return errSnapshot
	}
	defer func() { result = errors.Join(result, os.RemoveAll(tmp)) }()
	if !opsPrivateDir(tmp) {
		return errSnapshot
	}
	copyPath := filepath.Join(tmp, "source.db")
	for _, suffix := range files {
		if err := copyDatabaseFile(path+suffix, copyPath+suffix); err != nil {
			return err
		}
	}
	return opsDB(copyPath, fn)
}

func copyDatabaseFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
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
	// Require the version-one columns, while allowing additive changes and
	// older installations without the optional workspace creation index.
	if _, err := db.Exec(`SELECT id,created_at FROM users LIMIT 0;
 SELECT provider,subject,user_id FROM identities LIMIT 0;
 SELECT id,user_id,token_hash,created_at,expires_at,authenticated_at FROM sessions LIMIT 0;
 SELECT state_hash,browser_hash,provider,intent,consumed,expires_at,session_id FROM auth_challenges LIMIT 0;
 SELECT code_hash,user_id FROM recovery_codes LIMIT 0;
 SELECT id,name,created_at,deleted_at FROM workspaces LIMIT 0;
 SELECT workspace_id,user_id,role FROM members LIMIT 0;
 SELECT id,workspace_id,code_hash,expires_at FROM invites LIMIT 0;
 SELECT id,at,action,workspace_id,actor_id,member_id,invite_id,expires_at FROM team_audit LIMIT 0;
 SELECT code_hash,proof_hash,match_code,alias,mode,os,arch,expires_at,state,workspace_id,approved_by,ticket_hash FROM device_pairs LIMIT 0;
 SELECT device_id,workspace_id,token_hash FROM device_credentials LIMIT 0;
 SELECT workspace,owner,installation,account,kind,revision,retry,failures FROM gh_links LIMIT 0;
 SELECT workspace,member,subject,generation,credentials,refreshing,retry FROM gh_grants LIMIT 0;
 SELECT workspace,minute,spent FROM gh_budget LIMIT 0;
 SELECT state,browser,session,workspace,member,role,installation,revision,step,expires FROM gh_flows LIMIT 0;
 SELECT delivery,body,received FROM gh_deliveries LIMIT 0`); err != nil {
		return errSnapshot
	}
	// Do not assume the unique indexes or foreign keys survived a partial
	// copy. Count owners before joining identities (a user may have two).
	var incomplete bool
	if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM workspaces w
 WHERE w.deleted_at IS NULL AND (
 (SELECT count(*) FROM members m WHERE m.workspace_id=w.id AND m.role='owner')<>1
 OR NOT EXISTS (SELECT 1 FROM members m JOIN users u ON u.id=m.user_id
 JOIN identities i ON i.user_id=u.id WHERE m.workspace_id=w.id AND m.role='owner')))
 OR EXISTS(SELECT 1 FROM users GROUP BY id HAVING count(*)<>1)
 OR EXISTS(SELECT 1 FROM device_credentials GROUP BY device_id HAVING count(*)<>1)
 OR EXISTS(SELECT 1 FROM device_credentials WHERE typeof(device_id)<>'text'
 OR length(device_id)<>32 OR device_id GLOB '*[^0-9a-f]*')
 OR EXISTS(SELECT 1 FROM device_credentials c WHERE NOT EXISTS (
 SELECT 1 FROM workspaces w WHERE w.id=c.workspace_id AND w.deleted_at IS NULL))
 OR EXISTS(SELECT 1 FROM workspaces w WHERE w.deleted_at IS NOT NULL AND
 (w.name<>'' OR w.created_at<>w.deleted_at OR EXISTS(SELECT 1 FROM members m WHERE m.workspace_id=w.id)))
 OR EXISTS(SELECT 1 FROM identities WHERE typeof(user_id)<>'text' OR typeof(subject)<>'text' OR typeof(provider)<>'text')
 OR EXISTS(SELECT 1 FROM identities GROUP BY provider,subject HAVING count(*)<>1)
 OR EXISTS(SELECT 1 FROM identities GROUP BY user_id,provider HAVING count(*)<>1)
 OR EXISTS(SELECT 1 FROM gh_links l WHERE NOT EXISTS (
 SELECT 1 FROM members m WHERE m.workspace_id=l.workspace AND m.user_id=l.owner AND m.role='owner'))`).Scan(&incomplete); err != nil || incomplete {
		return errSnapshot
	}
	rows, err := db.Query("SELECT user_id,provider,subject FROM identities")
	if err != nil {
		return errSnapshot
	}
	defer rows.Close()
	for rows.Next() {
		var user, provider, subject string
		if rows.Scan(&user, &provider, &subject) != nil || !workspacePattern.MatchString(user) || !validStoredIdentity(provider, subject) {
			return errSnapshot
		}
	}
	if rows.Err() != nil {
		return errSnapshot
	}
	return checkSnapshot(db)
}

// Match the canonical subjects produced by the login flows. Offline
// validation cannot establish provider availability or current grants.
func validStoredIdentity(provider, subject string) bool {
	switch provider {
	case "github":
		id, err := strconv.ParseInt(subject, 10, 64)
		return err == nil && id > 0 && strconv.FormatInt(id, 10) == subject
	case "agentgrid":
		issuer, sub, ok := strings.Cut(subject, ":")
		if !ok || !deviceProofHash.MatchString(issuer) {
			return false
		}
		subject = sub
	case "google":
	default:
		return false
	}
	for _, c := range subject {
		if c < '!' || c > '~' {
			return false
		}
	}
	return len(subject) > 0 && len(subject) <= 255
}

func checkFleetSnapshot(db *sql.DB) error {
	if _, err := db.Exec(`SELECT id,alias,mode,os,arch,sent_at,last_seen,cpu_pct,mem_pct,disk_pct,runners,discovery FROM devices LIMIT 0;
 SELECT device_id,minute,at,cpu_pct,mem_pct,disk_pct FROM device_samples LIMIT 0;
 SELECT id,name,synced,attempted,problem FROM gh_repos LIMIT 0;
 SELECT repo,id,updated,attempt,open FROM gh_runs LIMIT 0;
 SELECT repo,run,id,status,conclusion,queued,started,completed,runner FROM gh_jobs LIMIT 0`); err != nil {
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
		if rows.Scan(&id) != nil || !workspacePattern.MatchString(id) {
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
	return inspectSource(src, func(db *sql.DB) error {
		_, err := db.Exec("VACUUM INTO ?", dst)
		return err
	})
}

func (a *archiveStream) snapshot(dir string) (result error) {
	all, err := inspectStorage(context.Background(), dir, false)
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(dir, snapshotPrefix)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, os.RemoveAll(tmp)) }()
	if !opsPrivateDir(tmp) {
		return errSnapshot
	}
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
		if !all[id].main {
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
		}
		if err := a.finish(); err != nil {
			return err
		}
		ctx := context.Background()
		all, err := inventory(ctx, db, dir, false)
		if err != nil {
			return err
		}
		return checkFleets(ctx, db, dir, all)
	})
}
