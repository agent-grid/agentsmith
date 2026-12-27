package store

import (
	"context"
	"encoding/json"
	"time"
)

// ScalerTrigger is the job rechecked just before the first call, which
// need not be the oldest job in the decision. Keep its requirements even
// after it leaves the queue or another machine takes it.
type ScalerTrigger struct {
	ID     int64    `json:"id"`
	Repo   string   `json:"repo"`
	Labels []string `json:"labels"`
}

// ObserveSkippedTry marks a saved try whose final list expired and that
// was never sent, even after checking again. The scaler keeps its own try
// counter for recovery. A lost observation is never proof of a skipped call.
func (s *Store) ObserveSkippedTry(ctx context.Context, id int64, tries int) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE scaler_actions SET skipped_tries=skipped_tries+1 WHERE id=? AND tries=?`, id, tries)
	return err
}

// ObserveUnsent distinguishes a failed attempt before dispatch from a
// skipped check. It counts as an attempt, but cannot establish the send.
func (s *Store) ObserveUnsent(ctx context.Context, id int64, tries int) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE scaler_actions SET unsent_tries=unsent_tries+1 WHERE id=? AND tries=?`, id, tries)
	return err
}

// ObserveCall is deliberately after the cloud call. Writing the action alone
// does not establish that a call followed: the final list can have aged out.
func (s *Store) ObserveCall(ctx context.Context, id int64, at time.Time, size string, trigger ScalerTrigger) error {
	var job any
	if trigger.ID != 0 {
		raw, err := json.Marshal(trigger)
		if err != nil {
			return err
		}
		job = string(raw)
	}
	// Only known skips and failures before dispatch can precede the first
	// call. A retry cannot replace it or discard an earlier observation.
	_, err := s.DB.ExecContext(ctx, `UPDATE scaler_actions SET called_at=?1, vm_size=?2, trigger_json=?3
		WHERE id=?4 AND kind='auto' AND refused='' AND timing_reset=0 AND called_at IS NULL
		AND tries=skipped_tries+unsent_tries+1 AND sent_at>0 AND tried_at>=sent_at AND tried_at<=?1`,
		Unix(at), size, job, id)
	return err
}

// ObserveRunning records a direct Azure observation. confirmed_at alone is
// ambiguous: a runner or work can also have confirmed a start.
func (s *Store) ObserveRunning(ctx context.Context, id int64, at time.Time) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE scaler_actions AS a SET running_at=?1 WHERE a.id=?2
		AND ?1>=a.called_at AND (running_at IS NULL OR running_at>?1) AND `+sameStart, Unix(at), id)
	return err
}

type WaitingStart struct {
	ID      int64
	Machine string
	After   time.Time
	Off     time.Time
	Boot    time.Time
	Seen    time.Time
	Trigger ScalerTrigger
}

// Only the most recent real call can still gain runner observations. An
// agent reporting work can close the action before a matching runner is
// listed. Another power cycle must not supply the missing endpoint.
const sameStart = `a.action='start' AND a.kind='auto' AND a.refused='' AND a.timing_reset=0
	AND a.ended IN ('','on','done','failed') AND a.off_at=0 AND a.called_at IS NOT NULL AND a.tried_at>=a.sent_at
	AND NOT EXISTS (SELECT 1 FROM scaler_actions n WHERE n.machine_id=a.machine_id AND n.id>a.id
		AND n.kind='auto' AND n.stage<>'' AND n.tries>n.skipped_tries+n.unsent_tries)
	AND NOT EXISTS (SELECT 1 FROM machine_power p WHERE p.machine_id=a.machine_id AND p.at>a.called_at AND p.kind='off')
	AND NOT EXISTS (SELECT 1 FROM machine_power p WHERE p.machine_id=a.machine_id AND p.at>=a.called_at AND p.kind='boot' LIMIT 1 OFFSET 1)`

const waitingStart = sameStart + ` AND a.trigger_json IS NOT NULL AND (a.ended<>'failed' OR a.running_at IS NOT NULL)`
const afterSend = `MAX(a.called_at,a.tried_at)`

// A recently matched start can still gain an earlier observation when
// two fresh lists finish publishing out of order.
func (s *Store) WaitingStarts(ctx context.Context, since time.Time) ([]WaitingStart, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT a.id, a.machine_id, `+afterSend+`, a.trigger_json,
		(SELECT MAX(at) FROM machine_power WHERE machine_id=a.machine_id AND kind='off' AND at<=a.called_at),
		(SELECT MAX(at) FROM machine_power WHERE machine_id=a.machine_id AND kind='boot' AND at>=a.called_at),
		(SELECT last_seen_at FROM machines WHERE id=a.machine_id)
		FROM scaler_actions a WHERE (a.matching_at IS NULL OR a.matching_at>?) AND `+waitingStart, Unix(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var starts []WaitingStart
	for rows.Next() {
		var x WaitingStart
		var after int64
		var off, boot, seen *int64
		var job string
		if err := rows.Scan(&x.ID, &x.Machine, &after, &job, &off, &boot, &seen); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(job), &x.Trigger); err != nil {
			return nil, err
		}
		x.After = Time(after)
		if off != nil {
			x.Off = Time(*off)
		}
		if boot != nil {
			x.Boot = Time(*boot)
		}
		if seen != nil {
			x.Seen = Time(*seen)
		}
		starts = append(starts, x)
	}
	return starts, rows.Err()
}

// Recheck after reading the lists: a retry, a stop or another observation
// can have arrived meanwhile.
func (s *Store) ObserveRunners(ctx context.Context, id int64, ready, matching time.Time) error {
	var match any
	if !matching.IsZero() {
		match = Unix(matching)
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE scaler_actions AS a SET
		ready_at=MIN(COALESCE(ready_at,?1),?1),
		matching_at=CASE WHEN matching_at IS NULL OR matching_at>?2 THEN ?2 ELSE matching_at END
		WHERE id=?3 AND (ready_at IS NULL OR ready_at>?1 OR (?2 IS NOT NULL AND (matching_at IS NULL OR matching_at>?2)))
		AND ?1>`+afterSend+` AND `+waitingStart+`
		AND NOT EXISTS (SELECT 1 FROM machine_power p WHERE p.machine_id=a.machine_id AND p.kind='boot'
			AND p.at>MIN(?1,COALESCE(a.ready_at,?1)))`, Unix(ready), match, id)
	return err
}
