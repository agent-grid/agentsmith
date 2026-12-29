package store

import (
	"context"
	"time"
)

// WaitingJobEnded is a job that was cancelled before a runner had it.
type WaitingJobEnded struct {
	ID    int64
	Repo  string
	Ended time.Time
}

// CancelledWaiting lists the jobs that were cancelled since then without ever
// having a runner, newest first. Why they were cancelled isn't known from this.
func (s *Store) CancelledWaiting(ctx context.Context, since time.Time) ([]WaitingJobEnded, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, repo, completed_at FROM jobs
		WHERE completed_at >= ? AND conclusion = 'cancelled' AND NOT (`+startedJob("")+`) AND `+notCopied("")+`
		ORDER BY completed_at DESC, id DESC`, since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WaitingJobEnded
	for rows.Next() {
		var j WaitingJobEnded
		var ended int64
		if err := rows.Scan(&j.ID, &j.Repo, &ended); err != nil {
			return nil, err
		}
		j.Ended = Time(ended)
		out = append(out, j)
	}
	return out, rows.Err()
}
