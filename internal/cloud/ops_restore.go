package cloud

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Authentication proves who wrote a backup, not whether a grant or a
// workspace has since been removed. Reconcile against an independently
// retained, up-to-date control DB while holding both storage locks. No
// sessions, recovery codes, invites, pairings, tokens or installation
// grants survive, even if they still appear in the current control DB.
func reconcileBackup(stage, current string) error {
	target, err := os.Lstat(stage)
	if err != nil || !target.IsDir() {
		return errRecovery
	}
	source, err := os.Lstat(current)
	if err != nil || !source.IsDir() || os.SameFile(target, source) {
		return errRecovery
	}
	ctx := context.Background()
	now, err := inspectStorage(ctx, current, true)
	if err != nil {
		return err
	}
	// Only a freshly unpacked stage can be reconciled. Never infer that
	// arbitrary files missing from the surviving set are ours to delete.
	entries, err := os.ReadDir(stage)
	if err != nil || len(entries) != 2 {
		return errRecovery
	}
	before, err := inspectControl(ctx, stage, false)
	if err != nil || len(now) == 0 && len(before) > 0 {
		return errRecovery
	}
	for _, state := range before {
		if state.sidecar || state.initializing || state.deleted && state.main {
			return errRecovery
		}
	}
	authority := filepath.Join(stage, "authority.db")
	if err := copySnapshot(filepath.Join(current, "control.db"), authority); err != nil {
		return err
	}
	defer func() { _ = os.Remove(authority) }()
	if err := opsDB(authority, checkControlSnapshot); err != nil {
		return err
	}
	control := filepath.Join(stage, "control.db")
	var active []string
	err = opsDB(control, func(db *sql.DB) error {
		if _, err := db.Exec("ATTACH DATABASE ? AS authority", authority); err != nil {
			return err
		}
		// Workspace transfer is unsupported. A surviving workspace must
		// still have the same owner and at least one exact login in common.
		// A device cannot transfer either, even in a control-only replica.
		var changed bool
		if err := db.QueryRow(`SELECT EXISTS(
 SELECT 1 FROM main.workspaces w JOIN authority.workspaces a ON a.id=w.id
 WHERE w.deleted_at IS NULL AND a.deleted_at IS NULL AND NOT EXISTS(
 SELECT 1 FROM main.members m JOIN authority.members n USING(workspace_id,user_id)
 JOIN main.identities i ON i.user_id=m.user_id
 JOIN authority.identities j ON j.user_id=i.user_id AND j.provider=i.provider AND j.subject=i.subject
 WHERE m.workspace_id=w.id AND m.role='owner' AND n.role='owner'))
 OR EXISTS(SELECT 1 FROM main.device_credentials c
 JOIN authority.device_credentials d ON d.device_id=c.device_id
 WHERE d.workspace_id<>c.workspace_id)`).Scan(&changed); err != nil || changed {
			return errRecovery
		}
		if err := migrateBindings(ctx, stage, before); err != nil {
			return err
		}
		if err := clearExcept(db, "users", "identities", "workspaces", "members", "device_credentials"); err != nil {
			return err
		}
		// Purge stale links before pruning users, then remove whole workspaces
		// that lost their owner. Never grant a new member access to old history.
		if _, err := db.Exec(`DELETE FROM identities WHERE NOT EXISTS (
 SELECT 1 FROM authority.identities a WHERE a.provider=identities.provider
 AND a.subject=identities.subject AND a.user_id=identities.user_id);
 DELETE FROM users WHERE NOT EXISTS (SELECT 1 FROM identities WHERE identities.user_id=users.id)
 OR NOT EXISTS (SELECT 1 FROM authority.users a WHERE a.id=users.id);
 DELETE FROM members WHERE NOT EXISTS (
 SELECT 1 FROM authority.members m WHERE m.workspace_id=members.workspace_id
 AND m.user_id=members.user_id AND m.role=members.role);
 DELETE FROM workspaces WHERE deleted_at IS NULL AND
 (NOT EXISTS (SELECT 1 FROM authority.workspaces a WHERE a.id=workspaces.id AND a.deleted_at IS NULL)
 OR NOT EXISTS (SELECT 1 FROM members m WHERE m.workspace_id=workspaces.id AND m.role='owner'));
 DELETE FROM device_credentials WHERE NOT EXISTS (
 SELECT 1 FROM authority.device_credentials c WHERE c.workspace_id=device_credentials.workspace_id
 AND c.device_id=device_credentials.device_id);
 UPDATE device_credentials SET token_hash='disabled:' || device_id;`); err != nil {
			return err
		}
		if err := checkSnapshot(db); err != nil {
			return err
		}
		var err error
		active, err = snapshotIDs(db)
		return err
	})
	if err != nil {
		return err
	}
	if err := os.Remove(authority); err != nil {
		return err
	}
	keep := make(map[string]bool, len(active))
	for _, id := range active {
		keep[id] = true
	}
	for id, state := range before {
		if !state.main {
			continue
		}
		path := fleetDBPath(stage, id)
		if !keep[id] {
			if err := os.Remove(path); err != nil {
				return err
			}
			continue
		}
		if err := opsDB(path, func(db *sql.DB) error {
			return recoverFleet(db, control, id)
		}); err != nil {
			return err
		}
		if err := syncSnapshot(path); err != nil {
			return err
		}
	}
	if _, err := inspectControl(ctx, stage, false); err != nil {
		return err
	}
	return syncSnapshot(control)
}

// Use a positive list so new credential tables can't silently enter service
// on rollback. SQLite internal tables (including sequences) are reserved.
func clearExcept(db *sql.DB, keep ...string) error {
	rows, err := db.Query("SELECT name FROM main.sqlite_schema WHERE type='table' AND name NOT GLOB 'sqlite_*'")
	if err != nil {
		return err
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("PRAGMA defer_foreign_keys=ON"); err != nil {
		return err
	}
	for _, table := range tables {
		if slices.Contains(keep, table) {
			continue
		}
		if _, err = tx.Exec(`DELETE FROM main."` + strings.ReplaceAll(table, `"`, `""`) + `"`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// The revoke endpoint and retention sweep both use the credential row.
// Keep only a disabled handle (never a valid SHA-256 digest) for historical
// devices. Purge runner mappings and live status until a new pairing.
func recoverFleet(db *sql.DB, control, id string) error {
	if _, err := db.Exec("ATTACH DATABASE ? AS control", control); err != nil {
		return err
	}
	var failed bool
	if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE name='device_failures')").Scan(&failed); err != nil {
		return err
	}
	if failed {
		if _, err := db.Exec(`DELETE FROM control.device_credentials WHERE workspace_id=? AND device_id IN (SELECT device_id FROM main.device_failures)`, id); err != nil {
			return err
		}
	}
	if err := clearExcept(db, "devices", "device_samples", "fleet_binding"); err != nil {
		return err
	}
	if _, err := db.Exec(`DELETE FROM devices WHERE NOT EXISTS (
 SELECT 1 FROM control.device_credentials c WHERE c.workspace_id=? AND c.device_id=devices.id)`, id); err != nil {
		return err
	}
	// Apply the seven-day device sample retention window before publication.
	if _, err := db.Exec("DELETE FROM device_samples WHERE at<=?", time.Now().Add(-7*24*time.Hour).Unix()); err != nil {
		return err
	}
	if _, err := db.Exec(`UPDATE devices SET last_seen=0, cpu_pct=NULL, mem_pct=NULL,
 disk_pct=NULL, discovery='unknown', runners='[]'`); err != nil {
		return err
	}
	return checkSnapshot(db)
}

func syncSnapshot(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}
