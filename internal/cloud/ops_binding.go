package cloud

import (
	"context"
	"database/sql"
)

// The marker lives in the fleet so it follows the history through WAL
// recovery, backup and restore. Neither a pathname nor a GitHub repository
// (which may be shared by several installations) establishes ownership.
const bindingSchema = `CREATE TABLE fleet_binding (
 singleton INTEGER PRIMARY KEY CHECK(singleton=1),
 workspace TEXT NOT NULL, owner TEXT NOT NULL
);`

func boundSchema(wid, owner string) string {
	// Only generated, fixed-width hex IDs are passed to schema initialization.
	if !workspacePattern.MatchString(wid) || !workspacePattern.MatchString(owner) {
		return ""
	}
	return fleetSchema + ";" + bindingSchema + "INSERT INTO fleet_binding VALUES(1,'" + wid + "','" + owner + "');"
}

func checkBinding(ctx context.Context, db *sql.DB, wid, owner string) error {
	var id, user string
	err := db.QueryRowContext(ctx, `SELECT workspace,owner FROM fleet_binding
 WHERE singleton=1 AND (SELECT count(*) FROM fleet_binding)=1
 AND EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='fleet_binding')`).Scan(&id, &user)
	if err != nil || id != wid || !workspacePattern.MatchString(user) || owner != "" && user != owner {
		return errSnapshot
	}
	return nil
}

func bindLegacy(ctx context.Context, db *sql.DB, wid, owner string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, bindingSchema); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO fleet_binding VALUES(1,?,?)", wid, owner); err != nil {
		return err
	}
	return tx.Commit()
}

// Run under the exclusive volume lock. Finish this read-only pass for
// every file before installing even the first legacy marker or sweeping a
// tombstone. A control-only recovery replica has no fleet files to inspect.
func checkFleets(ctx context.Context, control *sql.DB, dir string, all fleetInventory) error {
	for wid, state := range all {
		if state.initializing {
			image, err := initialImage(ctx, boundSchema(wid, state.owner))
			if err != nil {
				return err
			}
			if n, err := checkInitial(fleetDBPath(dir, wid), image); err != nil || n < 0 {
				return errSnapshot
			}
		}
		if !state.main {
			continue
		}
		err := inspectSource(fleetDBPath(dir, wid), func(db *sql.DB) error {
			if err := checkFleetSnapshot(db); err != nil {
				return err
			}
			var present bool
			if err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='fleet_binding' COLLATE NOCASE)").Scan(&present); err != nil {
				return err
			}
			if present {
				if err := checkBinding(ctx, db, wid, state.owner); err != nil {
					return err
				}
			} else {
				// Old files have no marker. Only an exact, nonempty device
				// inventory can tie such a file to this workspace.
				if state.deleted || !state.registered {
					return errSnapshot
				}
				state.legacy = true
			}
			if state.deleted {
				return nil
			}
			plan, err := deviceRecoveryPlan(ctx, control, db, wid)
			if err != nil {
				return err
			}
			if state.legacy && (plan.matched == 0 || len(plan.remove) != 0 || len(plan.failures) != 0) {
				return errSnapshot
			}
			return nil
		})
		if err != nil {
			return err
		}
		all[wid] = state
	}
	return nil
}

func migrateBindings(ctx context.Context, dir string, all fleetInventory) error {
	for id, state := range all {
		if state.legacy {
			if err := opsDB(fleetDBPath(dir, id), func(db *sql.DB) error { return bindLegacy(ctx, db, id, state.owner) }); err != nil {
				return err
			}
		}
	}
	return nil
}
