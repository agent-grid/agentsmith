package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/scaler"
)

const (
	StartSending   = "sending"
	StartUnsent    = "never_sent"
	StartUnknown   = "unknown"
	StartRunning   = "in_progress"
	StartFailed    = "failed"
	StartSucceeded = "succeeded"
	StartWarning   = 15 * time.Minute
)

// The request and the claim commit together. A restart never sends it again.
func beginStart(ctx context.Context, tx *sql.Tx, row *api.ScalerAction) error {
	var open bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM scaler_stops WHERE state='possibly_sent'
 AND (machine_id=? OR azure_id=? COLLATE NOCASE))`, row.MachineID, row.AzureID).Scan(&open); err != nil {
		return err
	}
	if open {
		return ErrStopOpen
	}
	id, err := powerRequestID()
	if err != nil {
		return err
	}
	row.RequestID, row.StartState = id, StartSending
	return oneRow(tx.ExecContext(ctx, `UPDATE scaler_actions SET start_request=?,start_state=? WHERE id=? AND start_request=''`, id, StartSending, row.ID))
}

// StartRequest is visible only to the local owner. The operation may contain
// a signature. Never put it in an alert, receipt, error or audit entry.
type StartRequest struct {
	RequestID string `json:"request_id"`
	MachineID string `json:"machine_id"`
	AzureID   string `json:"azure_id"`
	State     string `json:"state"`
	SentAt    int64  `json:"sent_at"`
	Operation string `json:"-"`
}

func (r StartRequest) Format(f fmt.State, _ rune) {
	fmt.Fprintf(f, "start %s (%s)", r.RequestID, r.State)
}

const pendingStarts = `SELECT start_request,machine_id,azure_id,start_state,sent_at,start_operation
 FROM scaler_actions WHERE action='start' AND kind='auto' AND start_request<>'' AND ended_at=0 AND confirmed_at=0`

func (s *Store) PendingStart(ctx context.Context, id string) (r StartRequest, err error) {
	err = s.DB.QueryRowContext(ctx, pendingStarts+" AND start_request=?", id).Scan(&r.RequestID, &r.MachineID, &r.AzureID, &r.State, &r.SentAt, &r.Operation)
	return
}
func openStarts(ctx context.Context, tx *sql.Tx) ([]StartRequest, error) {
	rows, err := tx.QueryContext(ctx, pendingStarts+" ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StartRequest
	for rows.Next() {
		var r StartRequest
		if err := rows.Scan(&r.RequestID, &r.MachineID, &r.AzureID, &r.State, &r.SentAt, &r.Operation); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RecordStart saves the immediate reply, a later observation or an owner's
// verified resolution. Compare the evidence again under the write lock.
// Terminal results and the action they settle cannot be committed apart.
func (s *Store) RecordStart(ctx context.Context, r StartRequest, state, code string, now, over time.Time, manual bool) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if manual && (state != StartFailed || r.State == StartSending || now.Sub(Time(r.SentAt)) < StartWarning) {
		return errors.New("start is not eligible for manual resolution")
	}
	var id int64
	// The sender alone can supply the original operation reference.
	expected := r.Operation
	if r.State == StartSending {
		expected = ""
	}
	err = tx.QueryRowContext(ctx, `UPDATE scaler_actions SET start_state=?,start_operation=?,start_op_end=?,error=?,
 start_released=start_released OR (? AND sent_at<=?)
 WHERE action='start' AND kind='auto' AND start_request<>'' AND start_request=? AND start_state=? AND start_operation=?
 AND ended_at=0 AND confirmed_at=0 RETURNING id`, state, r.Operation, operationTime(over), code,
		state == StartUnknown || state == StartRunning, Unix(now.Add(-scaler.StartTimeout)), r.RequestID, r.State, expected).Scan(&id)
	if err != nil {
		return err
	}
	switch state {
	case StartUnsent:
		if r.State != StartSending {
			return errors.New("only the sender can cancel a start")
		}
		err = oneRow(tx.ExecContext(ctx, `UPDATE scaler_actions SET ended_at=?,ended='dropped',off_at=? WHERE id=?`, Unix(now), Unix(now), id))
	case StartFailed:
		err = oneRow(tx.ExecContext(ctx, `UPDATE scaler_actions SET ended_at=?,ended='failed',off_at=? WHERE id=?`, Unix(now), Unix(now), id))
	case StartSucceeded:
		_, err = scalerPowerTx(ctx, tx, id, true, now)
	case StartUnknown, StartRunning:
	default:
		return errors.New("unknown start state")
	}
	if err != nil {
		return err
	}
	if manual {
		if err := auditMCPAccess(ctx, tx, now, ActorCLI, "scaler_start_failed", map[string]any{"request_id": r.RequestID, "action_id": id}); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func operationTime(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return Unix(t)
}
