package store

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

const (
	windowsServiceReportMaxAge   = 5 * time.Minute
	windowsRunnerInventoryMaxAge = 30 * time.Minute

	windowsRepoScope  = `SELECT repo,id FROM gh_runners WHERE repo=?`
	windowsRunScope   = `SELECT DISTINCT repo,runner_id AS id FROM jobs WHERE run_id=? AND machine_id IS NULL AND runner_id IS NOT NULL`
	windowsFleetScope = `SELECT g.repo,g.id FROM runners r
	  JOIN machines m ON m.id=r.machine_id AND m.os='windows'
	  JOIN unique_hints h ON h.hint=lower(CASE r.identity_source WHEN 'service' THEN r.service_scope_hint ELSE r.scope END)
	  JOIN gh_runners g ON g.repo=h.repo AND g.name=r.name
	  WHERE r.github_runner_id IS NULL AND r.managed=0`
	windowsMachineScope  = windowsFleetScope + ` AND r.machine_id=?`
	windowsSnapshotScope = `WITH evidence AS MATERIALIZED (
	  SELECT lower(json_extract(value,'$.hint')) AS hint, lower(json_extract(value,'$.scope')) AS scope,
	    json_extract(value,'$.name') AS name, json_extract(value,'$.id') AS id FROM json_each(?)
	)
	SELECT g.repo,g.id FROM evidence e
	CROSS JOIN unique_hints h ON h.hint=e.hint
	CROSS JOIN gh_runners g ON g.repo=h.repo AND g.name=e.name
	UNION
	SELECT g.repo,g.id FROM evidence e
	CROSS JOIN watched w ON w.repo=e.scope OR substr(w.repo,1,instr(w.repo,'/')-1)=e.scope
	CROSS JOIN gh_runners g ON g.repo=w.repo AND (g.id=e.id OR g.name=e.name)
	WHERE e.scope<>''`
)

// A flattened legacy scope has no provenance. The watch list can determine
// whether it resolves, but cannot turn it into an explicit organization.
func legacyWindowsServiceHint(r, m string) string {
	return `(` + m + `.os='windows' AND ` + r + `.managed=0 AND ` + r + `.identity_source=''
	  AND ` + r + `.github_runner_id IS NULL AND instr(` + r + `.scope,'/')=0 AND instr(` + r + `.scope,'-')>0)`
}

// windowsServiceRunners scopes inventory candidates to the triggering runner
// registrations, then checks all competing reports for those registrations.
func windowsServiceRunners(scope string) string {
	return `WITH watched AS MATERIALIZED (
	  SELECT DISTINCT lower(repos.value) AS repo
	  FROM settings, json_each(settings.value_json) AS repos
	  WHERE settings.key='watched_repos' AND repos.type='text' AND instr(repos.value,'/')>0
	), unique_hints AS MATERIALIZED (
	  SELECT replace(repo,'/','-') AS hint, min(repo) AS repo
	  FROM watched GROUP BY hint HAVING count(*)=1
	), target AS MATERIALIZED (` + scope + `
	), candidates AS MATERIALIZED (
	  SELECT DISTINCT g.repo,g.id,g.name,r.machine_id,r.root_hash
	  FROM target t CROSS JOIN gh_runners g ON g.repo=t.repo AND g.id=t.id
	  CROSS JOIN unique_hints h ON h.repo=g.repo
	  CROSS JOIN runners r ON r.name=g.name
	    AND h.hint=lower(CASE r.identity_source WHEN 'service' THEN r.service_scope_hint ELSE r.scope END)
	  JOIN machines m ON m.id=r.machine_id
	  WHERE m.os='windows' AND m.revoked_at IS NULL AND r.managed=0 AND r.last_seen_at>=?
	    AND r.github_runner_id IS NULL AND r.name<>''
	    AND ((r.identity_source='service' AND r.scope='') OR ` + legacyWindowsServiceHint("r", "m") + `)
	    AND NOT EXISTS (SELECT 1 FROM watched w WHERE substr(w.repo,1,instr(w.repo,'/')-1)=h.hint)
	    AND g.id>0 AND g.seen_at>=?
	    AND (lower(g.os)='windows' OR (lower(g.os) IN ('','unknown') AND EXISTS (
	      SELECT 1 FROM json_each(g.labels_json) WHERE lower(value)='windows'
	    )))
	    AND (SELECT count(*) FROM gh_runners other WHERE other.repo=g.repo AND other.name=g.name)=1
	), unique_runners AS MATERIALIZED (
	  SELECT repo,id FROM candidates GROUP BY repo,id HAVING count(*)=1
	), resolved AS MATERIALIZED (
	  SELECT c.* FROM candidates c JOIN unique_runners u USING(repo,id)
	  WHERE NOT EXISTS (
	    SELECT 1 FROM runners registered JOIN machines host ON host.id=registered.machine_id
	    WHERE host.revoked_at IS NULL AND registered.machine_id<>c.machine_id
	      AND NOT ` + legacyWindowsServiceHint("registered", "host") + `
	      AND (lower(registered.scope)=c.repo OR lower(registered.scope)=substr(c.repo,1,instr(c.repo,'/')-1))
	      AND (registered.github_runner_id=c.id OR registered.name=c.name)
	  ) AND NOT EXISTS (
	    SELECT 1 FROM jobs prior
	    WHERE prior.repo=c.repo AND prior.runner_id=c.id AND prior.runner_name=c.name
	      AND prior.machine_id<>c.machine_id
	  )
	)`
}

func windowsEvidenceArgs(now time.Time, scopeArgs ...any) []any {
	return append(scopeArgs, now.Add(-windowsServiceReportMaxAge).Unix(), now.Add(-windowsRunnerInventoryMaxAge).Unix())
}

const windowsServiceJobUpdate = `
	UPDATE jobs AS j INDEXED BY jobs_by_repo_runner SET machine_id=resolved.machine_id,ran_on='fleet' FROM resolved
	WHERE j.machine_id IS NULL AND j.runner_id IS NOT NULL AND j.repo=resolved.repo
	  AND j.runner_id=resolved.id AND j.runner_name=resolved.name`

// resolveWindowsServiceJobs uses the independently polled GitHub identity.
// The service hint is never stored as a canonical runner scope.
func resolveWindowsServiceJobs(ctx context.Context, db pollRunExecutor, now time.Time, scope string, arg any) error {
	_, err := db.ExecContext(ctx, windowsServiceRunners(scope)+windowsServiceJobUpdate, windowsEvidenceArgs(now, arg)...)
	return err
}

type windowsRunnerEvidence struct {
	Hint  string `json:"hint,omitempty"`
	Scope string `json:"scope,omitempty"`
	Name  string `json:"name,omitempty"`
	ID    int64  `json:"id,omitempty"`
}

func windowsServiceEvidence(r api.RunnerState, windows bool) windowsRunnerEvidence {
	if !windows || r.Managed || r.Name == "" || r.GitHubRunnerID != 0 {
		return windowsRunnerEvidence{}
	}
	if r.IdentitySource == "service" {
		return windowsRunnerEvidence{Hint: r.ServiceScopeHint, Name: r.Name}
	}
	if r.IdentitySource == "" && strings.Contains(r.Scope, "-") && !strings.Contains(r.Scope, "/") {
		return windowsRunnerEvidence{Hint: r.Scope, Name: r.Name}
	}
	return windowsRunnerEvidence{}
}

func previousRunnerEvidence(r api.RunnerState, windows bool) windowsRunnerEvidence {
	if evidence := windowsServiceEvidence(r, windows); evidence.Hint != "" {
		return evidence
	}
	if r.Scope != "" && (r.Name != "" || r.GitHubRunnerID != 0) {
		return windowsRunnerEvidence{Scope: r.Scope, Name: r.Name, ID: r.GitHubRunnerID}
	}
	return windowsRunnerEvidence{}
}

func retrySnapshotServiceJobs(ctx context.Context, tx pollRunExecutor, now time.Time, reports map[windowsRunnerEvidence]struct{}) error {
	keys := make([]windowsRunnerEvidence, 0, len(reports))
	for key := range reports {
		if key.Hint != "" || key.Scope != "" {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	encoded, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	return resolveWindowsServiceJobs(ctx, tx, now, windowsSnapshotScope, string(encoded))
}
