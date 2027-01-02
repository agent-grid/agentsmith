package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// What the server's updater does with the database (SPEC.md §9.2). It never
// uses Open, which creates a missing file and migrates an old one: the updater
// may be another version than the server.

// UpdateAgent is an agent as the updater sees it.
type UpdateAgent struct {
	ID       string `json:"id"`
	SeenAt   int64  `json:"seen_at"`
	Protocol int    `json:"protocol"`
	Online   bool   `json:"online"`
	Refused  bool   `json:"refused"` // the server already refuses its protocol
}

// UpdateFacts is what the updater compares before and after.
type UpdateFacts struct {
	Schema   int           `json:"schema"`
	Machines int64         `json:"machines"`
	Jobs     int64         `json:"jobs"`
	Agents   []UpdateAgent `json:"agents"`
	// Power says why an update could forget a power action of the scaler, or
	// "": a switch is on, work is open, or its records can't be read.
	Power string `json:"power"`
	// Sound is the answer of PRAGMA integrity_check, when asked for.
	Sound string `json:"sound"`
}

// UpdateInspect says what InspectForUpdate reads beside the counts.
type UpdateInspect struct {
	Now   time.Time // for who is online
	Power bool
	Sound bool
	// Untouched opens a file that no server has open without making a -wal or
	// -shm beside it.
	Untouched bool
}

// plainDatabase refuses a link or anything else that is no regular file.
func plainDatabase(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("the database is not a regular file")
	}
	for _, more := range []string{"-wal", "-shm"} {
		info, err := os.Lstat(path + more)
		if err == nil && !info.Mode().IsRegular() {
			return fmt.Errorf("the database's %s is not a regular file", more)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func openForUpdate(path string, q url.Values) (*sql.DB, error) {
	if err := plainDatabase(path); err != nil {
		return nil, err
	}
	q.Add("_pragma", "busy_timeout(5000)")
	db, err := sql.Open("sqlite", sqliteFileURI(path)+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// InspectForUpdate reads a database of any version, and changes no row.
func InspectForUpdate(ctx context.Context, path string, what UpdateInspect) (out UpdateFacts, err error) {
	q := url.Values{"mode": {"rw"}} // a WAL database can't be read without its -shm
	if what.Untouched {
		if _, err := os.Lstat(path + "-wal"); errors.Is(err, fs.ErrNotExist) {
			q = url.Values{"mode": {"ro"}, "immutable": {"1"}}
		}
	}
	q.Add("_pragma", "query_only(1)")
	db, err := openForUpdate(path, q)
	if err != nil {
		return out, err
	}
	defer db.Close()
	if what.Sound {
		if err := db.QueryRowContext(ctx, `PRAGMA integrity_check(1)`).Scan(&out.Sound); err != nil {
			return out, fmt.Errorf("check the database: %w", err)
		}
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT COALESCE(MAX(version),0) FROM schema_migrations),
		(SELECT COUNT(*) FROM machines), (SELECT COUNT(*) FROM jobs)`).Scan(&out.Schema, &out.Machines, &out.Jobs); err != nil {
		return out, fmt.Errorf("read the database: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, COALESCE(last_seen_at,0), protocol_version, COALESCE(rejected_reason,'')<>''
		FROM machines WHERE revoked_at IS NULL ORDER BY id`)
	if err != nil {
		return out, fmt.Errorf("read the machines: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var a UpdateAgent
		if err := rows.Scan(&a.ID, &a.SeenAt, &a.Protocol, &a.Refused); err != nil {
			return out, err
		}
		a.Online = what.Now.Sub(Time(a.SeenAt)) <= OnlineAfter
		out.Agents = append(out.Agents, a)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if what.Power {
		out.Power = powerForUpdate(ctx, tx)
	}
	return out, nil
}

// powerForUpdate fails closed: what can't be read counts as open.
func powerForUpdate(ctx context.Context, tx *sql.Tx) string {
	set, err := scalerSettings(ctx, tx)
	if err != nil {
		return "the scaler's settings can't be read"
	}
	if set.StartEnabled || set.StopEnabled {
		return "the scaler may start or stop machines"
	}
	open, err := pendingEffects(ctx, tx)
	if err != nil {
		return "the scaler's open work can't be read"
	}
	starts, err := openStarts(ctx, tx)
	if err != nil {
		return "the scaler's start requests can't be read"
	}
	// An action that a person asked for counts too, until it has ended.
	var manual bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM scaler_actions WHERE kind<>'dry_run' AND refused='' AND ended_at=0)`).Scan(&manual); err != nil {
		return "the scaler's actions can't be read"
	}
	if manual || len(open) > 0 || len(starts) > 0 {
		return "the scaler has open work"
	}
	if _, err := handsOff(ctx, tx); err != nil {
		return "the scaler's inventory can't be read or does not fit its checkpoint"
	}
	return ""
}

// CopyForUpdate writes a whole copy of the database at path to the new file
// to, with the rows that are only in the -wal. SQLite does not promise that
// such a copy is on the disk, so it is synced here.
func CopyForUpdate(ctx context.Context, path, to string) (err error) {
	db, err := openForUpdate(path, url.Values{"mode": {"rw"}})
	if err != nil {
		return err
	}
	defer db.Close()
	// Made here, so that it never exists with wider rights.
	f, err := os.OpenFile(to, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		f.Close()
		if err != nil {
			os.Remove(to)
		}
	}()
	// VACUUM INTO an existing empty file works with the SQLite that is built in
	// (modernc.org/sqlite), and keeps that file. Some older ones refuse it.
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, to); err != nil {
		return fmt.Errorf("copy the database: %w", err)
	}
	return f.Sync()
}

// ErrInUse says that something else has the database open.
var ErrInUse = errors.New("something still uses the database")

// ErrDamaged says that SQLite can't read the file as a database.
var ErrDamaged = errors.New("the database is damaged")

// SettleForUpdate brings the rows that are only in the -wal into the database
// file itself, so that the file is whole without it.
func SettleForUpdate(ctx context.Context, path string) error {
	db, err := openForUpdate(path, url.Values{"mode": {"rw"}})
	if err != nil {
		return err
	}
	defer db.Close()
	var busy, frames, done int
	if err := db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &frames, &done); err != nil {
		if e := (*sqlite.Error)(nil); errors.As(err, &e) {
			if code := e.Code() & 0xff; code == sqlite3.SQLITE_CORRUPT || code == sqlite3.SQLITE_NOTADB {
				return fmt.Errorf("%w: %w", ErrDamaged, err)
			}
		}
		return fmt.Errorf("settle the database: %w", err)
	}
	if busy != 0 {
		return ErrInUse
	}
	return nil
}
