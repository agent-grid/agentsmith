package store

import (
	"context"
	"database/sql"
	"time"
)

// RecordedFrom is when the kept runner counts and queue reads begin: the
// start of the oldest archived hour, else the oldest reading. Nil without any.
// Times before it have no measurement left, whatever the reason: recording
// had not begun, or the history has aged out.
func (s *Store) RecordedFrom(ctx context.Context) (runners, queue *time.Time, err error) {
	var r, q sql.NullInt64
	err = s.DB.QueryRowContext(ctx, `SELECT
		COALESCE((SELECT MIN(hour) FROM runner_hours),
			(SELECT MIN((SELECT t FROM samples WHERE machine_id = m.id AND runners_online IS NOT NULL
				AND runners_busy IS NOT NULL ORDER BY t LIMIT 1)) FROM machines m)),
		COALESCE((SELECT MIN(hour) FROM queue_hours), (SELECT MIN(t) FROM queue_samples))`).Scan(&r, &q)
	return NullTime(r), NullTime(q), err
}

// JobSpan is the time one fleet job held its runner.
type JobSpan struct{ Start, End time.Time }

// FleetJobSpans returns when the finished fleet jobs ran that overlap
// [from, to). Re-run copies and skipped jobs held no runner. An unfinished
// record has no end to draw, so it is left out.
func (s *Store) FleetJobSpans(ctx context.Context, from, to time.Time) ([]JobSpan, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT started_at, completed_at FROM jobs INDEXED BY jobs_by_created
		WHERE created_at >= ? AND created_at < ? AND started_at < ? AND completed_at > ? AND completed_at > started_at
		AND ran_on = 'fleet' AND status = 'completed' AND `+countedJob("")+` AND `+startedJob(""),
		Unix(from.Add(-maxWait)), Unix(to), Unix(to), Unix(from))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []JobSpan
	for rows.Next() {
		var start, end int64
		if err := rows.Scan(&start, &end); err != nil {
			return nil, err
		}
		out = append(out, JobSpan{Time(start), Time(end)})
	}
	return out, rows.Err()
}
