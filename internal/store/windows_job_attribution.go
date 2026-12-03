package store

import (
	"context"
	"time"
)

const (
	windowsServiceReportMaxAge   = 5 * time.Minute
	windowsRunnerInventoryMaxAge = 30 * time.Minute
)

// windowsServiceRunners adds verified Windows SCM associations to a query.
const windowsServiceRunners = `WITH watched AS MATERIALIZED (
	  SELECT DISTINCT lower(repos.value) AS repo
	  FROM settings, json_each(settings.value_json) AS repos
	  WHERE settings.key='watched_repos' AND repos.type='text' AND instr(repos.value,'/')>0
	), unique_hints AS MATERIALIZED (
	  SELECT replace(repo,'/','-') AS hint, min(repo) AS repo
	  FROM watched GROUP BY hint HAVING count(*)=1
	), candidates AS MATERIALIZED (
	  SELECT h.repo,g.id,r.machine_id,r.root_hash
	  FROM runners r JOIN machines m ON m.id=r.machine_id
	  JOIN unique_hints h ON h.hint=lower(CASE r.identity_source WHEN 'service' THEN r.service_scope_hint ELSE r.scope END)
	  JOIN gh_runners g ON g.repo=h.repo AND g.name=r.name
	  WHERE m.os='windows' AND m.revoked_at IS NULL AND r.managed=0 AND r.last_seen_at>=?
	    AND r.github_runner_id IS NULL AND r.name<>''
	    AND ((r.identity_source='service' AND r.scope='') OR
	      (r.identity_source='' AND NOT EXISTS (
	        SELECT 1 FROM watched w WHERE substr(w.repo,1,instr(w.repo,'/')-1)=lower(r.scope)
	      )))
	    AND g.id>0 AND g.seen_at>=?
	    AND (lower(g.os)='windows' OR (lower(g.os) IN ('','unknown') AND EXISTS (
	      SELECT 1 FROM json_each(g.labels_json) WHERE lower(value)='windows'
	    )))
	    AND (SELECT count(*) FROM gh_runners other WHERE other.repo=g.repo AND other.name=g.name)=1
	    AND NOT EXISTS (
	      SELECT 1 FROM runners registered JOIN machines host ON host.id=registered.machine_id
	      WHERE host.revoked_at IS NULL AND registered.machine_id<>r.machine_id
	        AND (lower(registered.scope)=g.repo OR lower(registered.scope)=substr(g.repo,1,instr(g.repo,'/')-1))
	        AND (registered.github_runner_id=g.id OR registered.name=g.name)
	    )
	    AND NOT EXISTS (
	      SELECT 1 FROM jobs prior
	      WHERE prior.repo=g.repo AND prior.runner_id=g.id AND prior.machine_id<>r.machine_id
	    )
	), unique_runners AS MATERIALIZED (
	  SELECT repo,id FROM candidates GROUP BY repo,id HAVING count(*)=1
	), resolved AS MATERIALIZED (
	  SELECT candidates.* FROM candidates JOIN unique_runners USING(repo,id)
	)`

// resolveWindowsServiceJobs uses the independently polled GitHub identity.
// The service hint is never stored as a canonical runner scope.
func resolveWindowsServiceJobs(ctx context.Context, db pollRunExecutor, now time.Time, where string, arg any) error {
	_, err := db.ExecContext(ctx, windowsServiceRunners+`
	UPDATE jobs AS j SET machine_id=resolved.machine_id,ran_on='fleet' FROM resolved
	WHERE j.machine_id IS NULL AND j.repo=resolved.repo AND j.runner_id=resolved.id AND `+where,
		now.Add(-windowsServiceReportMaxAge).Unix(), now.Add(-windowsRunnerInventoryMaxAge).Unix(), arg)
	return err
}
