package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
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
	RequestID     string `json:"request_id"`
	MachineID     string `json:"machine_id"`
	AzureID       string `json:"azure_id"`
	State         string `json:"state"`
	SentAt        int64  `json:"sent_at"`
	Operation     string `json:"-"`
	Power         string `json:"power,omitempty"` // fresh observation when recording a result
	PowerSince    int64  `json:"power_since,omitempty"`
	ReadError     string `json:"-"` // fixed code from the fresh VM read only
	Error         string `json:"-"` // fixed code of the refusal or failure, as saved with State
	previousPower string // compare with the reading before the Azure call, even within one second
}

func (r StartRequest) Format(f fmt.State, _ rune) {
	fmt.Fprintf(f, "start %s (%s)", r.RequestID, r.State)
}

// Neither a runner sighting nor administrative closure resolves VM power.
const pendingStartPower = `action='start' AND start_request<>'' AND ended_at=0 AND (confirmed_at=0 OR start_power NOT IN ('','running'))`

const pendingStarts = `SELECT start_request,machine_id,azure_id,start_state,sent_at,start_operation,start_power,start_power_since,error
 FROM scaler_actions WHERE action='start' AND kind='auto' AND start_request<>'' AND ended_at=0 AND confirmed_at=0`

func (s *Store) PendingStart(ctx context.Context, id string) (r StartRequest, err error) {
	err = s.DB.QueryRowContext(ctx, pendingStarts+" AND start_request=?", id).Scan(&r.RequestID, &r.MachineID, &r.AzureID, &r.State, &r.SentAt, &r.Operation, &r.Power, &r.PowerSince, &r.Error)
	r.previousPower = r.Power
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
		if err := rows.Scan(&r.RequestID, &r.MachineID, &r.AzureID, &r.State, &r.SentAt, &r.Operation, &r.Power, &r.PowerSince, &r.Error); err != nil {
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
	write, err := s.beginCheckpoint(ctx)
	if err != nil {
		return err
	}
	defer write.close()
	tx := write.tx
	if manual && (state != StartFailed || r.Power != "deallocated" || r.State == StartSending || now.Sub(Time(r.SentAt)) < StartWarning) {
		return errors.New("start is not eligible for manual resolution")
	}
	var id int64
	// The sender alone can supply the original operation reference.
	expected := r.Operation
	if r.State == StartSending {
		expected = ""
	}
	// A poll of the operation alone says nothing about VM power. Keep
	// the last observation for display and accounting, but only r.Power
	// can supply fresh VM evidence for the decisions below.
	lastPower := r.Power
	var readError *string
	if lastPower == "" {
		lastPower = r.previousPower
	} else {
		readError = &r.ReadError
	}
	err = tx.QueryRowContext(ctx, `UPDATE scaler_actions SET start_state=?,start_operation=?,start_op_end=COALESCE(NULLIF(?,0),start_op_end),error=?,
 start_power_since=CASE WHEN start_power=? THEN start_power_since ELSE ? END, start_power=?, start_read_error=?,
 stage=CASE WHEN ?='starting' THEN 'starting' ELSE stage END,
 start_released=start_released OR (? AND sent_at<=?)
 WHERE action='start' AND kind='auto' AND start_request<>'' AND start_request=? AND start_state=? AND start_operation=?
 AND start_power=? AND start_power_since=?
 AND ended_at=0 AND confirmed_at=0 RETURNING id`, state, r.Operation, operationTime(over), code,
		lastPower, Unix(now), lastPower, readError, r.Power,
		state == StartUnknown || state == StartRunning || state == StartFailed && r.Power != "deallocated" && r.Power != "running",
		Unix(now.Add(-scaler.StartTimeout)), r.RequestID, r.State, expected, r.previousPower, r.PowerSince).Scan(&id)
	if err != nil {
		return err
	}
	switch state {
	case StartUnsent:
		if r.State != StartSending {
			return errors.New("only the sender can cancel a start")
		}
		// Expiry is a skipped check. Sign-in and connection failures are
		// failed attempts without a dispatch. Neither changes VM power.
		err = oneRow(tx.ExecContext(ctx, `UPDATE scaler_actions SET ended_at=?,ended='dropped',
 skipped_tries=?,unsent_tries=? WHERE id=?`, Unix(now), code == "check_expired", code != "check_expired", id))
	case StartFailed, StartUnknown, StartRunning, StartSucceeded:
		// An operation and its effect are independent. Keep a failed
		// request open until a VM reading establishes what to account for.
		switch {
		case state == StartSucceeded || r.Power == "running":
			_, err = scalerPowerTx(ctx, tx, id, true, now)
		case state == StartFailed && r.Power == "deallocated":
			err = oneRow(tx.ExecContext(ctx, `UPDATE scaler_actions SET ended_at=?,ended='failed',off_at=? WHERE id=?`, Unix(now), Unix(now), id))
		}
	default:
		return errors.New("unknown start state")
	}
	if err != nil {
		return err
	}
	if manual {
		var machine, vm string
		if err := tx.QueryRowContext(ctx, "SELECT machine_id,azure_id FROM scaler_actions WHERE id=?", id).Scan(&machine, &vm); err != nil {
			return err
		}
		if r.Operation == "" {
			if err := write.voidHistory(ctx, ActorCLI, machine, vm, now); err != nil {
				return err
			}
		}
		if err := auditMCPAccess(ctx, tx, now, ActorCLI, "scaler_start_failed", map[string]any{"request_id": r.RequestID, "action_id": id, "machine_id": machine, "owner_uid": os.Geteuid(), "reason": "owner_confirmed_failed", "operation_recorded": r.Operation != ""}); err != nil {
			return err
		}
		if err := write.commit(ctx); err != nil {
			return ErrUncertain
		}
		return nil
	}
	return write.commit(ctx)
}

// ObserveStartPower follows a confirmed start while waiting for a listener.
// A different reason for unknown power does not restart the warning.
func (s *Store) ObserveStartPower(ctx context.Context, id int64, power, code string, now time.Time) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE scaler_actions SET start_power=?1, start_read_error=?2,
 start_power_since=CASE WHEN start_power=?1 THEN start_power_since ELSE ?3 END
 WHERE id=?4 AND action='start' AND start_request<>'' AND confirmed_at<>0 AND ended_at=0`, power, code, Unix(now), id)
	return err
}

func operationTime(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return Unix(t)
}
