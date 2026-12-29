package store

import (
	"context"
	"encoding/json"
	"time"
)

// RunnerJobLabels is one label set jobs of Repo asked for that ran on a
// machine's runner.
type RunnerJobLabels struct {
	MachineID  string
	RunnerID   int64 // 0 when GitHub gave none
	RunnerName string
	Repo       string
	Labels     []string
}

// RunnerJobLabels returns the distinct label sets of the jobs attributed to
// machines and started since, per runner and repo: proof that the runner
// carried those labels (SPEC.md §3.5 "Unknown labels"). It reads only these
// machines' jobs of the window, by jobs_by_machine. Re-run copies never ran.
func (s *Store) RunnerJobLabels(ctx context.Context, machines []string, since time.Time) ([]RunnerJobLabels, error) {
	if len(machines) == 0 {
		return nil, nil
	}
	ids, err := json.Marshal(machines)
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT DISTINCT j.machine_id, COALESCE(j.runner_id, 0), j.runner_name, j.repo, j.labels_json
		FROM json_each(?) m CROSS JOIN jobs j INDEXED BY jobs_by_machine ON j.machine_id = m.value
		WHERE j.started_at >= ? AND j.labels_json NOT IN ('[]', 'null') AND `+countedJob("j."), string(ids), Unix(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunnerJobLabels
	for rows.Next() {
		var r RunnerJobLabels
		var labels string
		if err := rows.Scan(&r.MachineID, &r.RunnerID, &r.RunnerName, &r.Repo, &labels); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(labels), &r.Labels)
		out = append(out, r)
	}
	return out, rows.Err()
}
