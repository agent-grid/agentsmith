package store

import (
	"context"
	"encoding/json"
	"time"
)

// RunnerLabelSnapshot is one runner and the status of its machine as seen
// in the same database read. A retained runner can have known labels and
// unknown live state.
type RunnerLabelSnapshot struct {
	MachineID string
	Scope     string
	Labels    []string
	Serving   bool
	Current   bool
	Listener  bool
	Busy      bool
}

func (s *Store) RunnerLabelSnapshots(ctx context.Context, now time.Time) ([]RunnerLabelSnapshot, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT r.machine_id, r.scope, COALESCE(g.labels_json, r.labels_json),
		(COALESCE(`+CurrentSQL+`, 0) AND m.drain_desired <> 'drain'), m.runner_snapshot_current, r.listener, r.busy
		FROM runners r JOIN machines m ON m.id = r.machine_id
		LEFT JOIN gh_runners g ON g.repo = LOWER(r.scope) AND g.id = r.github_runner_id
		WHERE m.revoked_at IS NULL`, Unix(now.Add(-OnlineAfter)))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunnerLabelSnapshot
	for rows.Next() {
		var runner RunnerLabelSnapshot
		var labels string
		if err := rows.Scan(&runner.MachineID, &runner.Scope, &labels, &runner.Serving, &runner.Current, &runner.Listener, &runner.Busy); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(labels), &runner.Labels)
		out = append(out, runner)
	}
	return out, rows.Err()
}
