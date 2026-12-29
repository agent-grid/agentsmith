package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/scaler"
)

// The holds asked for before a stop (SPEC.md §3.10). The owner of a machine
// puts them on and takes them off; here is what was asked for.

// ScalerHold.Phase, as programs outside see it too. HoldSent is never stored:
// it is a hold with a stop that may still turn the machine off, or that is over
// and has not been answered with a release yet.
const (
	HoldWanted  = scaler.HoldWanted
	HoldSent    = scaler.HoldSent
	HoldRelease = scaler.HoldRelease
	HoldClosed  = "closed"
)

// ErrHoldOpen: the machine has a hold already, or a start or stop is under way.
var ErrHoldOpen = errors.New("the machine is held or being started or stopped")

// ErrNoHold: a stop without a hold of its machine that is wanted and recent.
var ErrNoHold = errors.New("the machine is not held for this stop")

// HoldSendFor is how long after it was asked for a hold a stop may be sent
// under it. The runners' owner lets them go by themselves later than that.
const HoldSendFor = 15 * time.Minute

// ErrHoldSent: a stop was sent under the hold and is not over.
var ErrHoldSent = errors.New("a stop under this hold is not over")

type ScalerHold struct {
	ID        int64
	MachineID string
	Phase     string
	PhaseAt   time.Time // when the phase began
	Roster    []scaler.Listener
	Since     time.Time // when it was asked for
	ActionID  int64     // the stop sent under it, 0 before
	Reason    string    // of its release
}

// AskHold writes down that the machine's runners are to be held, and which.
// allow, if any, judges the settings and the number of open holds, of all machines,
// in the same transaction.
func (s *Store) AskHold(ctx context.Context, machine string, roster []scaler.Listener, now time.Time, allow func(set api.ScalerSettings, open int) error) (h ScalerHold, err error) {
	if len(roster) == 0 {
		return h, errors.New("a hold without runners")
	}
	raw, err := json.Marshal(roster)
	if err != nil {
		return h, err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return h, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := checkHandsOff(ctx, tx, machine, nil, nil); err != nil {
		return h, err
	}
	var open int
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM scaler_holds WHERE machine_id = ?1 AND phase <> 'closed') +
		(SELECT COUNT(*) FROM scaler_actions WHERE machine_id = ?1 AND kind = 'auto' AND ended_at = 0)`, machine).Scan(&open); err != nil {
		return h, err
	}
	if open > 0 {
		return h, ErrHoldOpen
	}
	if allow != nil {
		set, err := scalerSettings(ctx, tx)
		if err != nil {
			return h, err
		}
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM scaler_holds WHERE phase <> 'closed'`).Scan(&open); err != nil {
			return h, err
		}
		if err := allow(set, open); err != nil {
			return h, err
		}
	}
	h = ScalerHold{MachineID: machine, Phase: HoldWanted, PhaseAt: Time(Unix(now)), Roster: roster, Since: Time(Unix(now))}
	res, err := tx.ExecContext(ctx, `INSERT INTO scaler_holds (machine_id, phase, roster, since) VALUES (?, ?, ?, ?)`, machine, h.Phase, raw, Unix(now))
	if err != nil {
		return h, err
	}
	if h.ID, err = res.LastInsertId(); err != nil {
		return h, err
	}
	return h, tx.Commit()
}

// ScalerHolds are all that are not closed, oldest first, as of one moment: one
// statement is one transaction. One that can't be read is an error, never a
// shorter list.
func (s *Store) ScalerHolds(ctx context.Context) ([]ScalerHold, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT h.id, h.machine_id, h.roster, h.since, h.action_id, h.reason,
		CASE WHEN r.id IS NOT NULL OR h.phase = 'hold' AND h.action_id <> 0 THEN 'stop_sent' ELSE h.phase END AS shown,
		CASE WHEN r.id IS NOT NULL OR h.phase = 'hold' AND h.action_id <> 0 THEN COALESCE(r.sent_at, a.sent_at, h.since) WHEN h.phase = 'hold' THEN h.since ELSE h.release_at END
		FROM scaler_holds h
		LEFT JOIN scaler_stops r ON r.hold_id = h.id AND r.state = 'possibly_sent'
		LEFT JOIN scaler_actions a ON a.id = h.action_id
		WHERE h.phase <> 'closed' ORDER BY h.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ScalerHold{}
	for rows.Next() {
		var h ScalerHold
		var roster string
		var since, phaseAt int64
		if err := rows.Scan(&h.ID, &h.MachineID, &roster, &since, &h.ActionID, &h.Reason, &h.Phase, &phaseAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(roster), &h.Roster); err != nil {
			return nil, fmt.Errorf("the runners of hold %d: %w", h.ID, err)
		}
		h.Since, h.PhaseAt = Time(since), Time(phaseAt)
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ReleaseHold asks for the runners back. Never while a stop sent under the hold
// is not over: it may still turn the machine off. The first reason stays.
func (s *Store) ReleaseHold(ctx context.Context, id int64, now time.Time, reason string) error {
	res, err := s.DB.ExecContext(ctx, `UPDATE scaler_holds SET phase = 'release', release_at = ?, reason = ? WHERE id = ? AND phase = 'hold'
		AND NOT EXISTS (SELECT 1 FROM scaler_actions a WHERE a.id = scaler_holds.action_id AND a.ended_at = 0)
		AND NOT EXISTS (SELECT 1 FROM scaler_stops r WHERE r.hold_id = scaler_holds.id AND r.state = 'possibly_sent')`, Unix(now), reason, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 1 {
		return err
	}
	var phase string
	if err := s.DB.QueryRowContext(ctx, `SELECT phase FROM scaler_holds WHERE id = ?`, id).Scan(&phase); err != nil {
		return err
	}
	if phase == HoldWanted {
		return ErrHoldSent
	}
	return nil // released already
}

// CloseHold: the runners take jobs again, or are gone. reason replaces that of
// the release, unless it is "".
func (s *Store) CloseHold(ctx context.Context, id int64, now time.Time, reason string) error {
	return oneRow(s.DB.ExecContext(ctx, `UPDATE scaler_holds SET phase = 'closed', closed_at = ?1, reason = COALESCE(NULLIF(?2, ''), reason) WHERE id = ?3 AND phase = 'release'`, Unix(now), reason, id))
}

// EndedHolds has, by machine, the last hold that was let go at since or later,
// also when it is not closed yet. PhaseAt is when that was.
func (s *Store) EndedHolds(ctx context.Context, since time.Time) (map[string]ScalerHold, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, machine_id, phase, since, release_at, action_id, reason FROM scaler_holds
		WHERE phase IN ('release', 'closed') AND release_at >= ? ORDER BY id`, Unix(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]ScalerHold{}
	for rows.Next() {
		var h ScalerHold
		var asked, let int64
		if err := rows.Scan(&h.ID, &h.MachineID, &h.Phase, &asked, &let, &h.ActionID, &h.Reason); err != nil {
			return nil, err
		}
		h.Since, h.PhaseAt = Time(asked), Time(let)
		out[h.MachineID] = h
	}
	return out, rows.Err()
}

// HeldWork is a job for which a held machine must not be stopped.
type HeldWork struct {
	Repo  string
	Given bool // to a held runner
	Ended bool
}

// HeldWork looks through the stored jobs since h was asked for, for one that a
// runner of h may still get, has or had, or that ended without any runner, as
// one that GitHub gave up. Repo is "" when there is none. access is, by runner
// id, which repositories may use an organization's runner: one that it leaves
// out may serve every repository of its owner.
func (s *Store) HeldWork(ctx context.Context, h ScalerHold, access []StopListener) (HeldWork, error) {
	return heldWork(ctx, s.DB, h, access)
}

func heldWork(ctx context.Context, q queryer, h ScalerHold, access []StopListener) (w HeldWork, err error) {
	// The first condition only lets SQLite use an index: no job is older.
	rows, err := q.QueryContext(ctx, `SELECT repo, COALESCE(runner_id, 0), runner_name, labels_json, status = 'completed' FROM jobs
		WHERE (created_at >= ?1 OR released_at >= ?1)
		AND (status <> 'completed' AND synced_at >= ?2 OR status = 'completed' AND conclusion <> 'skipped' AND COALESCE(completed_at, synced_at) >= ?2)`,
		Unix(h.Since.Add(-runnerWorkMax)), Unix(h.Since))
	if err != nil {
		return w, err
	}
	defer rows.Close()
	for rows.Next() {
		var name, raw string
		var id int64
		var labels []string
		if err := rows.Scan(&w.Repo, &id, &name, &raw, &w.Ended); err != nil {
			return w, err
		}
		if err := json.Unmarshal([]byte(raw), &labels); err != nil {
			return w, err
		}
		for _, l := range h.Roster {
			serves, org := routing.Scope(l.Scope, w.Repo)
			known := false
			for _, a := range access {
				if org && a.ID == l.ID {
					known = true
					serves = serves || slices.ContainsFunc(a.Repos, func(r string) bool { return strings.EqualFold(r, w.Repo) })
				}
			}
			c := ScalerCheck{Listeners: []StopListener{{ID: l.ID, Name: l.Name, Repos: []string{w.Repo}, Labels: append(slices.Clone(l.Labels), scaler.StopHoldLabel)}}}
			if (serves || org && !known) && c.HoldsStop(w.Repo, id, name, labels) {
				w.Given = id != 0 || name != ""
				return w, nil
			}
		}
	}
	return HeldWork{}, rows.Err()
}

// holdForStop ties the stop to the hold it is sent under, in the transaction
// that writes the stop. Without a hold of this machine that is still wanted, was
// asked for in the last HoldSendFor and knows what every runner was there for,
// there is no stop, and never a second one. Nor with work since (heldWork).
func (c ScalerCheck) holdForStop(ctx context.Context, tx *sql.Tx, machine string, action int64, now time.Time) error {
	var h ScalerHold
	var roster string
	var since int64
	err := tx.QueryRowContext(ctx, `UPDATE scaler_holds SET action_id = ?1 WHERE id = ?2 AND machine_id = ?3 AND phase = 'hold' AND since BETWEEN ?4 AND ?5 AND action_id = 0 RETURNING roster, since`,
		action, c.Hold, machine, Unix(now.Add(-HoldSendFor)), Unix(now)).Scan(&roster, &since)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNoHold
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(roster), &h.Roster); err != nil {
		return err
	}
	for _, l := range h.Roster {
		if l.CantHold() != "" {
			return ErrNoHold
		}
	}
	h.Since = Time(since)
	work, err := heldWork(ctx, tx, h, c.Listeners)
	if err == nil && work.Repo != "" {
		err = ErrScalerWork
	}
	return err
}
