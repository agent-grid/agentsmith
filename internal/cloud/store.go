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
	if !opsPrivateDir(filepath.Dir(path)) {
		return nil, errConfig
	}
	// Create only a new file. Never open a preexisting path for writing before
	// validating it and all journal files, including during crash recovery.
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		for _, suffix := range sqliteFiles[1:] {
			if _, err := os.Lstat(path + suffix); !errors.Is(err, os.ErrNotExist) {
				return nil, errConfig
			}
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if err != nil {
			return nil, err
		}
		if err = f.Close(); err != nil {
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
	q := url.Values{"_pragma": {"busy_timeout(5000)", "foreign_keys(1)", "secure_delete(ON)", "journal_mode(WAL)", "synchronous(FULL)"}, "_txlock": {"immediate"}}
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	tx, err := db.BeginTx(ctx, nil)
	if err == nil {
		var version int
		err = tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version)
		if err == nil && version > 1 {
			err = errors.New("newer cloud database")
		}
		if err == nil && version == 0 {
			_, err = tx.ExecContext(ctx, schema+"; PRAGMA user_version=1;")
		}
		if err == nil {
			err = tx.Commit()
		} else {
			_ = tx.Rollback()
		}
	}
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func openControl(ctx context.Context, dir string) (*sql.DB, error) {
	if err := privateDir(dir); err != nil {
		return nil, err
	}
	if err := privateDir(filepath.Join(dir, "fleets")); err != nil {
		return nil, err
	}
	db, err := database(ctx, filepath.Join(dir, "control.db"), authSchema+";"+teamSchema+";"+deviceSchema+";"+githubSchema)
	if err != nil {
		return nil, err
	}
	// Existing control databases also need bounded per-owner lookups.
	if _, err := db.ExecContext(ctx, workspaceCreationIndex); err != nil {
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
	return fn(db)
}

func (s *Server) destroyFleet(ctx context.Context, id string) error {
	if !workspacePattern.MatchString(id) {
		return errWorkspace
	}
	shard := &s.locks[sha256.Sum256([]byte(id))[0]]
	shard.Lock()
	defer shard.Unlock()
	var live int
	if err := s.DB.QueryRowContext(ctx, "SELECT count(*) FROM workspaces WHERE id=? AND deleted_at IS NULL", id).Scan(&live); err != nil || live != 0 {
		return errWorkspace
	}
	for _, ext := range []string{".db-wal", ".db-shm", ".db-journal", ".db"} {
		if err := os.Remove(filepath.Join(s.Config.DataDir, "fleets", id+ext)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// Finish interrupted removals before accepting connections. File names aren't
// authoritative, so an orphaned file can never resurrect a workspace.
func (s *Server) sweep(ctx context.Context) error {
	entries, err := os.ReadDir(filepath.Join(s.Config.DataDir, "fleets"))
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		if len(name) != 35 || name[32:] != ".db" || !workspacePattern.MatchString(name[:32]) {
			continue
		}
		var live int
		if err := s.DB.QueryRowContext(ctx, "SELECT count(*) FROM workspaces WHERE id=? AND deleted_at IS NULL", name[:32]).Scan(&live); err != nil {
			return err
		}
		if live == 0 {
			if err := s.destroyFleet(ctx, name[:32]); err != nil {
				return err
			}
		}
	}
	return nil
}
