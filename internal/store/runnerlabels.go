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
	RunnerID  int64
	Name      string
	// ServiceHint is a Windows service identity's flattened scope, for an
	// org runner its owner; empty otherwise.
	ServiceHint string
	Labels      []string
	Draining    bool
	Serving     bool
	Current     bool
	Listener    bool
	Busy        bool
}

func (s *Store) RunnerLabelSnapshots(ctx context.Context, now time.Time) ([]RunnerLabelSnapshot, error) {
	args := append(windowsEvidenceArgs(now), Unix(now.Add(-OnlineAfter)))
	rows, err := s.DB.QueryContext(ctx, windowsServiceRunners(windowsFleetScope)+`
		SELECT r.machine_id, COALESCE(w.repo, r.scope), COALESCE(r.github_runner_id, 0), r.name,
		CASE r.identity_source WHEN 'service' THEN r.service_scope_hint ELSE '' END, COALESCE(g.labels_json, r.labels_json),
		(COALESCE(`+CurrentSQL+`, 0) AND m.drain_desired <> 'drain'), m.drain_desired = 'drain', m.runner_snapshot_current, r.listener, r.busy
		FROM runners r JOIN machines m ON m.id = r.machine_id
		LEFT JOIN resolved w ON w.machine_id = r.machine_id AND w.root_hash = r.root_hash
		LEFT JOIN gh_runners g ON g.repo = COALESCE(w.repo, LOWER(r.scope)) AND g.id = COALESCE(r.github_runner_id, w.id)
		WHERE m.revoked_at IS NULL`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunnerLabelSnapshot
	for rows.Next() {
		var runner RunnerLabelSnapshot
		var labels string
		if err := rows.Scan(&runner.MachineID, &runner.Scope, &runner.RunnerID, &runner.Name, &runner.ServiceHint, &labels,
			&runner.Serving, &runner.Draining, &runner.Current, &runner.Listener, &runner.Busy); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(labels), &runner.Labels)
		out = append(out, runner)
	}
	return out, rows.Err()
}
