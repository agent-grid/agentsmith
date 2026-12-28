package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Each stop is one request to Azure, never two (SPEC.md §3.10 "One request per
// stop"). A row here is that request. Its id is made before anything is sent,
// and the row stays when the request was never sent, with the reason.

// StopRequest.State.
const (
	// StopPermit: it may be sent once. Nothing was.
	StopPermit = "permit"
	// StopPossiblySent: it may have reached Azure. Only what Azure says ends
	// it: no age, no restart, no switch.
	StopPossiblySent = "possibly_sent"
	// The final ones.
	StopOff       = "off"        // Azure did it, or the machine is off or gone
	StopRefused   = "refused"    // Azure said that it did not do this request
	StopNeverSent = "never_sent" // nothing was sent and nothing will be
)

// StopRequest.EndedBy.
const (
	StopByAzure  = "azure"
	StopBySender = "sender" // a check said no, or no connection was made
	StopByAbort  = "abort"
)

// StopOperationFailed is the reason of a refused request that Azure had
// accepted: its record says failed or canceled. The machine may be partly off.
const StopOperationFailed = "operation_failed"

var (
	// ErrStopOpen: an earlier stop of the machine may still turn it off.
	ErrStopOpen = errors.New("an earlier stop of the machine is not over")
	// ErrNoPermit: the request was aborted, or was sent already.
	ErrNoPermit = errors.New("this stop may not be sent")
)

// StopRequest is one request to stop a machine.
type StopRequest struct {
	ID        string // a GUID, sent along as the client's request id
	MachineID string
	AzureID   string
	HoldID    int64
	ActionID  int64 // its row of scaler_actions, 0 before it was sent
	State     string
	CreatedAt time.Time
	SentAt    time.Time // from when on it may have been sent
	// Operation is Azure's reference to it. It can hold a signature: never log it.
	Operation string
	EndedAt   time.Time // when the outcome was known
	// OperationEndedAt is when Azure says that it was over, zero if it did not.
	OperationEndedAt time.Time
	Reason           string // a code
	EndedBy          string
}

// Format leaves Azure's reference out for every verb.
func (r StopRequest) Format(f fmt.State, _ rune) {
	type plain StopRequest
	if r.Operation != "" {
		r.Operation = "(set)"
	}
	_, _ = fmt.Fprintf(f, "%+v", plain(r))
}

// Open: it may still turn the machine off.
func (r StopRequest) Open() bool { return r.State == StopPossiblySent }

const stopColumns = `id, machine_id, azure_id, hold_id, action_id, state, created_at, sent_at, operation, ended_at, operation_ended_at, reason, ended_by`

func (s *Store) stopRequest(ctx context.Context, where string, arg any) (r StopRequest, err error) {
	var created, sent, ended, operation int64
	err = s.DB.QueryRowContext(ctx, `SELECT `+stopColumns+` FROM scaler_stops WHERE `+where, arg).Scan(&r.ID, &r.MachineID, &r.AzureID, &r.HoldID, &r.ActionID,
		&r.State, &created, &sent, &r.Operation, &ended, &operation, &r.Reason, &r.EndedBy)
	if err != nil {
		return StopRequest{}, err
	}
	r.CreatedAt = Time(created)
	for _, t := range []struct {
		at  int64
		dst *time.Time
	}{{sent, &r.SentAt}, {ended, &r.EndedAt}, {operation, &r.OperationEndedAt}} {
		if t.at != 0 {
			*t.dst = Time(t.at)
		}
	}
	return r, nil
}

// StopRequest is the request with this id: what is known of its outcome.
func (s *Store) StopRequest(ctx context.Context, id string) (StopRequest, error) {
	return s.stopRequest(ctx, `id = ?`, id)
}

// StopOfAction is the request behind a row of scaler_actions. A stop from
// before schema v42 has none (sql.ErrNoRows).
func (s *Store) StopOfAction(ctx context.Context, action int64) (StopRequest, error) {
	return s.stopRequest(ctx, `action_id = ?`, action)
}

func powerRequestID() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	raw[6], raw[8] = raw[6]&0x0f|0x40, raw[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", raw[:4], raw[4:6], raw[6:8], raw[8:10], raw[10:]), nil
}

// PermitStop writes down a request that may be sent once, under this hold. A
// permit of the same machine that was not used is taken back. An open stop of the
// same VM counts under whatever machine id it was sent.
func (s *Store) PermitStop(ctx context.Context, machine, azureID string, hold int64, now time.Time) (r StopRequest, err error) {
	id, err := powerRequestID()
	if err != nil {
		return r, err
	}
	r = StopRequest{ID: id,
		MachineID: machine, AzureID: azureID, HoldID: hold, State: StopPermit, CreatedAt: Time(Unix(now))}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return r, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := checkHandsOff(ctx, tx, machine, &azureID, nil); err != nil {
		return r, err
	}
	var open int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM scaler_stops WHERE state = 'possibly_sent' AND (machine_id = ? OR azure_id <> '' AND azure_id = ? COLLATE NOCASE)`, machine, azureID).Scan(&open); err != nil {
		return r, err
	}
	if open > 0 {
		return r, ErrStopOpen
	}
	if _, err := tx.ExecContext(ctx, neverSentSQL+`machine_id = ?4 AND state = 'permit'`, Unix(now), "replaced", StopBySender, machine); err != nil {
		return r, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO scaler_stops (id, machine_id, azure_id, hold_id, state, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		r.ID, machine, azureID, hold, r.State, Unix(now)); err != nil {
		return r, err
	}
	return r, tx.Commit()
}

// NeverSentRetention is how long a request is kept that was never sent, and
// neverSentSooner by how many seconds that is less than ScalerRetention.
const (
	NeverSentRetention = 7 * 24 * time.Hour
	neverSentSooner    = "7171200" // 83 days
)

const neverSentSQL = `UPDATE scaler_stops SET state = 'never_sent', ended_at = ?1, reason = ?2, ended_by = ?3 WHERE `

// AbortStop takes the permit, so that the request is never sent. won is false
// when it was used first: the request counts as sent then. Exactly one of this
// and SendScalerAction gets the permit.
func (s *Store) AbortStop(ctx context.Context, id string, now time.Time, by, reason string) (won bool, err error) {
	res, err := s.DB.ExecContext(ctx, neverSentSQL+`id = ?4 AND state = 'permit'`, Unix(now), reason, by, id)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 1 {
		return err == nil, err
	}
	r, err := s.StopRequest(ctx, id)
	return r.State == StopNeverSent, err
}

// AbortStopPermits takes back every permit that is left from before a restart:
// who held it is gone, and nothing was sent with it.
func (s *Store) AbortStopPermits(ctx context.Context, now time.Time) error {
	_, err := s.DB.ExecContext(ctx, neverSentSQL+`state = 'permit'`, Unix(now), "restart", StopByAbort)
	return err
}

// useStopPermit uses up the permit in the transaction that says that the stop
// may have been sent.
func useStopPermit(ctx context.Context, tx *sql.Tx, id, machine, azureID string, hold, action int64, now time.Time) error {
	res, err := tx.ExecContext(ctx, `UPDATE scaler_stops SET state = 'possibly_sent', action_id = ?, sent_at = ?
		WHERE id = ? AND machine_id = ? AND azure_id = ? AND hold_id = ? AND state = 'permit'`, action, Unix(now), id, machine, azureID, hold)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.Join(err, ErrNoPermit)
	}
	return nil
}

// SetStopOperation keeps Azure's reference to the accepted request.
func (s *Store) SetStopOperation(ctx context.Context, id, operation string) error {
	return oneRow(s.DB.ExecContext(ctx, `UPDATE scaler_stops SET operation = ? WHERE id = ? AND state = 'possibly_sent'`, operation, id))
}

// SetStopOperationEnd keeps when Azure says that the operation was over.
func (s *Store) SetStopOperationEnd(ctx context.Context, id string, at time.Time) error {
	return oneRow(s.DB.ExecContext(ctx, `UPDATE scaler_stops SET operation_ended_at = ? WHERE id = ? AND state = 'possibly_sent'`, Unix(at), id))
}

// endStop records in the transaction that ends the row of scaler_actions what
// Azure said of its request. Nothing for a stop from before schema v42.
func endStop(ctx context.Context, tx *sql.Tx, action int64, state, reason string, now time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE scaler_stops SET state = ?, reason = ?, ended_at = ?, ended_by = 'azure' WHERE action_id = ? AND state = 'possibly_sent'`,
		state, reason, Unix(now), action)
	return err
}

// RefuseStop ends a stop that Azure refused, or accepted and did not do
// (StopOperationFailed). It needs the request: without one nothing proves it.
func (s *Store) RefuseStop(ctx context.Context, id string, now time.Time, reason string) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var action int64
	if err := tx.QueryRowContext(ctx, `SELECT action_id FROM scaler_stops WHERE id = ? AND state = 'possibly_sent'`, id).Scan(&action); err != nil {
		return err
	}
	if err := endStop(ctx, tx, action, StopRefused, reason, now); err != nil {
		return err
	}
	if err := oneRow(tx.ExecContext(ctx, `UPDATE scaler_actions SET ended_at = ?, ended = 'failed', error = ? WHERE id = ? AND ended_at = 0`, Unix(now), reason, action)); err != nil {
		return err
	}
	return tx.Commit()
}

// CancelUnsentStop is for the one caller that used up the permit and knows that
// nothing went out after it. The row of the action stays as a refusal, so that
// the history has no gap, and the hold can be used again.
func (s *Store) CancelUnsentStop(ctx context.Context, now time.Time, id, reason, detail string) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var action int64
	if err := tx.QueryRowContext(ctx, neverSentSQL+`id = ?4 AND state = 'possibly_sent' AND operation = '' RETURNING action_id`, Unix(now), reason, StopBySender, id).Scan(&action); err != nil {
		return err
	}
	if err := oneRow(tx.ExecContext(ctx, `UPDATE scaler_actions SET stage='', sent_at=0, tried_at=0, tries=0, ended_at=?, refused=?, detail=?
		WHERE id=? AND kind='auto' AND action='stop' AND stage='sent' AND ended_at=0`, Unix(now), reason, detail, action)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE scaler_holds SET action_id = 0 WHERE action_id = ?`, action); err != nil {
		return err
	}
	return tx.Commit()
}
