package store

import (
	"context"
	"encoding/json"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// RunnerLabelSnapshot is one runner and the status of its machine as seen
// in the same database read. A retained runner can have known labels and
// unknown live state.
type RunnerLabelSnapshot struct {
	MachineID string
	RootHash  string // with MachineID, the runner's key
	Scope     string
	RunnerID  int64
	Name      string
	// ServiceHint is a Windows service identity's flattened scope (or a
	// legacy runner's, as RunnerRow.ServiceHint), for an org runner its
	// owner; empty otherwise. Alone it establishes no registration: Scope is
	// then the repo it was resolved to, or empty.
	ServiceHint string
	Labels      []string
	// LabelsRead: Labels are GitHub's for this runner, even when empty;
	// otherwise what the agent reports.
	LabelsRead bool
	Managed    bool
	// NoDefaultLabels: it was registered without GitHub's default labels.
	NoDefaultLabels bool
	Host            api.Host // OS and Arch only
	// Listed: as RunnerRow.Listed.
	Listed   bool
	Draining bool // its machine has a drain that holds (drainHoldsSQL)
	Serving  bool
	Current  bool
	Listener bool
	Busy     bool
	Stopped  bool // on purpose (runnerStoppedSQL)
	// MachineCurrent: its machine is current (CurrentSQL), with a drain or
	// not. Serving is MachineCurrent without a drain that holds.
	MachineCurrent bool
	// MachineStopped: its machine has a stop mark that applies
	// (MachineRow.StopMark): it is not current, so never Serving.
	MachineStopped bool
}

// RunnerLabelSnapshots reads every runner of the fleet with GitHub's labels
// for it: by runner id (sameRunnerName), or for one the agent has no id of by
// the name GitHub lists in its repo, unless another fleet runner reported that
// id.
func (s *Store) RunnerLabelSnapshots(ctx context.Context, now time.Time) ([]RunnerLabelSnapshot, error) {
	args := append(windowsEvidenceArgs(now), Unix(now.Add(-OnlineAfter)))
	rows, err := s.DB.QueryContext(ctx, windowsServiceRunners(windowsFleetScope)+`
		SELECT r.machine_id, r.root_hash, COALESCE(w.repo, CASE WHEN `+legacyWindowsServiceHint("r", "m")+` THEN '' ELSE r.scope END), COALESCE(r.github_runner_id, 0), r.name,
		CASE WHEN r.identity_source = 'service' THEN r.service_scope_hint WHEN `+legacyWindowsServiceHint("r", "m")+` THEN r.scope ELSE '' END, COALESCE(g.labels_json, r.labels_json),
		COALESCE(`+CurrentSQL+`, 0), `+drainHoldsSQL+`, m.runner_snapshot_current, r.listener, r.busy, `+runnerStoppedSQL+`,
		`+stoppedSQL+`, `+runnerListed+`,
		g.labels_json IS NOT NULL, r.managed, r.no_default_labels, m.os, m.arch
		FROM runners r JOIN machines m ON m.id = r.machine_id
		LEFT JOIN resolved w ON w.machine_id = r.machine_id AND w.root_hash = r.root_hash
		LEFT JOIN gh_runners g ON g.repo = COALESCE(w.repo, LOWER(r.scope)) AND g.id = COALESCE(r.github_runner_id, w.id,
			(SELECT l.id FROM gh_runners l WHERE l.repo = LOWER(r.scope) AND LOWER(l.name) = LOWER(r.name)
				AND NOT EXISTS (SELECT 1 FROM runners c WHERE c.github_runner_id = l.id AND LOWER(c.scope) = l.repo)))
			AND `+sameRunnerName("g")+`
		WHERE m.revoked_at IS NULL`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunnerLabelSnapshot
	for rows.Next() {
		var runner RunnerLabelSnapshot
		var labels string
		if err := rows.Scan(&runner.MachineID, &runner.RootHash, &runner.Scope, &runner.RunnerID, &runner.Name, &runner.ServiceHint, &labels,
			&runner.MachineCurrent, &runner.Draining, &runner.Current, &runner.Listener, &runner.Busy, &runner.Stopped, &runner.MachineStopped, &runner.Listed,
			&runner.LabelsRead, &runner.Managed, &runner.NoDefaultLabels, &runner.Host.OS, &runner.Host.Arch); err != nil {
			return nil, err
		}
		runner.Serving = runner.MachineCurrent && !runner.Draining
		runner.MachineStopped = !runner.MachineCurrent && runner.MachineStopped
		_ = json.Unmarshal([]byte(labels), &runner.Labels)
		out = append(out, runner)
	}
	return out, rows.Err()
}

// ResolvedWindowsRunners is the Windows service runners whose flattened
// hint the store resolves to a repo (windowsServiceRunners' checks: a fresh
// GitHub row, Windows, a name GitHub lists once, one fleet machine
// reporting it), keyed by machine id and root hash. The one resolver for
// the Runner labels page, job attribution and routing.
func (s *Store) ResolvedWindowsRunners(ctx context.Context, now time.Time) (map[[2]string]string, error) {
	rows, err := s.DB.QueryContext(ctx, windowsServiceRunners(windowsFleetScope)+`
		SELECT machine_id, root_hash, repo FROM resolved`, windowsEvidenceArgs(now)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[[2]string]string{}
	for rows.Next() {
		var machine, root, repo string
		if err := rows.Scan(&machine, &root, &repo); err != nil {
			return nil, err
		}
		out[[2]string{machine, root}] = repo
	}
	return out, rows.Err()
}
