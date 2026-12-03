package store

import (
	"context"
	"encoding/json"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

const (
	windowsServiceReportMaxAge   = 5 * time.Minute
	windowsRunnerInventoryMaxAge = 30 * time.Minute

	windowsRepoScope    = `SELECT repo,id FROM gh_runners WHERE repo=?`
	windowsRunScope     = `SELECT DISTINCT repo,runner_id AS id FROM jobs WHERE run_id=? AND machine_id IS NULL AND runner_id IS NOT NULL`
	windowsMachineScope = `SELECT g.repo,g.id FROM runners r
	  JOIN machines m ON m.id=r.machine_id AND m.os='windows'
	  JOIN unique_hints h ON h.hint=lower(CASE r.identity_source WHEN 'service' THEN r.service_scope_hint ELSE r.scope END)
	  JOIN gh_runners g ON g.repo=h.repo AND g.name=r.name
	  WHERE r.machine_id=? AND r.github_runner_id IS NULL AND r.managed=0`
	windowsSnapshotScope = `SELECT g.repo,g.id FROM json_each(?) report
	  CROSS JOIN unique_hints h ON h.hint=lower(json_extract(report.value,'$[0]'))
	  CROSS JOIN gh_runners g ON g.repo=h.repo AND g.name=json_extract(report.value,'$[1]')`
)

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
	    AND ((r.identity_source='service' AND r.scope='') OR r.identity_source='')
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

func serviceReportKey(rs api.RunnerState) [2]string {
	if rs.Managed || rs.Name == "" || rs.GitHubRunnerID != 0 {
		return [2]string{}
	}
	var hint string
	switch rs.IdentitySource {
	case "service":
		hint = rs.ServiceScopeHint
	case "":
		hint = rs.Scope
	}
	return [2]string{hint, rs.Name}
}

func retrySnapshotServiceJobs(ctx context.Context, tx pollRunExecutor, now time.Time, reports map[[2]string]struct{}) error {
	keys := make([][2]string, 0, len(reports))
	for key := range reports {
		if key[0] != "" {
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
