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
			// activateDevice may record a disabled failure receipt in
			// control. Keep independent evidence so recovery can tell it
			// apart from a restored device whose history has been lost.
			if rollback := tx.Rollback(); rollback != nil {
				return errors.Join(err, rollback)
			}
			_, record := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS device_failures(device_id TEXT PRIMARY KEY);
 INSERT INTO device_failures SELECT ?1 WHERE NOT EXISTS(SELECT 1 FROM devices WHERE id=?1)`, id)
			return errors.Join(err, record)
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
	_, err := db.ExecContext(ctx, "DELETE FROM devices WHERE id=? AND EXISTS(SELECT 1 FROM device_changes WHERE device_id=devices.id)", id)
	return err
}

// Run after the workspace sweep and before accepting requests. Ambiguous
// legacy mismatches need offline reconciliation, even for disabled records.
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

// Read and cross-check both sets completely before resolving any journal
// entry. Absence alone is never permission to erase history or a credential.
type devicePlan struct {
	matched          int
	remove, failures []string
	journal          bool
}

func deviceRecoveryPlan(ctx context.Context, control, db *sql.DB, wid string) (devicePlan, error) {
	var plan devicePlan
	rows, err := control.QueryContext(ctx, "SELECT device_id,token_hash='disabled:'||device_id FROM device_credentials WHERE workspace_id=?", wid)
	if err != nil {
		return plan, err
	}
	defer rows.Close()
	grants := make(map[string]bool)
	for rows.Next() {
		var id string
		var disabled bool
		if rows.Scan(&id, &disabled) != nil || !workspacePattern.MatchString(id) {
			return plan, errSnapshot
		}
		if _, ok := grants[id]; ok {
			return plan, errSnapshot
		}
		grants[id] = disabled
	}
	if err := rows.Err(); err != nil {
		return plan, err
	}

	plan.journal, err = hasDeviceJournal(ctx, db)
	if err != nil {
		return plan, err
	}
	query := "SELECT id,0 FROM devices"
	if plan.journal {
		// A damaged journal may have lost its foreign key or primary key.
		// Never clear entries that cannot be tied to a single fleet row.
		var ambiguous bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM device_changes c LEFT JOIN devices d ON d.id=c.device_id
 GROUP BY c.device_id HAVING count(d.id)<>1)`).Scan(&ambiguous); err != nil || ambiguous {
			return plan, errSnapshot
		}
		query = `SELECT id,EXISTS(SELECT 1 FROM device_changes WHERE device_id=devices.id) FROM devices`
	}
	devices, err := db.QueryContext(ctx, query)
	if err != nil {
		return plan, err
	}
	defer devices.Close()
	for devices.Next() {
		var id string
		var staged bool
		if devices.Scan(&id, &staged) != nil || !workspacePattern.MatchString(id) {
			return plan, errSnapshot
		}
		if _, ok := grants[id]; ok {
			plan.matched++
			delete(grants, id)
			continue
		}
		var foreign bool
		if !staged || control.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM device_credentials WHERE device_id=?)", id).Scan(&foreign) != nil || foreign {
			return plan, errSnapshot
		}
		plan.remove = append(plan.remove, id)
	}
	if err := devices.Err(); err != nil {
		return plan, err
	}
	var receipts bool
	if err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='device_failures')").Scan(&receipts); err != nil {
		return plan, err
	}
	if receipts {
		rows, err := db.QueryContext(ctx, `SELECT f.device_id,count(*)<>1 OR EXISTS(
 SELECT 1 FROM devices d WHERE d.id=f.device_id) FROM device_failures f GROUP BY f.device_id`)
		if err != nil {
			return plan, err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var ambiguous bool
			if rows.Scan(&id, &ambiguous) != nil || !workspacePattern.MatchString(id) || ambiguous {
				return plan, errSnapshot
			}
			if disabled, ok := grants[id]; ok && !disabled {
				return plan, errSnapshot
			}
			var foreign bool
			if err := control.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM device_credentials
 WHERE device_id=? AND workspace_id<>?)`, id, wid).Scan(&foreign); err != nil || foreign {
				return plan, errSnapshot
			}
			delete(grants, id)
			plan.failures = append(plan.failures, id)
		}
		if err := rows.Err(); err != nil {
			return plan, err
		}
	}
	if len(grants) > 0 {
		return plan, errSnapshot
	}
	return plan, nil
}

func (s *Server) reconcileDeviceFleet(ctx context.Context, db *sql.DB, wid string) error {
	plan, err := deviceRecoveryPlan(ctx, s.DB, db, wid)
	if err != nil {
		return err
	}
	if !plan.journal && len(plan.failures) == 0 {
		return nil
	}
	var owner string
	if err := s.DB.QueryRowContext(ctx, `SELECT min(m.user_id) FROM members m
 JOIN users u ON u.id=m.user_id WHERE m.workspace_id=? AND m.role='owner'
 HAVING count(*)=1 AND EXISTS(SELECT 1 FROM identities i WHERE i.user_id=m.user_id)`, wid).Scan(&owner); err != nil {
		return err
	}
	if err := checkBinding(ctx, db, wid, owner); err != nil {
		return err
	}
	for _, id := range plan.failures {
		if _, err := s.DB.ExecContext(ctx, `DELETE FROM device_credentials WHERE workspace_id=? AND device_id=? AND token_hash='disabled:'||device_id`, wid, id); err != nil {
			return err
		}
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range plan.remove {
		if _, err := tx.ExecContext(ctx, "DELETE FROM devices WHERE id=? AND EXISTS(SELECT 1 FROM device_changes WHERE device_id=devices.id)", id); err != nil {
			return err
		}
	}
	if len(plan.failures) > 0 {
		if _, err := tx.ExecContext(ctx, "DELETE FROM device_failures"); err != nil {
			return err
		}
	}
	if plan.journal {
		if _, err := tx.ExecContext(ctx, "DELETE FROM device_changes"); err != nil {
			return err
		}
	}
	return tx.Commit()
}
