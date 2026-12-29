package cloud

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"time"
)

const workspaceCreationIndex = `CREATE INDEX IF NOT EXISTS team_audit_creation
 ON team_audit(actor_id,at DESC) WHERE action='workspace_created'`

// Pace storage growth independently for each owner. The signup workspace
// counts, as do creations later deleted. Membership and current workspace
// totals never enter this decision. The audit index bounds work even for
// owners with large histories of other activity.
func workspaceRetry(ctx context.Context, tx *sql.Tx, uid string, now int64) (int64, error) {
	var retry int64
	for _, window := range []struct {
		count int
		span  time.Duration
	}{{5, time.Minute}, {30, 24 * time.Hour}} {
		var at int64
		err := tx.QueryRowContext(ctx, `SELECT at FROM team_audit
 WHERE actor_id=? AND action='workspace_created'
 ORDER BY at DESC LIMIT 1 OFFSET ?`, uid, window.count-1).Scan(&at)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return 0, err
		}
		retry = max(retry, at+int64(window.span/time.Second)-now)
	}
	return retry, nil
}

const fleetSchema = deviceFleetSchema + ";" + githubFleetSchema

// Called under the fleet lock, after checking the live workspace. A first
// writer must have either an issued activation ticket or a GitHub link.
// Ordinary dashboard reads, exports and unsuccessful removals need neither
// an on-disk schema nor a journal. Use a private, read-only empty fleet so
// an unexpected write cannot silently succeed in an ephemeral database.
func (s *Server) openFleet(ctx context.Context, id string) (*sql.DB, error) {
	path := fleetDBPath(s.Config.DataDir, id)
	if st, err := os.Lstat(path); err == nil {
		if !st.Mode().IsRegular() {
			return nil, errConfig
		}
		db, err := database(ctx, path, fleetSchema)
		if err != nil {
			return nil, err
		}
		if err := checkBinding(ctx, db, id, ""); err != nil {
			db.Close()
			return nil, err
		}
		return db, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var writable, registered bool
	err := s.DB.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM device_pairs WHERE workspace_id=? AND state='approved'
        AND ticket_hash IS NOT NULL AND expires_at>?)
 OR EXISTS(SELECT 1 FROM gh_links WHERE workspace=?),
 EXISTS(SELECT 1 FROM device_credentials WHERE workspace_id=?)`, id, s.Now().Unix(), id, id).Scan(&writable, &registered)
	if err != nil {
		return nil, err
	}
	if registered {
		return nil, errSnapshot
	}
	if writable {
		var owner string
		if err := s.DB.QueryRowContext(ctx, "SELECT min(user_id) FROM members WHERE workspace_id=? AND role='owner' HAVING count(*)=1", id).Scan(&owner); err != nil {
			return nil, err
		}
		return database(ctx, path, boundSchema(id, owner))
	}
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, fleetSchema+"; PRAGMA query_only=ON;"); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}
