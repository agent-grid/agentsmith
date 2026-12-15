package cloud

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"

	_ "modernc.org/sqlite"
)

var workspacePattern = regexp.MustCompile("^[0-9a-f]{32}$")
var errWorkspace = errors.New("workspace unavailable")

func randomID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func secret() string {
	var b [32]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func digest(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])
}

func privateDir(dir string) error {
	if !trustedParent(dir) {
		return errConfig
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	st, err := os.Lstat(dir)
	if err != nil || !st.IsDir() || !privateObject(dir, st) {
		return errConfig
	}
	return nil
}

func database(ctx context.Context, path, schema string) (*sql.DB, error) {
	if schema == "" || !opsPrivateDir(filepath.Dir(path)) {
		return nil, errConfig
	}
	// Create only a new file. Never open a preexisting path for writing before
	// validating it and all journal files, including during crash recovery.
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		if err := initializeDB(ctx, path, schema); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	if checkDBFiles(path) != nil {
		return nil, errConfig
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	abs = filepath.ToSlash(abs)
	if runtime.GOOS == "windows" {
		abs = "/" + abs
	}
	u := url.URL{Scheme: "file", Path: abs}
	q := url.Values{"mode": {"rw"}, "_pragma": {"busy_timeout(5000)", "foreign_keys(1)", "secure_delete(ON)", "journal_mode(WAL)", "synchronous(FULL)"}, "_txlock": {"immediate"}}
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	var version int
	err = db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version)
	if err == nil && version != 1 {
		err = errSnapshot
	}
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

const controlSchema = authSchema + ";" + teamSchema + ";" + deviceSchema + ";" + githubSchema

func openControl(ctx context.Context, dir string) (*sql.DB, error) {
	if interrupted(dir, nil) {
		return nil, errDataLock
	}
	if err := privateDir(dir); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil || interrupted(dir, entries) {
		return nil, errDataLock
	}
	if !firstControl(dir, entries) {
		all, err := inspectControl(ctx, dir, false)
		if err != nil {
			return nil, err
		}
		if err := migrateBindings(ctx, dir, all); err != nil {
			return nil, err
		}
		for id, state := range all {
			if state.initializing {
				if err := initializeDB(ctx, fleetDBPath(dir, id), boundSchema(id, state.owner)); err != nil {
					return nil, err
				}
			}
		}
	}
	db, err := database(ctx, filepath.Join(dir, "control.db"), controlSchema)
	if err != nil {
		return nil, err
	}
	// Existing control databases also need bounded per-owner lookups.
	if _, err := db.ExecContext(ctx, workspaceCreationIndex+";"+ghChangeSchema); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// Never form a path from a tenant-supplied name. Bound the number of live
// handles and serialize deletion with all readers, including background jobs.
// No caller may hold a control transaction while entering this function.
func (s *Server) fleet(ctx context.Context, id string, fn func(*sql.DB) error) error {
	if !workspacePattern.MatchString(id) {
		return errWorkspace
	}
	shard := &s.locks[sha256.Sum256([]byte(id))[0]]
	shard.Lock()
	defer shard.Unlock()
	var exists int
	if err := s.DB.QueryRowContext(ctx, "SELECT 1 FROM workspaces WHERE id=? AND deleted_at IS NULL", id).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errWorkspace
		}
		return err
	}
	db, err := s.openFleet(ctx, id)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := s.ghFinalize(ctx, db, id); err != nil {
		return err
	}
	return fn(db)
}

func (s *Server) destroyFleet(ctx context.Context, id string) error {
	if !workspacePattern.MatchString(id) {
		return errWorkspace
	}
	shard := &s.locks[sha256.Sum256([]byte(id))[0]]
	shard.Lock()
	defer shard.Unlock()
	var deleted sql.NullInt64
	err := s.DB.QueryRowContext(ctx, "SELECT deleted_at FROM workspaces WHERE id=?", id).Scan(&deleted)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && (!deleted.Valid || deleted.Int64 <= 0) {
		return errWorkspace
	}
	path := fleetDBPath(s.Config.DataDir, id)
	if !opsPrivateDir(filepath.Dir(path)) {
		return errConfig
	}
	if _, err := os.Lstat(path + ".init"); !errors.Is(err, os.ErrNotExist) {
		return errSnapshot
	}
	// A retry after the tombstone was retired is a no-op only if every
	// file is already gone. Validate the whole set before removing any.
	var remove []string
	for _, suffix := range sqliteFiles {
		st, err := os.Lstat(path + suffix)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if !deleted.Valid || err != nil || !st.Mode().IsRegular() || !privateObject(path+suffix, st) {
			return errWorkspace
		}
		remove = append(remove, path+suffix)
	}
	if len(remove) > 0 && remove[0] == path {
		if err := inspectSource(path, func(db *sql.DB) error { return checkBinding(ctx, db, id, "") }); err != nil {
			return err
		}
	}
	// A migrated binding may exist only in the WAL. Persist the main
	// unlink first so a crash cannot leave an unbound main file. The
	// explicit tombstone still covers any remaining sidecars on retry.
	for i, file := range remove {
		if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
			return err
		}
		if i == 0 && file == path && len(remove) > 1 && runtime.GOOS != "windows" {
			if err := syncOpsDir(filepath.Dir(path)); err != nil {
				return err
			}
		}
	}
	// Persist removal before teamDestroy retires the control tombstone.
	// A retry after interruption may find all files already unlinked.
	if deleted.Valid && runtime.GOOS != "windows" {
		return syncOpsDir(filepath.Dir(path))
	}
	return nil
}

// Finish interrupted removals before accepting connections. File names aren't
// authoritative, so an orphaned file can never resurrect a workspace.
func (s *Server) sweep(ctx context.Context) error {
	all, err := inventory(ctx, s.DB, s.Config.DataDir, false)
	if err != nil {
		return err
	}
	for id, state := range all {
		if state.deleted && (state.main || state.sidecar) {
			if err := s.destroyFleet(ctx, id); err != nil {
				return err
			}
		}
	}
	return nil
}
