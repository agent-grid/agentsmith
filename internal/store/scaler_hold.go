package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/agent-grid/agentsmith/internal/scaler"
)

// The holds asked for before a stop (SPEC.md §3.10). The owner of a machine
// puts them on and takes them off; here is what was asked for.

// ScalerHold.Phase.
const (
	HoldWanted  = "hold"
	HoldRelease = "release"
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
	Nonce     string // a restored database counts its ids again, GitHub keeps old labels
	MachineID string
	Phase     string
	Roster    []scaler.Listener
	Since     time.Time
	ActionID  int64 // the stop sent under it, 0 before
	ReleaseAt time.Time
	Reason    string
}

// Label is what the machine's runners carry while they are held.
func (h ScalerHold) Label() string {
	return scaler.HoldLabel + strconv.FormatInt(h.ID, 10) + "-" + h.Nonce
}

// AskHold writes down that the machine's runners are to be held, and which.
func (s *Store) AskHold(ctx context.Context, machine string, roster []scaler.Listener, now time.Time) (h ScalerHold, err error) {
	if len(roster) == 0 {
		return h, errors.New("a hold without runners")
	}
	raw, err := json.Marshal(roster)
	if err != nil {
		return h, err
	}
	nonce := make([]byte, 4)
	if _, err := rand.Read(nonce); err != nil {
		return h, err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return h, err
	}
	defer func() { _ = tx.Rollback() }()
	var open int
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM scaler_holds WHERE machine_id = ?1 AND phase <> 'closed') +
		(SELECT COUNT(*) FROM scaler_actions WHERE machine_id = ?1 AND kind = 'auto' AND ended_at = 0)`, machine).Scan(&open); err != nil {
		return h, err
	}
	if open > 0 {
		return h, ErrHoldOpen
	}
	h = ScalerHold{Nonce: hex.EncodeToString(nonce), MachineID: machine, Phase: HoldWanted, Roster: roster, Since: Time(Unix(now))}
	res, err := tx.ExecContext(ctx, `INSERT INTO scaler_holds (nonce, machine_id, phase, roster, since) VALUES (?, ?, ?, ?, ?)`, h.Nonce, machine, h.Phase, raw, Unix(now))
	if err != nil {
		return h, err
	}
	if h.ID, err = res.LastInsertId(); err != nil {
		return h, err
	}
	return h, tx.Commit()
}

// ScalerHolds are those not closed, oldest first.
func (s *Store) ScalerHolds(ctx context.Context) ([]ScalerHold, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, nonce, machine_id, phase, roster, since, action_id, release_at, reason FROM scaler_holds WHERE phase <> 'closed' ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ScalerHold{}
	for rows.Next() {
		var h ScalerHold
		var roster string
		var since, release int64
		if err := rows.Scan(&h.ID, &h.Nonce, &h.MachineID, &h.Phase, &roster, &since, &h.ActionID, &release, &h.Reason); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(roster), &h.Roster); err != nil {
			return nil, err
		}
		h.Since = Time(since)
		if release != 0 {
			h.ReleaseAt = Time(release)
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// ReleaseHold asks for the runners back. Never while a stop sent under the hold
// is not over: it may still turn the machine off. The first reason stays.
func (s *Store) ReleaseHold(ctx context.Context, id int64, now time.Time, reason string) error {
	res, err := s.DB.ExecContext(ctx, `UPDATE scaler_holds SET phase = 'release', release_at = ?, reason = ? WHERE id = ? AND phase = 'hold'
		AND NOT EXISTS (SELECT 1 FROM scaler_actions a WHERE a.id = scaler_holds.action_id AND a.ended_at = 0)`, Unix(now), reason, id)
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

// CloseHold: every runner has its own labels back.
func (s *Store) CloseHold(ctx context.Context, id int64, now time.Time) error {
	return oneRow(s.DB.ExecContext(ctx, `UPDATE scaler_holds SET phase = 'closed', closed_at = ? WHERE id = ? AND phase = 'release'`, Unix(now), id))
}

// holdForStop ties the stop to the hold it is sent under, in the transaction
// that writes the stop. Without a hold of this machine that is still wanted and
// was asked for in the last HoldSendFor, there is no stop.
func holdForStop(ctx context.Context, tx *sql.Tx, hold int64, machine string, action int64, now time.Time) error {
	res, err := tx.ExecContext(ctx, `UPDATE scaler_holds SET action_id = ?1 WHERE id = ?2 AND machine_id = ?3 AND phase = 'hold' AND since BETWEEN ?4 AND ?5 AND action_id IN (0, ?1)`,
		action, hold, machine, Unix(now.Add(-HoldSendFor)), Unix(now))
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		err = ErrNoHold
	}
	return err
}
