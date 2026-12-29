package store

import (
	"context"
	"time"
)

// WaitingJobEnded is a job that was cancelled before a runner had it.
type WaitingJobEnded struct {
	ID    int64
	Repo  string
	Ended time.Time // its creation when GitHub gives no end
	Again bool      // its run was started again since
}

// CancelledWaiting lists the jobs that were cancelled since then without ever
// having a runner, newest first. Why they were cancelled isn't known from this.
func (s *Store) CancelledWaiting(ctx context.Context, since time.Time) ([]WaitingJobEnded, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, repo, COALESCE(completed_at, created_at) AS ended,
		EXISTS (SELECT 1 FROM runs r WHERE r.id = jobs.run_id AND r.run_attempt > jobs.run_attempt)
		OR EXISTS (SELECT 1 FROM jobs o WHERE o.run_id = jobs.run_id AND o.run_attempt > jobs.run_attempt) FROM jobs
		WHERE (completed_at >= ? OR completed_at IS NULL AND created_at >= ?) AND conclusion = 'cancelled' AND NOT (`+startedJob("")+`) AND `+notCopied("")+`
		ORDER BY ended DESC, id DESC`, since.Unix(), since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WaitingJobEnded
	for rows.Next() {
		var j WaitingJobEnded
		var ended int64
		if err := rows.Scan(&j.ID, &j.Repo, &ended, &j.Again); err != nil {
			return nil, err
		}
		j.Ended = Time(ended)
		out = append(out, j)
	}
	return out, rows.Err()
}
