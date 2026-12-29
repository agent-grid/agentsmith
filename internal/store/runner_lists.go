package store

import (
	"context"
	"database/sql"
	"time"
)

// RunnerList says how far a machine's stored runners can be trusted.
type RunnerList struct {
	// AsOf is when the server received the list the runners are from. Nil when
	// it has none, when the list was empty and is not current (only the agent's
	// sent_at is kept then, and its clock can be off), and when it is ahead of
	// the clock, stored before that was set back.
	AsOf *time.Time
	// Current: the machine is current (MachineRow.Current) and its last
	// heartbeat brought this list. One whose scan failed brings none.
	Current bool
}

// RunnerLists returns it for every machine that is not revoked. Read it before
// the runners: a list that comes in between then has too old a time, never too
// new a one.
func (s *Store) RunnerLists(ctx context.Context, now time.Time) (map[string]RunnerList, error) {
	// Every list applied writes its receipt time to each of its runners and
	// deletes the others.
	rows, err := s.DB.QueryContext(ctx, `SELECT m.id, m.runner_snapshot_current = 1 AND `+CurrentSQL+`,
		CASE WHEN m.runner_snapshot_current = 1 THEN m.last_seen_at
		  ELSE (SELECT MAX(r.last_seen_at) FROM runners r WHERE r.machine_id = m.id) END
		FROM machines m WHERE m.revoked_at IS NULL`, now.Add(-OnlineAfter).Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]RunnerList{}
	for rows.Next() {
		var id string
		var current sql.NullBool // NULL without a heartbeat
		var at sql.NullInt64
		if err := rows.Scan(&id, &current, &at); err != nil {
			return nil, err
		}
		l := RunnerList{Current: current.Bool}
		if at.Valid && at.Int64 <= now.Add(ClockSlack).Unix() {
			l.AsOf = NullTime(at)
		}
		out[id] = l
	}
	return out, rows.Err()
}
