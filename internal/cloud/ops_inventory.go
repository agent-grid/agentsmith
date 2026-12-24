package cloud

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Only the control database establishes ownership. A live workspace may
// still be lazy. A tombstone may have just a journal left after a crash.
type fleetState struct {
	deleted, registered, main, sidecar bool
	owner                              string
	legacy, initializing               bool
}

type fleetInventory map[string]fleetState

func inventory(ctx context.Context, db *sql.DB, dir string, controlOnly bool) (fleetInventory, error) {
	rows, err := db.QueryContext(ctx, `SELECT w.id,w.deleted_at,
 EXISTS(SELECT 1 FROM device_credentials c WHERE c.workspace_id=w.id),
 coalesce((SELECT user_id FROM members WHERE workspace_id=w.id AND role='owner'),'')
 FROM workspaces w`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := make(fleetInventory)
	for rows.Next() {
		var id string
		var deleted sql.NullInt64
		var state fleetState
		if rows.Scan(&id, &deleted, &state.registered, &state.owner) != nil || !workspacePattern.MatchString(id) || deleted.Valid && deleted.Int64 <= 0 {
			return nil, errSnapshot
		}
		if _, ok := all[id]; ok {
			return nil, errSnapshot
		}
		state.deleted = deleted.Valid
		all[id] = state
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	fleets := filepath.Join(dir, "fleets")
	if _, err := os.Lstat(fleets); controlOnly && errors.Is(err, os.ErrNotExist) {
		return all, nil
	}
	if !opsPrivateDir(fleets) {
		return nil, errSnapshot
	}
	entries, err := os.ReadDir(fleets)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		name := entry.Name()
		id, suffix, found := strings.Cut(name, ".db")
		if !found || suffix != ".init" && !slices.Contains(sqliteFiles[:], suffix) {
			return nil, errSnapshot
		}
		state, ok := all[id]
		st, err := entry.Info()
		if !ok || err != nil || !st.Mode().IsRegular() || !privateObject(filepath.Join(fleets, name), st) {
			return nil, errSnapshot
		}
		if suffix == ".init" {
			state.initializing = true
		} else if suffix == "" {
			if !state.deleted && st.Size() == 0 {
				return nil, errSnapshot
			}
			state.main = true
		} else {
			state.sidecar = true
		}
		all[id] = state
	}
	for _, state := range all {
		if state.initializing && (state.main || state.sidecar || state.deleted || state.registered) {
			return nil, errSnapshot
		}
		if !state.deleted && !state.main && (state.sidecar || state.registered) {
			return nil, errSnapshot
		}
	}
	return all, nil
}

// Before allowing any writes, including creation of an upgrade index, read
// the complete authority and account for every file under the storage lock.
// Restore alone may use an independently replicated control-only directory.
func inspectStorage(ctx context.Context, dir string, controlOnly bool) (fleetInventory, error) {
	entries, err := os.ReadDir(dir)
	if err != nil || interrupted(dir, entries) {
		return nil, errDataLock
	}
	return inspectControl(ctx, dir, controlOnly)
}

func inspectControl(ctx context.Context, dir string, controlOnly bool) (fleetInventory, error) {
	for _, suffix := range sqliteFiles {
		if _, err := os.Lstat(filepath.Join(dir, "control.db.init"+suffix)); !errors.Is(err, os.ErrNotExist) {
			return nil, errSnapshot
		}
	}
	var all fleetInventory
	err := inspectSource(filepath.Join(dir, "control.db"), func(db *sql.DB) error {
		if err := checkControlSnapshot(db); err != nil {
			return err
		}
		var err error
		all, err = inventory(ctx, db, dir, controlOnly)
		if err != nil {
			return err
		}
		return checkFleets(ctx, db, dir, all)
	})
	return all, err
}
