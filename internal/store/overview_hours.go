package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// OverviewRetention includes both the raw week and the older hourly history.
const OverviewRetention = 90 * 24 * time.Hour

// wholeHours excludes both cut edges. An hourly peak cannot be split
// into smaller buckets or assigned to just part of the measured hour.
func wholeHours(from, to time.Time) (int64, int64) {
	first := from.Truncate(time.Hour)
	if first.Before(from) {
		first = first.Add(time.Hour)
	}
	return Unix(first), Unix(to.Truncate(time.Hour))
}

// OverviewHours reads the archive and the expired readings still awaiting
// cleanup in one snapshot. A janitor batch moves rows atomically, so each
// reading contributes once even if cleanup is running during the request.
func (s *Store) OverviewHours(ctx context.Context, from, to, now time.Time, repos ...string) ([]RunnerHour, []QueueSample, error) {
	floor := Unix(now.Add(-OverviewRetention).Truncate(time.Hour))
	start, end := wholeHours(from, to)
	start = max(start, floor)
	stop := min(end, Unix(now.Add(-SampleRetention)))
	if start >= stop {
		return nil, nil, nil
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	hours, err := runnerHours(ctx, tx, start, end)
	if err != nil {
		return nil, nil, err
	}
	hours, err = pendingRunnerHours(ctx, tx, hours, floor, start, stop)
	if err != nil {
		return nil, nil, err
	}
	peaks, err := queueHours(ctx, tx, start, end, repos...)
	if err != nil {
		return nil, nil, err
	}
	// An expired queue reading is a peak in its own hour only. Never
	// carry its polling span into another hour or the retained window.
	pending, err := queueSamples(ctx, tx, Time(start), Time(stop-1), repos...)
	if err != nil {
		return nil, nil, err
	}
	return hours, append(peaks, pending...), nil
}

// Archive only on expiry. Until then a heartbeat can arrive out of order
// and a queue read can replace an earlier read in the same second.
func (s *Store) archiveOverview(ctx context.Context, now time.Time, out *JanitorResult) error {
	floor := Unix(now.Add(-OverviewRetention).Truncate(time.Hour))
	cutoff := Unix(now.Add(-SampleRetention))
	for _, q := range []string{
		`DELETE FROM runner_hours WHERE hour < ?`,
		`DELETE FROM runner_hour_cursors WHERE t < ?`,
		`DELETE FROM queue_hours WHERE hour < ?`,
	} {
		if _, err := s.DB.ExecContext(ctx, q, floor); err != nil {
			return err
		}
	}

	// Both tables can seek to the next reading by primary key. Release
	// the write lock between machines and between batches after downtime.
	ids, err := s.machineIDs(ctx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		err := s.expireReadings(ctx, floor, cutoff, &out.Samples,
			`SELECT t FROM samples WHERE machine_id = ? ORDER BY t LIMIT 1`,
			`DELETE FROM samples WHERE t >= ? AND t < ? AND machine_id = ?`,
			func(tx *sql.Tx, from, to int64) error {
				return archiveRunnerHours(ctx, tx, id, from, to)
			}, id)
		if err != nil {
			return err
		}
	}
	return s.expireReadings(ctx, floor, cutoff, &out.QueueSamples,
		`SELECT t FROM queue_samples ORDER BY t LIMIT 1`,
		`DELETE FROM queue_samples WHERE t >= ? AND t < ?`,
		func(tx *sql.Tx, from, to int64) error {
			return archiveQueueHour(ctx, tx, from, to)
		})
}

// The first read only picks a batch boundary. Re-read all expiring
// values under the same write lock as their deletion. A retry sees
// neither half an update nor a source that was already counted.
func (s *Store) expireReadings(ctx context.Context, floor, cutoff int64, count *int64,
	first, drop string, fold func(*sql.Tx, int64, int64) error, args ...any) error {
	for {
		var t int64
		err := s.DB.QueryRowContext(ctx, first, args...).Scan(&t)
		if errors.Is(err, sql.ErrNoRows) || err == nil && t >= cutoff {
			return nil
		}
		if err != nil {
			return err
		}
		from := Unix(Time(t).Truncate(time.Hour))
		to := min(cutoff, from+3600)
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if from >= floor {
			if err := fold(tx, from, to); err != nil {
				tx.Rollback()
				return err
			}
		}
		res, err := tx.ExecContext(ctx, drop, append([]any{from, to}, args...)...)
		if err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		*count += n
		if to == cutoff {
			return nil
		}
	}
}
