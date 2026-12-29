// Package store holds the SQLite schema, migrations and queries (SPEC.md §10).
//
// File ownership inside this package, so parallel branches do not collide:
// store.go, schema.go, kv.go are shared and frozen; fleet_*.go and auth_*.go
// belong to the fleet half of the server (machines, runners, samples, join
// tokens, sessions); jobs_*.go belongs to the jobs half (repos, runs, jobs,
// gh_runners, analytics inputs, demo seed).
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"syscall"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver, registered as "sqlite"

	"github.com/agent-grid/agentsmith/internal/platform"
)

// OnlineAfter is how recent a heartbeat must be for a machine (and its
// runners) to count as online. Every query that decides "online" uses it.
const OnlineAfter = 30 * time.Second

// Memory is the path that opens a private in-memory database.
const Memory = ":memory:"

var memSeq atomic.Int64

// Store wraps the database handle. Queries live in the files listed above.
type Store struct {
	DB *sql.DB
	// Clock is the time used for read-time rules such as unconfirmed jobs;
	// nil means time.Now. The server points it at its own clock.
	Clock func() time.Time
	// GitHubUsable reports whether there is a credential to sync GitHub with
	// now; without one, open jobs are only last known (JobGitHubStatus). nil
	// goes by the stored status alone. The server sets it.
	GitHubUsable func(context.Context) bool
	// ReleaseJob reports whether a job is a release job: only of those is it noted
	// how they failed (noteSetups). nil: of none. The server sets it.
	ReleaseJob func(labels []string, workflow, event string) bool
}

func (s *Store) now() time.Time {
	if s.Clock != nil {
		return s.Clock()
	}
	return time.Now()
}

// Open opens (creating if needed) the database at path and applies
// migrations. A new file is created 0600 and its directory 0700.
func Open(path string) (*Store, error) {
	var dsn string
	if path == Memory {
		// A unique name per Open: each in-memory store is private, even
		// when several are open in one process (tests).
		dsn = fmt.Sprintf("file:agentsmith-%d?mode=memory&cache=shared", memSeq.Add(1))
	} else {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
		// Create the file ourselves so it never exists with wider permissions.
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			return nil, err
		}
		_ = f.Close()
		if err := os.Chmod(path, 0o600); err != nil {
			return nil, err
		}
		// Escape the path so '?', '#' or '%' in a directory name cannot change
		// which file SQLite opens.
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		dsn = sqliteFileURI(abs)
	}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "foreign_keys(1)")
	if path != Memory {
		q.Add("_pragma", "journal_mode(WAL)")
		q.Add("_pragma", "synchronous(NORMAL)")
	}
	q.Add("_txlock", "immediate")
	sep := "?"
	if path == Memory {
		sep = "&"
	}
	db, err := sql.Open("sqlite", dsn+sep+q.Encode())
	if err != nil {
		return nil, err
	}
	if path == Memory {
		// One connection keeps the in-memory database alive and consistent.
		db.SetMaxOpenConns(1)
	} else {
		db.SetMaxOpenConns(8)
	}
	s := &Store{DB: db}
	if err := s.migrate(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// sqliteFileURI escapes metacharacters in the path and keeps a Windows
// drive letter in the path, where SQLite expects it.
func sqliteFileURI(path string) string {
	path = filepath.ToSlash(path)
	if runtime.GOOS == "windows" {
		path = "/" + path
	}
	return (&url.URL{Scheme: "file", Path: path}).String()
}

// Close closes the database.
func (s *Store) Close() error { return s.DB.Close() }

func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.DB.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		return err
	}
	var have int
	if err := s.DB.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&have); err != nil {
		return err
	}
	if have > len(migrations) {
		return fmt.Errorf("database schema v%d is newer than this binary (v%d)", have, len(migrations))
	}
	for v := have + 1; v <= len(migrations); v++ {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, migrations[v-1]); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migration v%d: %w", v, err)
		}
		if v == 45 {
			if err := migrateExclusions(ctx, tx); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("migration v%d: %w", v, err)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, v, time.Now().Unix()); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// ErrNotFound is returned by lookups that find no row.
var ErrNotFound = errors.New("not found")

// Unix converts a time to the stored representation.
func Unix(t time.Time) int64 { return t.Unix() }

// Time converts a stored timestamp back to UTC time.
func Time(sec int64) time.Time { return time.Unix(sec, 0).UTC() }

// NullTime converts a nullable stored timestamp to *time.Time.
func NullTime(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := Time(v.Int64)
	return &t
}

// OpenSnapshot opens a private copy of an existing database for inspection
// (`server doctor`), so nothing in the source directory is created or
// changed: not the database, not its -wal or -shm. It copies the database and
// its -wal (committed frames that are not checkpointed yet), never following
// a symlink, into a new 0700 temporary directory, and opens the copy with
// SQL writes refused (query_only) and no migration. close closes the store
// and removes the copy. It fails when the schema is not the one this binary
// expects. A copy taken while a server writes may be torn; the caller
// reports what it reads as a diagnosis, not as truth.
func OpenSnapshot(path string) (st *Store, closeFn func(), err error) {
	tmp, err := os.MkdirTemp("", "agentsmith-doctor-*")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { _ = os.RemoveAll(tmp) }
	defer func() {
		if err != nil {
			cleanup()
		}
	}()
	copyPath := filepath.Join(tmp, filepath.Base(path))
	if err := copyPrivate(path, copyPath, true); err != nil {
		return nil, nil, err
	}
	if err := copyPrivate(path+"-wal", copyPath+"-wal", false); err != nil {
		return nil, nil, err
	}
	if err := copyPrivate(path+".handsoff", copyPath+".handsoff", false); err != nil {
		return nil, nil, err
	}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "query_only(1)")
	dsn := sqliteFileURI(copyPath) + "?" + q.Encode()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, nil, err
	}
	db.SetMaxOpenConns(1)
	var have int
	if err := db.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&have); err != nil {
		_ = db.Close()
		return nil, nil, fmt.Errorf("read schema version: %w", err)
	}
	if have != len(migrations) {
		_ = db.Close()
		return nil, nil, fmt.Errorf("database schema v%d, this binary expects v%d; start the server once with this binary to migrate", have, len(migrations))
	}
	return &Store{DB: db}, func() { _ = db.Close(); cleanup() }, nil
}

// copyPrivate copies a regular file to a new 0600 file. A missing source is
// an error only when required.
func copyPrivate(src, dst string, required bool) error {
	in, err := platform.OpenNoFollow(src, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) && !required {
		return nil
	}
	if err != nil {
		return err
	}
	defer in.Close()
	if fi, err := in.Stat(); err != nil || !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", filepath.Base(src))
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
