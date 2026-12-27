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
	_, err := s.DB.ExecContext(ctx, `UPDATE scaler_actions SET called_at=?, vm_size=?, trigger_json=?
		WHERE id=? AND kind='auto' AND refused='' AND called_at IS NULL AND tries=skipped_tries+1 AND sent_at>0 AND sent_at<=?`,
		Unix(at), size, job, id, Unix(at))
	return err
}

// ObserveRunning records a direct Azure observation. confirmed_at alone is
// ambiguous: a runner or work can also have confirmed a start.
func (s *Store) ObserveRunning(ctx context.Context, id int64, at time.Time) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE scaler_actions SET running_at=?1 WHERE id=?2 AND action='start'
		AND called_at<=?1 AND confirmed_at=?1 AND running_at IS NULL`, Unix(at), id)
	return err
}

type WaitingStart struct {
	ID      int64
	Machine string
	After   time.Time
	Off     time.Time
	Trigger ScalerTrigger
}

// Only the most recent real call can still gain runner observations. An
// agent reporting work can close the action before a matching runner is
// listed. Another power cycle must not supply the missing endpoint.
const waitingStart = `a.action='start' AND a.kind='auto' AND a.refused='' AND a.trigger_json IS NOT NULL AND a.matching_at IS NULL
	AND a.ended IN ('','on','done') AND a.called_at IS NOT NULL AND a.tried_at>=a.sent_at
	AND NOT EXISTS (SELECT 1 FROM scaler_actions n WHERE n.machine_id=a.machine_id AND n.id>a.id
		AND n.kind='auto' AND n.stage<>'' AND n.tries>n.skipped_tries)
	AND NOT EXISTS (SELECT 1 FROM machine_power p WHERE p.machine_id=a.machine_id AND p.at>a.called_at AND p.kind='off')
	AND NOT EXISTS (SELECT 1 FROM machine_power p WHERE p.machine_id=a.machine_id AND p.at>a.called_at AND p.kind='boot' LIMIT 1 OFFSET 1)`

func (s *Store) WaitingStarts(ctx context.Context) ([]WaitingStart, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT a.id, a.machine_id, MAX(a.called_at,a.tried_at), a.trigger_json,
		(SELECT MAX(at) FROM machine_power WHERE machine_id=a.machine_id AND kind='off' AND at<=a.called_at)
		FROM scaler_actions a WHERE `+waitingStart)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var starts []WaitingStart
	for rows.Next() {
		var x WaitingStart
		var after int64
		var off *int64
		var job string
		if err := rows.Scan(&x.ID, &x.Machine, &after, &job, &off); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(job), &x.Trigger); err != nil {
			return nil, err
		}
		x.After = Time(after)
		if off != nil {
			x.Off = Time(*off)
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
	_, err := s.DB.ExecContext(ctx, `UPDATE scaler_actions AS a SET ready_at=MIN(COALESCE(ready_at,?1),?1), matching_at=?2
		WHERE id=?3 AND ?1>MAX(called_at,tried_at) AND (ready_at IS NULL OR ?2 IS NOT NULL) AND `+waitingStart, Unix(ready), match, id)
	return err
}
