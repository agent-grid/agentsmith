package store

import (
	"context"
	"strings"
	"time"
)

// busyMargin is how far GitHub's word on a job and an agent's on its runner may
// lie apart: GitHub may show a start later, and a worker ends a little after its job.
const busyMargin = time.Minute

// busyWithoutJob counts the runners that contradict GitHub's lists as of at
// (SPEC.md §3.1 "Busy without a job"): busy since busyMargin before at or longer
// by a report that is still current, with no job that is in progress on them or
// ended less than busyMargin before at. A current report from just before at
// counts too, or each read would drop the count until the next heartbeat.
// The job of a runner whose scope is not a repository can be of one that is not
// watched. A full sync that began busyMargin after the runner became busy had
// the time to find any other, so such a runner counts until lastSync is one.
// A runner with neither name nor id never counts: no job can be told to be its.
func (s *Store) busyWithoutJob(ctx context.Context, at, lastSync *time.Time) (n int, err error) {
	watched, err := s.watchedRepos(ctx)
	if err != nil || at == nil || lastSync == nil || len(watched) == 0 {
		return 0, err
	}
	now, before := s.now(), Unix(at.Add(-busyMargin))
	args := []any{before, Unix(now.Add(-OnlineAfter)), Unix(now.Add(ClockSlack)), Unix(lastSync.Add(-busyMargin))}
	for _, r := range watched {
		args = append(args, r)
	}
	err = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM runners r
		WHERE r.busy = 1 AND r.listener = 1 AND r.busy_since <= ? AND r.last_seen_at BETWEEN ? AND ?
		AND (r.name <> '' OR r.github_runner_id IS NOT NULL)
		AND CASE WHEN NOT `+runnerScopeKnown("r")+` THEN r.busy_since >= ?
			ELSE LOWER(r.scope) IN (`+strings.TrimSuffix(strings.Repeat("?,", len(watched)), ",")+`) END
		AND NOT EXISTS (SELECT 1 FROM jobs j WHERE (j.status = 'in_progress' OR j.completed_at > ?) AND `+runnerMatchesJob("r")+`)`,
		append(args, before)...).Scan(&n)
	return n, err
}
