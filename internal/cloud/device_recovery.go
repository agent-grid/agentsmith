package cloud

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"time"
)

// The two WAL databases cannot commit atomically. Under the fleet lock,
// hide a change in the same fleet transaction as the new row (or before
// removing its credential). Only the committed control record decides
// whether to publish or erase it. Install the journal on first mutation
// so existing fleets and read-only empty workspaces need no migration.
func stageDevice(ctx context.Context, db *sql.DB, id string, info *devicePreview) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS device_changes (
 device_id TEXT PRIMARY KEY REFERENCES devices(id) ON DELETE CASCADE
 )`); err != nil {
		return err
	}
	if info != nil {
		if _, err := tx.ExecContext(ctx, "INSERT INTO devices(id,alias,mode,os,arch) VALUES(?,?,?,?,?)",
			id, info.Alias, info.Mode, info.OS, info.Arch); err != nil {
			return err
		}
	}
	// A credential with no history must still be explicitly revocable.
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO device_changes(device_id)
 SELECT id FROM devices WHERE id=?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

func hasDeviceJournal(ctx context.Context, db *sql.DB) (bool, error) {
	var installed bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema
 WHERE type='table' AND name='device_changes')`).Scan(&installed)
	return installed, err
}

// The grant committed but the caller has not received the token. If the
// fleet still proves this row hidden, release only our own undelivered
// grant. Leave ambiguous outcomes to reconciliation, as for a lost reply.
func (s *Server) publishDevice(parent context.Context, db *sql.DB, wid, id, hash string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 5*time.Second)
	defer cancel()
	_, err := db.ExecContext(ctx, "DELETE FROM device_changes WHERE device_id=?", id)
	if err == nil {
		return nil
	}
	var staged bool
	if check := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM device_changes WHERE device_id=?)", id).Scan(&staged); check != nil {
		return errors.Join(err, check)
	}
	if !staged {
		return nil
	}
	_, revokeErr := s.DB.ExecContext(ctx, `DELETE FROM device_credentials
 WHERE workspace_id=? AND device_id=? AND token_hash=?`, wid, id, hash)
	return errors.Join(err, revokeErr)
}

func (s *Server) finishDeviceChange(parent context.Context, db *sql.DB, wid, id string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 5*time.Second)
	defer cancel()
	var authorized bool
	if err := s.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM device_credentials
 WHERE workspace_id=? AND device_id=?)`, wid, id).Scan(&authorized); err != nil {
		return err
	}
	if authorized {
		_, err := db.ExecContext(ctx, "DELETE FROM device_changes WHERE device_id=?", id)
		return err
	}
	_, err := db.ExecContext(ctx, "DELETE FROM devices WHERE id=?", id)
	return err
}

// Run after the workspace sweep and before accepting requests. Old versions
// could leave either a fleet-only row or a credential without fleet history.
func (s *Server) reconcileDevices(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return s.walkDeviceFleets(ctx, 0)
}

// Page live control IDs, including workspaces with no remaining grant.
// Release each control cursor before taking a fleet lock. Skip never-used
// workspaces without creating databases or trusting file names as authority.
func (s *Server) walkDeviceFleets(ctx context.Context, retentionTime int64) error {
	const batch = 64
	var first error
	var after string
	for {
		rows, err := s.DB.QueryContext(ctx, `SELECT id,EXISTS(
 SELECT 1 FROM device_credentials c WHERE c.workspace_id=w.id) FROM workspaces w
 WHERE deleted_at IS NULL AND id>? ORDER BY id LIMIT ?`, after, batch)
		if err != nil {
			return err
		}
		var page [batch]struct {
			wid        string
			registered bool
		}
		n := 0
		for rows.Next() {
			if err := rows.Scan(&page[n].wid, &page[n].registered); err != nil {
				rows.Close()
				return err
			}
			n++
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, workspace := range page[:n] {
			if err := ctx.Err(); err != nil {
				return err
			}
			after = workspace.wid
			err := s.recoverDeviceWorkspace(ctx, workspace.wid, workspace.registered, retentionTime)
			if err != nil && !errors.Is(err, errWorkspace) && first == nil {
				first = err
			}
		}
		if n < batch {
			return first
		}
	}
}

func (s *Server) recoverDeviceWorkspace(ctx context.Context, wid string, registered bool, retentionTime int64) error {
	if !workspacePattern.MatchString(wid) {
		return errConfig
	}
	// A missing or truncated database is not evidence of individual
	// deletions. Never initialize an empty replacement and revoke grants.
	st, err := os.Lstat(fleetDBPath(s.Config.DataDir, wid))
	if !registered && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if registered && st.Size() == 0 {
		return errConfig
	}
	return s.fleet(ctx, wid, func(db *sql.DB) error {
		if err := s.reconcileDeviceFleet(ctx, db, wid); err != nil {
			return err
		}
		if retentionTime == 0 {
			return nil
		}
		// Retention must also run when repository polling is suspended.
		_, err := db.ExecContext(ctx, "DELETE FROM gh_runs WHERE open=0 AND updated<?", retentionTime-30*86400)
		return errors.Join(err, purgeDeviceFleet(ctx, db, retentionTime-deviceRetention))
	})
}

// Disabled restore credentials retain history without reporting access
// or quota usage.
func (s *Server) deviceHistoryIDs(ctx context.Context, wid string) (map[string]bool, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT device_id FROM device_credentials WHERE workspace_id=?", wid)
	if err != nil {
		return nil, err
	}
	creds, err := deviceIDs(rows)
	if err != nil {
		return nil, err
	}
	ids := make(map[string]bool, len(creds))
	for _, id := range creds {
		ids[id] = true
	}
	return ids, nil
}

func (s *Server) reconcileDeviceFleet(ctx context.Context, db *sql.DB, wid string) error {
	// Read both sets completely before deleting anything.
	unmatched, err := s.deviceHistoryIDs(ctx, wid)
	if err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, "SELECT id FROM devices")
	if err != nil {
		return err
	}
	ids, err := deviceIDs(rows)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if unmatched[id] {
			delete(unmatched, id)
			continue
		}
		if _, err := db.ExecContext(ctx, "DELETE FROM devices WHERE id=?", id); err != nil {
			return err
		}
	}
	for id := range unmatched {
		if _, err := s.DB.ExecContext(ctx, "DELETE FROM device_credentials WHERE workspace_id=? AND device_id=?", wid, id); err != nil {
			return err
		}
	}
	installed, err := hasDeviceJournal(ctx, db)
	if err != nil || !installed {
		return err
	}
	// Only rows with a committed control record remain.
	_, err = db.ExecContext(ctx, "DELETE FROM device_changes")
	return err
}
