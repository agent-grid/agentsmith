package cloud

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
)

// The control commit is the decision. Keep the desired selection or removal
// with the workspace, not the link (which disappears on disconnect). Only
// the workspace lock holder may stage or consume a change. No fleet writes
// are needed for a rolled-back decision, even on an existing installation.
const ghChangeSchema = `
CREATE TABLE IF NOT EXISTS gh_changes (
 workspace TEXT PRIMARY KEY REFERENCES workspaces(id) ON DELETE CASCADE,
 selection BLOB NOT NULL
);`

// Exactly one operation. A non-nil empty replacement purges every watch.
// Explicit provider removals can arrive even while a prior change awaits
// recovery. Fold them into the pending decision without reading the fleet.
type ghChange struct {
	Replace map[int64]string
	Remove  map[int64]bool
}

func ghPending(ctx context.Context, q authQuerier, wid string) (ghChange, error) {
	var data []byte
	var change ghChange
	if err := q.QueryRowContext(ctx, "SELECT selection FROM gh_changes WHERE workspace=?", wid).Scan(&data); err != nil {
		return change, err
	}
	if json.Unmarshal(data, &change) != nil || (change.Replace == nil) == (change.Remove == nil) {
		return change, errSnapshot
	}
	// Only our encoder writes this journal. Reject duplicate keys, unknown
	// fields and alternate representations before applying any deletion.
	encoded, err := json.Marshal(change)
	if err != nil || !bytes.Equal(data, encoded) {
		return change, errSnapshot
	}
	for id, name := range change.Replace {
		if id <= 0 || id > ghMaxID || !ghName.MatchString(name) {
			return change, errSnapshot
		}
	}
	for id, removed := range change.Remove {
		if id <= 0 || id > ghMaxID || !removed {
			return change, errSnapshot
		}
	}
	return change, nil
}

func ghStage(ctx context.Context, tx *sql.Tx, wid string, change ghChange) error {
	data, err := json.Marshal(change)
	if err != nil {
		return err
	}
	if !ghChanged(tx.ExecContext(ctx, `INSERT INTO gh_changes(workspace,selection) VALUES(?,?)
 ON CONFLICT(workspace) DO UPDATE SET selection=excluded.selection`, wid, data)) {
		return ghUnavailable
	}
	return nil
}

func ghStageSelection(ctx context.Context, tx *sql.Tx, a *ghAccess, selected map[int64]string) error {
	revision := randomID()
	result, err := tx.ExecContext(ctx, "UPDATE gh_links SET revision=? WHERE workspace=? AND revision=?", revision, a.workspace, a.revision)
	if err != nil {
		return err
	}
	if !ghChanged(result, nil) {
		return ghSelectionChanged
	}
	a.revision = revision
	return ghStage(ctx, tx, a.workspace, ghChange{Replace: selected})
}

// Preserve history only for IDs and names retained by this replacement.
func (change ghChange) apply(ctx context.Context, db *sql.DB) error {
	_, history, err := ghReadRepos(ctx, db, nil)
	if err != nil {
		return err
	}
	selected := maps.Clone(change.Replace)
	if len(history) == 0 && len(selected) == 0 {
		return nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range history {
		if change.Remove != nil && !change.Remove[r.ID] {
			continue
		}
		if name, ok := selected[r.ID]; ok && name == r.Name {
			delete(selected, r.ID)
			continue
		}
		if !ghChanged(tx.ExecContext(ctx, "DELETE FROM gh_repos WHERE id=?", r.ID)) {
			return ghUnavailable
		}
	}
	for id, name := range selected {
		if !ghChanged(tx.ExecContext(ctx, "INSERT INTO gh_repos(id,name) VALUES(?,?)", id, name)) {
			return ghUnavailable
		}
	}
	return tx.Commit()
}

// Called under the workspace lock before any fleet callback, including
// startup and maintenance. A crash after applying the fleet transaction
// but before retiring the intent just repeats the same ID/name diff.
// Preserve an empty read-only fleet by issuing no writes for an empty diff.
func (s *Server) ghFinalize(ctx context.Context, db *sql.DB, wid string) error {
	change, err := ghPending(ctx, s.DB, wid)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := change.apply(ctx, db); err != nil {
		return err
	}
	if !ghChanged(s.DB.ExecContext(ctx, "DELETE FROM gh_changes WHERE workspace=?", wid)) {
		return ghUnavailable
	}
	return nil
}

func (s *Server) ghCommit(ctx context.Context, tx *sql.Tx, db *sql.DB, wid string) error {
	if err := tx.Commit(); err != nil {
		return err
	}
	return s.ghFinalize(ctx, db, wid)
}

// Run after the device fleet walk. It enters every materialized fleet,
// but skips unused workspaces. A withdrawal can commit before the first
// fleet access and still need its intent retired after a crash. Leave
// registered devices to the device walk's missing-file checks.
func (s *Server) reconcileGitHub(ctx context.Context) error {
	var after string
	for {
		var wid string
		err := s.DB.QueryRowContext(ctx, `SELECT c.workspace FROM gh_changes c
 JOIN workspaces w ON w.id=c.workspace AND w.deleted_at IS NULL
 WHERE c.workspace>? AND NOT EXISTS (
 SELECT 1 FROM device_credentials d WHERE d.workspace_id=c.workspace)
 ORDER BY c.workspace LIMIT 1`, after).Scan(&wid)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// Release the control cursor before entering the workspace lock.
		if err := s.fleet(ctx, wid, func(*sql.DB) error { return nil }); err != nil && !errors.Is(err, errWorkspace) {
			return err
		}
		after = wid
	}
}
