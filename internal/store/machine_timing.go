package store

import (
	"context"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// The first job attributed to this machine and the wait of the job that
// caused the start are independent. Re-read them for the bounded history:
// a later sync can fill in both starts and machine attribution.
var timingJobs = `CASE WHEN a.action='start' AND (a.ended IN ('','on','done') OR (a.ended='failed' AND a.running_at IS NOT NULL AND a.off_at=0)) THEN
	(SELECT MIN(j.started_at) FROM jobs j WHERE j.machine_id=a.machine_id
	AND j.started_at>=a.called_at AND j.started_at<=?3
	AND j.status IN ('in_progress','completed') AND ` + countedJob("j.") + ` AND ` + startedJob("j.") + `
	AND j.started_at < COALESCE((SELECT MIN(COALESCE(n.called_at,n.sent_at)) FROM scaler_actions n
		WHERE n.machine_id=a.machine_id AND n.id>a.id AND n.kind='auto' AND n.stage<>'' AND n.tries>n.skipped_tries+n.unsent_tries),?3+1)
	AND j.started_at < COALESCE((SELECT MIN(p.at) FROM machine_power p
		WHERE p.machine_id=a.machine_id AND p.at>a.called_at AND p.kind='off'),?3+1)
	AND j.started_at < COALESCE((SELECT p.at FROM machine_power p
		WHERE p.machine_id=a.machine_id AND p.at>=a.called_at AND p.kind='boot'
		AND (p.at>a.ready_at OR EXISTS (SELECT 1 FROM machine_power b WHERE b.machine_id=a.machine_id
			AND b.kind='boot' AND b.at>=a.called_at AND b.at<p.at)) ORDER BY p.at LIMIT 1),?3+1))
	END,
	CASE WHEN t.started_at BETWEEN ` + waitsSince("t.") + ` AND ?3 AND ` + startedJob("t.") + `
		THEN t.started_at-` + waitsSince("t.") + `
		WHEN t.conclusion='cancelled' AND NOT ` + startedJob("t.") + ` AND t.completed_at>` + waitsSince("t.") + ` AND t.completed_at<=?3
		THEN t.completed_at-` + waitsSince("t.") + ` END,
	COALESCE(t.conclusion='cancelled' AND NOT ` + startedJob("t.") + `,0)`

var timingTrigger = ` LEFT JOIN jobs t ON t.id=json_extract(a.trigger_json,'$.id') AND t.created_at>0
	AND t.created_at<=a.called_at AND t.status IN ('in_progress','completed') AND ` + countedJob("t.")

// MachineTimings returns all sends in the inclusive Overview window, or
// only the latest twelve with job steps on one machine. An unobserved call
// stays in the counts by first attempt, with no invented send or duration.
func (s *Store) MachineTimings(ctx context.Context, machine string, from, last, now time.Time) ([]api.MachineTiming, error) {
	jobs, join, tail := "NULL,NULL,0", "", ""
	args := []any{Unix(from), Unix(last), Unix(now)}
	if machine != "" {
		jobs, join, tail = timingJobs, timingTrigger, " AND a.machine_id=?4 ORDER BY a.id DESC LIMIT 12"
		args = append(args, machine)
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT a.id,a.action,a.vm_size,a.timing_reset,a.at,a.sent_at,a.called_at,a.tried_at,a.tries-a.skipped_tries,
		a.due_at,CASE WHEN a.action='stop' THEN a.confirmed_at ELSE a.running_at END,
		a.ready_at,a.matching_at,a.ended,`+jobs+`
		FROM scaler_actions a`+join+` WHERE a.kind='auto' AND a.action IN ('start','stop')
		AND a.refused='' AND a.stage<>'' AND a.tries>a.skipped_tries
		AND COALESCE(CASE WHEN a.timing_reset=0 THEN a.called_at END,a.sent_at) BETWEEN ?1 AND MIN(?2,?3)`+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.MachineTiming
	for rows.Next() {
		var r api.MachineTiming
		var at, attempt, tried, due int64
		var sent, azure, ready, matching, first *int64
		var ended string
		var reset bool
		if err := rows.Scan(&r.ID, &r.Action, &r.VMSize, &reset, &at, &attempt, &sent, &tried, &r.Tries, &due, &azure, &ready, &matching, &ended, &first, &r.WaitS, &r.CancelledWaiting); err != nil {
			return nil, err
		}
		r.Source = "scaler"
		if reset {
			r.WaitS, r.CancelledWaiting = nil, false
		}
		stamp := func(v *int64) *time.Time {
			if reset || v == nil || *v <= 0 || *v > Unix(now) {
				return nil
			}
			t := Time(*v)
			return &t
		}
		r.At, r.SentAt, r.DueAt = stamp(&at), stamp(sent), stamp(&due)
		if r.SentAt == nil {
			r.AttemptAt = stamp(&attempt)
		}
		if r.Tries > 1 {
			r.TriedAt = stamp(&tried)
		}
		r.AzureAt, r.ReadyAt, r.MatchingAt, r.FirstJobAt = stamp(azure), stamp(ready), stamp(matching), stamp(first)
		r.Outcome = "unknown"
		end, slow := r.ReadyAt, int64(120)
		if r.Action == "stop" {
			end, slow = r.AzureAt, 60
		}
		if end != nil && r.SentAt != nil && !end.Before(*r.SentAt) {
			d := end.Unix() - r.SentAt.Unix()
			r.DurationS, r.Slow, r.Outcome = &d, d >= slow, "measured"
		} else if ended == "" {
			r.Outcome = "pending"
		}
		// A late endpoint explains a timeout without converting it to a success.
		if ended == "failed" || ended == "gone" || ended == "dropped" || ended == "work" {
			r.Outcome = "failed"
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
