package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// RunnerHour counts eligible seconds for one observed pair of runner counts.
type RunnerHour struct {
	Hour         time.Time
	MachineID    string
	Online, Busy int
	Seconds      int64
}

// archiveRunnerHours folds [from, to) before the caller deletes those samples.
// A span belongs to the hour of its sample, even across a cleanup boundary.
func archiveRunnerHours(ctx context.Context, tx *sql.Tx, machine string, from, to int64) error {
	var cursor time.Time
	var last int64
	err := tx.QueryRowContext(ctx, `SELECT t FROM runner_hour_cursors WHERE machine_id = ?`, machine).Scan(&last)
	if err == nil {
		cursor = Time(last)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	intervals, err := drainIntervals(ctx, tx, Time(from-30), Time(to), machine)
	if err != nil {
		return err
	}
	drains := NewDrains(intervals, Time(to))
	rows, err := tx.QueryContext(ctx, `SELECT t, runners_online, runners_busy FROM samples
		WHERE machine_id = ? AND t >= ? AND t < ?
		AND runners_online IS NOT NULL AND runners_busy IS NOT NULL ORDER BY t`, machine, from, to)
	if err != nil {
		return err
	}
	defer rows.Close()
	type bucket struct {
		hour         int64
		online, busy int
	}
	totals := make(map[bucket]int64)
	previous := cursor
	for rows.Next() {
		var t int64
		var online, busy int
		if err := rows.Scan(&t, &online, &busy); err != nil {
			return err
		}
		current := Time(t)
		if !current.After(previous) {
			continue
		}
		seconds := int64(drains.Eligible(machine, current, SampleSeconds(previous, current)))
		previous = current // A fully drained sample still starts the next span.
		if seconds > 0 {
			totals[bucket{t / 3600 * 3600, online, busy}] += seconds
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if previous.Equal(cursor) {
		return nil
	}
	for b, seconds := range totals {
		if _, err := tx.ExecContext(ctx, `INSERT INTO runner_hours (hour, machine_id, online, busy, seconds)
			VALUES (?, ?, ?, ?, ?) ON CONFLICT (hour, machine_id, online, busy)
			DO UPDATE SET seconds = seconds + excluded.seconds`, b.hour, machine, b.online, b.busy, seconds); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO runner_hour_cursors (machine_id, t) VALUES (?, ?)
		ON CONFLICT (machine_id) DO UPDATE SET t = excluded.t`, machine, Unix(previous))
	return err
}

// RunnerHours returns the histogram for non-revoked machines in whole UTC
// hours contained in [from, to), ordered by hour, machine and runner counts.
// The hour at the retention cutoff holds just its expired readings.
func (s *Store) RunnerHours(ctx context.Context, from, to time.Time) ([]RunnerHour, error) {
	start, end := wholeHours(from, to)
	rows, err := s.DB.QueryContext(ctx, `SELECT h.hour, h.machine_id, h.online, h.busy, h.seconds
		FROM runner_hours h JOIN machines m ON m.id = h.machine_id
		WHERE h.hour >= ? AND h.hour < ? AND m.revoked_at IS NULL
		ORDER BY h.hour, h.machine_id, h.online, h.busy`, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunnerHour
	for rows.Next() {
		var r RunnerHour
		var hour int64
		if err := rows.Scan(&hour, &r.MachineID, &r.Online, &r.Busy, &r.Seconds); err != nil {
			return nil, err
		}
		r.Hour = Time(hour)
		out = append(out, r)
	}
	return out, rows.Err()
}
