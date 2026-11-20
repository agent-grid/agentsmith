package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
)

type PollRun struct {
	ID      int64
	Updated int64
	Attempt int
	Status  string
	Synced  bool
}

type RepoPoll struct {
	DefaultBranch string
	FirstPoll     *time.Time
}

func (s *Store) JobRepo(ctx context.Context, repo string) (RepoPoll, error) {
	var info RepoPoll
	var first sql.NullInt64
	err := s.DB.QueryRowContext(ctx, "SELECT default_branch, first_polled_at FROM repos WHERE full_name = ?", repo).Scan(&info.DefaultBranch, &first)
	if errors.Is(err, sql.ErrNoRows) {
		return info, nil
	}
	info.FirstPoll = NullTime(first)
	return info, err
}

func (s *Store) SaveJobRepoBranch(ctx context.Context, repo, branch string) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO repos(full_name,default_branch) VALUES (?,?)
	ON CONFLICT(full_name) DO UPDATE SET default_branch=excluded.default_branch`, repo, branch)
	return err
}

func (s *Store) SaveRepoPoll(ctx context.Context, repo string, now time.Time, problem string) error {
	var first any
	if problem == "" {
		first = now.Unix()
	}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO repos(full_name,first_polled_at,last_polled_at,last_error) VALUES (?,?,?,?)
	ON CONFLICT(full_name) DO UPDATE SET first_polled_at=COALESCE(repos.first_polled_at,excluded.first_polled_at),
	last_polled_at=excluded.last_polled_at,last_error=excluded.last_error`, repo, first, now.Unix(), problem)
	return err
}

const pollRunColumns = `id,updated_at,run_attempt,status,
	COALESCE(jobs_synced_updated_at=updated_at AND jobs_synced_attempt=run_attempt,0)`

func (s *Store) PendingPollRuns(ctx context.Context, repo string) ([]PollRun, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+pollRunColumns+` FROM runs WHERE repo=? AND
	(status<>'completed' OR jobs_synced_updated_at IS NOT updated_at OR jobs_synced_attempt IS NOT run_attempt)
	ORDER BY status='completed', updated_at DESC`, repo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PollRun
	for rows.Next() {
		var row PollRun
		if err := rows.Scan(&row.ID, &row.Updated, &row.Attempt, &row.Status, &row.Synced); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (s *Store) UpsertPollRun(ctx context.Context, repo string, run github.Run) (bool, error) {
	if run.Attempt == 0 {
		run.Attempt = 1
	}
	var synced bool
	err := s.DB.QueryRowContext(ctx, `INSERT INTO runs(id,repo,workflow_id,workflow_name,event,head_branch,head_sha,status,
	conclusion,run_attempt,actor,html_url,created_at,run_started_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
	ON CONFLICT(id) DO UPDATE SET workflow_id=excluded.workflow_id,workflow_name=excluded.workflow_name,event=excluded.event,
	head_branch=excluded.head_branch,head_sha=excluded.head_sha,status=excluded.status,conclusion=excluded.conclusion,
	run_attempt=excluded.run_attempt,actor=excluded.actor,html_url=excluded.html_url,created_at=excluded.created_at,
	run_started_at=excluded.run_started_at,updated_at=excluded.updated_at
	WHERE excluded.run_attempt>runs.run_attempt OR (excluded.run_attempt=runs.run_attempt AND excluded.updated_at>=runs.updated_at)
	RETURNING COALESCE(jobs_synced_updated_at=updated_at AND jobs_synced_attempt=run_attempt,0)`,
		run.ID, repo, run.WorkflowID, run.Name, run.Event, run.Branch, run.SHA, run.Status, run.Conclusion, run.Attempt,
		run.Actor.Login, run.URL, run.Created.Unix(), jobUnix(run.Started), run.Updated.Unix()).Scan(&synced)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	return synced, err
}

func (s *Store) SavePollJobs(ctx context.Context, repo string, run github.Run, jobs []github.Job, now time.Time) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	attempt := max(run.Attempt, 1)
	for _, job := range jobs {
		if err := upsertPollJob(ctx, tx, repo, run, job, attempt); err != nil {
			return err
		}
	}
	if err := attributeJobs(ctx, tx, "run_id=?", run.ID, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE runs SET jobs_synced_updated_at=?,jobs_synced_attempt=?
		WHERE id=? AND updated_at=? AND run_attempt=?`, run.Updated.Unix(), attempt, run.ID, run.Updated.Unix(), attempt); err != nil {
		return err
	}
	return tx.Commit()
}

func upsertPollJob(ctx context.Context, tx *sql.Tx, repo string, run github.Run, job github.Job, attempt int) error {
	if job.Attempt == 0 {
		job.Attempt = attempt
	}
	created := job.Created
	if created.IsZero() {
		created = run.Created
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO jobs(id,run_id,run_attempt,repo,workflow_name,name,head_branch,
	head_sha,event,status,conclusion,created_at,started_at,completed_at,runner_id,runner_name,runner_group_name,labels_json,html_url)
	VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
	ON CONFLICT(id) DO UPDATE SET run_attempt=excluded.run_attempt,workflow_name=excluded.workflow_name,name=excluded.name,
	head_branch=excluded.head_branch,head_sha=excluded.head_sha,event=excluded.event,status=excluded.status,
	conclusion=excluded.conclusion,created_at=excluded.created_at,started_at=excluded.started_at,completed_at=excluded.completed_at,
	ran_on=CASE WHEN jobs.runner_id IS excluded.runner_id AND jobs.runner_name=excluded.runner_name THEN jobs.ran_on ELSE '' END,
	machine_id=CASE WHEN jobs.runner_id IS excluded.runner_id AND jobs.runner_name=excluded.runner_name THEN jobs.machine_id END,
	runner_id=excluded.runner_id,runner_name=excluded.runner_name,runner_group_name=excluded.runner_group_name,
	labels_json=excluded.labels_json,html_url=excluded.html_url`,
		job.ID, run.ID, job.Attempt, repo, firstText(job.Workflow, run.Name), job.Name, firstText(job.Branch, run.Branch),
		firstText(job.SHA, run.SHA), firstText(job.Event, run.Event), job.Status, job.Conclusion, created.Unix(),
		jobUnix(job.Started), jobUnix(job.Completed), job.RunnerID, job.RunnerName, job.RunnerGroup, jobLabels(job.Labels), job.URL)
	return err
}

func (s *Store) RetryAttribution(ctx context.Context, now time.Time) error {
	return attributeJobs(ctx, s.DB, "created_at>=?", now.Add(-72*time.Hour).Unix(), now)
}

type jobsExecutor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func attributeJobs(ctx context.Context, db jobsExecutor, where string, arg any, now time.Time) error {
	// Separate id and name candidates so conflicting id reports never fall
	// through to a name match. Multiple roots on one machine count once.
	_, err := db.ExecContext(ctx, `WITH candidates AS MATERIALIZED (
	  SELECT j.id, r.machine_id, (j.runner_id IS NOT NULL AND j.runner_id=r.github_runner_id) AS exact
	  FROM jobs j JOIN runners r ON
	    (j.runner_id=r.github_runner_id OR (j.runner_name<>'' AND j.runner_name=r.name))
	  JOIN machines m ON m.id=r.machine_id AND m.revoked_at IS NULL
	  WHERE j.machine_id IS NULL AND j.`+where+`
	    AND (lower(r.scope)=lower(j.repo) OR lower(r.scope)=lower(substr(j.repo,1,instr(j.repo,'/')-1)))
	    AND (j.runner_id=r.github_runner_id OR (
	      j.runner_name<>'' AND j.runner_name=r.name AND m.last_seen_at>=?
	      AND (j.runner_id IS NULL OR r.github_runner_id IS NULL)
	    ))
	), resolved AS MATERIALIZED (
	  SELECT id, CASE
	    WHEN count(DISTINCT CASE WHEN exact THEN machine_id END)=1 THEN min(CASE WHEN exact THEN machine_id END)
	    WHEN count(DISTINCT CASE WHEN exact THEN machine_id END)=0 AND count(DISTINCT machine_id)=1 THEN min(machine_id)
	  END AS machine_id FROM candidates GROUP BY id
	)
	UPDATE jobs SET machine_id=(SELECT machine_id FROM resolved WHERE resolved.id=jobs.id),
	  ran_on=CASE
	    WHEN (SELECT machine_id FROM resolved WHERE resolved.id=jobs.id) IS NOT NULL THEN 'fleet'
	    WHEN runner_id IS NULL AND runner_name='' AND runner_group_name='' THEN ''
	    WHEN runner_group_name='GitHub Actions' THEN 'hosted'
	    ELSE 'other' END
	WHERE machine_id IS NULL AND `+where, arg, now.Add(-72*time.Hour).Unix(), arg)
	return err
}

func (s *Store) SaveGitHubRunners(ctx context.Context, repo string, runners []github.Runner, now time.Time) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM gh_runners WHERE repo=?", repo); err != nil {
		return err
	}
	for _, runner := range runners {
		labels := make([]string, 0, len(runner.Labels))
		for _, label := range runner.Labels {
			labels = append(labels, label.Name)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO gh_runners(repo,id,name,os,status,busy,labels_json,seen_at)
		 VALUES (?,?,?,?,?,?,?,?)`, repo, runner.ID, runner.Name, runner.OS, runner.Status, runner.Busy, jobLabels(labels), now.Unix()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func jobUnix(t *time.Time) any {
	if t == nil || t.IsZero() {
		return nil
	}
	return t.Unix()
}

func firstText(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func jobLabels(values []string) string {
	if len(values) == 0 {
		return "[]"
	}
	raw, _ := json.Marshal(values)
	return string(raw)
}

func (s *Store) JobGitHubStatus(ctx context.Context) (api.GitHubStatus, error) {
	var status api.GitHubStatus
	_, err := s.GetState(ctx, "github_status", &status)
	return status, err
}

// JobWatched compares GitHub's case-insensitive repository names.
func JobWatched(repos []string, repo string) bool {
	for _, watched := range repos {
		if strings.EqualFold(repo, watched) {
			return true
		}
	}
	return false
}
