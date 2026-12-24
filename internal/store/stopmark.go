package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// Audit actions of a user's stop mark.
const (
	ActionMachineStopMark  = "machine_stop_mark"
	ActionMachineStopClear = "machine_stop_clear"
)

// currentAt4 is CurrentSQL with its parameter numbered.
var currentAt4 = strings.Replace(CurrentSQL, "?", "?4", 1)

// setStoppedSQL applies who replaces whom. A user replaces the others and is
// never replaced by them; the scaler replaces the runner rule and also a
// user's removal of a mark, since a machine it stopped will not report. The
// runner rule writes only while the machine is not current at at, so a report
// accepted after the rule read the machine wins. Parameters: at, by, machine
// id, the current cutoff (at − OnlineAfter).
var setStoppedSQL = `UPDATE machines AS m SET stopped_at = ?1, stopped_by = ?2 WHERE m.id = ?3 AND m.revoked_at IS NULL
	AND (m.stopped_by = '' OR (?2 IN ('user', 'scaler') AND (m.stopped_by = 'runners' OR m.stopped_at = 0))
	     OR (?2 = 'user' AND m.stopped_by = 'scaler'))
	AND (?2 <> 'runners' OR NOT COALESCE(` + currentAt4 + `, 0))`

func setStoppedArgs(id, by string, at int64) []any {
	return []any{at, by, id, at - int64(OnlineAfter/time.Second)}
}

// SetMachineStopped marks a machine as stopped on purpose at at (unix
// seconds) by api.StoppedByUser, StoppedByRunners or StoppedByScaler. A mark
// that may not be replaced stays, without an error.
func (s *Store) SetMachineStopped(ctx context.Context, id, by string, at int64) error {
	if by != api.StoppedByUser && by != api.StoppedByRunners && by != api.StoppedByScaler {
		return fmt.Errorf("unknown stop mark source %q", by)
	}
	res, err := s.DB.ExecContext(ctx, setStoppedSQL, setStoppedArgs(id, by, at)...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	_, err = s.GetMachine(ctx, id)
	return err
}

// ClearMachineStopped removes every trace of a mark, a user's included: the
// machine reports again, or is being started.
func (s *Store) ClearMachineStopped(ctx context.Context, id string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE machines SET stopped_at = 0, stopped_by = '' WHERE id = ?`, id)
	return err
}

// UserStopMark is the dashboard's mark (on) or its removal of any mark, with
// one audit row when something changed. After a removal the runner rule leaves
// the machine alone until it reports.
func (s *Store) UserStopMark(ctx context.Context, id string, on bool, actor DrainActor) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var found int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM machines WHERE id = ? AND revoked_at IS NULL`, id).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	var res sql.Result
	action := ActionMachineStopClear
	if on {
		action = ActionMachineStopMark
		res, err = tx.ExecContext(ctx, setStoppedSQL, setStoppedArgs(id, api.StoppedByUser, Unix(s.now()))...)
	} else {
		res, err = tx.ExecContext(ctx, `UPDATE machines SET stopped_at = 0, stopped_by = 'user' WHERE id = ? AND stopped_at > 0`, id)
	}
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	if err := audit(ctx, tx, s.now(), actor.Actor, action, id, auditDetail{IP: actor.IP}); err != nil {
		return err
	}
	return tx.Commit()
}

// StoppedMachines returns the marked machines that are not current: those the
// counts and warnings take as stopped, not offline.
func (s *Store) StoppedMachines(ctx context.Context) (map[string]bool, error) {
	machines, err := s.ListMachines(ctx)
	if err != nil {
		return nil, err
	}
	now := s.now()
	out := map[string]bool{}
	for _, m := range machines {
		if m.StopMark(now) != nil {
			out[m.ID] = true
		}
	}
	return out, nil
}

// stoppedSQL is MachineRow.StopMark != nil over machines m, for queries that
// also apply NOT CurrentSQL.
const stoppedSQL = `(m.stopped_at > 0 AND m.rejected_reason = '')`

// HoldLabels is Settings.scaler.hold_labels: GitHub runner labels that mark a
// machine as held. Empty until the setting is stored.
func (s *Store) HoldLabels(ctx context.Context) ([]string, error) {
	var scaler struct {
		HoldLabels []string `json:"hold_labels"`
	}
	_, err := s.GetSetting(ctx, "scaler", &scaler)
	return scaler.HoldLabels, err
}
