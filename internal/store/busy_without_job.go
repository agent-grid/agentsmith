package store

import (
	"context"
	"strings"
	"time"
)

// busyMargin is how far GitHub's word on a job and an agent's on its runner may
// lie apart: GitHub may show a start later, and a worker ends a little after its job.
const busyMargin = time.Minute

// BusyWithoutJob counts the runners that contradict GitHub's lists as of at
// (SPEC.md §3.1 "Busy without a job"): busy since busyMargin before at or longer
// by a report that is still current, with no job that is in progress on them or
// ended less than busyMargin before at. A current report from just before at
// counts too, or each read would drop the count until the next heartbeat.
// A runner of a repository that is not watched never counts. One whose scope is
// not a repository does, though its job can be of such a repository.
// A runner with neither name nor id never counts: no job can be told to be its.
// Nor does one of a machine that was revoked.
// It is a number for the reader and decides nothing.
func (s *Store) BusyWithoutJob(ctx context.Context, at time.Time) (n int, err error) {
	watched, err := s.watchedRepos(ctx)
	if err != nil || len(watched) == 0 {
		return 0, err
	}
	now, before := s.now(), Unix(at.Add(-busyMargin))
	args := []any{before, Unix(now.Add(-OnlineAfter)), Unix(now.Add(ClockSlack))}
	for _, r := range watched {
		args = append(args, r)
	}
	err = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM runners r JOIN machines m ON m.id = r.machine_id AND m.revoked_at IS NULL
		WHERE r.busy = 1 AND r.listener = 1 AND r.busy_since <= ? AND r.last_seen_at BETWEEN ? AND ?
		AND (r.name <> '' OR r.github_runner_id IS NOT NULL)
		AND (NOT `+runnerScopeKnown("r")+` OR LOWER(r.scope) IN (`+strings.TrimSuffix(strings.Repeat("?,", len(watched)), ",")+`))
		AND NOT EXISTS (SELECT 1 FROM jobs j WHERE (j.status = 'in_progress' OR j.completed_at > ?) AND `+runnerOfJob("r")+`)`,
		append(args, before)...).Scan(&n)
	return n, err
}
