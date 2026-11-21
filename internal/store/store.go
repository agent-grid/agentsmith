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
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver, registered as "sqlite"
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
		dsn = (&url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}).String()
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

// OpenQueryOnly opens an existing database for inspection (`server doctor`).
// The connection is read-only at the file level (mode=ro): no file is
// created, no migration runs, and closing it never checkpoints the WAL into
// the database or removes the -wal/-shm files, so committed WAL frames stay
// where the server left them (they are still read). query_only(1) also
// refuses SQL writes. It fails when the schema is not the one this binary
// expects.
func OpenQueryOnly(path string) (*Store, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("mode", "ro")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "query_only(1)")
	dsn := (&url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}).String() + "?" + q.Encode()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	var have int
	if err := db.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&have); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("read schema version: %w", err)
	}
	if have != len(migrations) {
		_ = db.Close()
		return nil, fmt.Errorf("database schema v%d, this binary expects v%d; start the server once with this binary to migrate", have, len(migrations))
	}
	return &Store{DB: db}, nil
}
