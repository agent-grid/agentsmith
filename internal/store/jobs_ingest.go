package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
)

var (
	ErrInvalidPollRun = errors.New("workflow run missing an ID or timestamp")
	ErrInvalidPollJob = errors.New("workflow job missing a creation timestamp")
)

type RepoPoll struct {
	DefaultBranch string
	LastError     string
	FirstPoll     *time.Time
}

func (s *Store) JobRepo(ctx context.Context, repo string) (RepoPoll, error) {
	var info RepoPoll
	var first sql.NullInt64
	err := s.DB.QueryRowContext(ctx, "SELECT default_branch, first_polled_at, last_error FROM repos WHERE full_name = ?", strings.ToLower(repo)).Scan(&info.DefaultBranch, &first, &info.LastError)
	if errors.Is(err, sql.ErrNoRows) {
		return info, nil
	}
	info.FirstPoll = NullTime(first)
	return info, err
}

func (s *Store) SaveJobRepoBranch(ctx context.Context, repo, branch string) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO repos(full_name,default_branch) VALUES (?,?)
	ON CONFLICT(full_name) DO UPDATE SET default_branch=excluded.default_branch`, strings.ToLower(repo), branch)
	return err
}

func (s *Store) SaveRepoPoll(ctx context.Context, repo string, now time.Time, problem string) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO repos(full_name,first_polled_at,last_polled_at,last_error) VALUES (?,?,?,?)
	ON CONFLICT(full_name) DO UPDATE SET first_polled_at=COALESCE(repos.first_polled_at,excluded.first_polled_at),
	last_polled_at=excluded.last_polled_at,last_error=excluded.last_error`, strings.ToLower(repo), now.Unix(), now.Unix(), problem)
	return err
}

func (s *Store) PendingPollRuns(ctx context.Context, repo string) ([]github.Run, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id,workflow_name,event,head_branch,head_sha,status,conclusion,run_attempt,
		created_at,updated_at FROM runs WHERE repo=? AND
		(status<>'completed' OR jobs_synced_updated_at IS NOT updated_at OR jobs_synced_attempt IS NOT run_attempt
		 OR (conclusion<>'gone' AND EXISTS (SELECT 1 FROM jobs j WHERE j.run_id=runs.id AND j.status<>'completed')))
		ORDER BY status='completed', created_at DESC,id DESC`, strings.ToLower(repo))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []github.Run
	for rows.Next() {
		var row github.Run
		var created, updated int64
		if err := rows.Scan(&row.ID, &row.Name, &row.Event, &row.Branch, &row.SHA, &row.Status, &row.Conclusion,
			&row.Attempt, &created, &updated); err != nil {
			return nil, err
		}
		row.Created, row.Updated = Time(created), Time(updated)
		out = append(out, row)
	}
	return out, rows.Err()
}

type pollRunExecutor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (s *Store) UpsertPollRun(ctx context.Context, repo string, run github.Run) error {
	return upsertPollRun(ctx, s.DB, strings.ToLower(repo), run, s.now())
}

func (s *Store) SaveRunPage(ctx context.Context, repo string, runs []github.Run) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	repo = strings.ToLower(repo)
	for _, run := range runs {
		if err := upsertPollRun(ctx, tx, repo, run, s.now()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// runHeld: the run of prefix waits for an approval or its turn in a concurrency
// group, or GitHub has not taken it up yet (requested). It lists such a run as
// neither queued nor in progress, also while other jobs of the run are (#962).
func runHeld(prefix string) string {
	return `(` + prefix + `status IN ('waiting','pending','requested'))`
}

// runOpen is the SQL condition for the runs that have not finished. A held one
// (runHeld) is among them: one of its jobs can run or wait for a runner while
// GitHub holds another back.
const runOpen = `status IN ('queued','in_progress','waiting','pending','requested')`

// upsertPollRun stores a run as GitHub showed it at now. GitHub does not promise
// that updated_at moves when a run is held, let go or started, so an open run
// whose status changed is taken at the same updated_at too (#686, #781). No read
// saw its jobs since: they are read again, not confirmed as they were.
// While one let go is unread, it holds stops.
func upsertPollRun(ctx context.Context, db pollRunExecutor, repo string, run github.Run, now time.Time) error {
	if run.ID <= 0 || run.Created.IsZero() || run.Updated.IsZero() {
		return ErrInvalidPollRun
	}
	turned := `runs.run_attempt=excluded.run_attempt AND ` + runHeld("runs.") + `<>` + runHeld("excluded.")
	const changed = `runs.status<>'completed' AND excluded.status='completed' OR runs.run_attempt=excluded.run_attempt AND runs.status<>excluded.status`
	_, err := db.ExecContext(ctx, `INSERT INTO runs(id,repo,workflow_id,workflow_name,event,head_branch,head_sha,status,
	conclusion,run_attempt,actor,html_url,created_at,run_started_at,updated_at,fork_pr) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
	ON CONFLICT(id) DO UPDATE SET repo=excluded.repo,workflow_id=excluded.workflow_id,workflow_name=excluded.workflow_name,
	event=excluded.event,head_branch=excluded.head_branch,head_sha=excluded.head_sha,status=excluded.status,
	conclusion=excluded.conclusion,run_attempt=excluded.run_attempt,actor=excluded.actor,html_url=excluded.html_url,
	created_at=excluded.created_at,run_started_at=excluded.run_started_at,updated_at=excluded.updated_at,fork_pr=excluded.fork_pr,
	jobs_synced_updated_at=CASE WHEN `+changed+` THEN NULL ELSE runs.jobs_synced_updated_at END,
	released_at=CASE WHEN `+turned+` AND excluded.status IN ('queued','in_progress') THEN ? WHEN runs.run_attempt=excluded.run_attempt AND NOT `+runHeld("excluded.")+` THEN runs.released_at END
	WHERE excluded.run_attempt>runs.run_attempt OR (excluded.run_attempt=runs.run_attempt AND (
	  excluded.updated_at>runs.updated_at OR (excluded.updated_at=runs.updated_at AND runs.status<>'completed'
	  AND excluded.status<>runs.status)))`,
		run.ID, repo, run.WorkflowID, run.Name, run.Event, run.Branch, run.SHA, run.Status, run.Conclusion, max(run.Attempt, 1),
		run.Actor.Login, run.URL, run.Created.Unix(), jobUnix(run.Started), run.Updated.Unix(), boolInt(run.ForkPR(repo)), now.Unix())
	return err
}

// JobsBeside says of the other jobs of a run's attempt, as they were read last,
// whether one is held and whether one runs or had a runner. A held one counts only
// while GitHub still lists it; that a job had a runner stays true. A job that GitHub
// copied from an earlier attempt has its runner from there: it says nothing.
func (s *Store) JobsBeside(ctx context.Context, run int64, attempt int, job int64) (held, ran bool, err error) {
	err = s.DB.QueryRowContext(ctx, `SELECT COALESCE(MAX(j.status IN ('waiting','pending','requested') AND `+readWithRun("j")+`),0),
		COALESCE(MAX((j.status='in_progress' OR COALESCE(j.runner_id,0)<>0 OR j.runner_name<>'') AND `+notCopied("j.")+`),0)
		FROM jobs j WHERE j.run_id=? AND j.run_attempt=? AND j.id<>?`, run, max(attempt, 1), job).Scan(&held, &ran)
	return held, ran, err
}

type JobRunFailures struct {
	Count       int
	NextRetryAt time.Time
	NotFound    bool
	NotFoundRun int // 404s in a row; the poller marks the run gone after a few
}

func JobRunFailureKey(id int64) string {
	return "github_run_failures/" + strconv.FormatInt(id, 10)
}

// RunJobsWait is how long after it began an open run without jobs counts as
// unread. GitHub lists a run before it creates its jobs: mostly 2 to 5 s, but
// 171 s was measured too. One without jobs for longer is stuck or held.
const RunJobsWait = 10 * time.Minute

// RunWithoutJobs reports whether run is open and jobs, as read at now, have none
// of its current attempt, which began under RunJobsWait before: they are still
// to come. When a run is started again, GitHub also lists the jobs of the
// attempts before, and copies of those that need not run again (SPEC.md §6
// "Re-run copies"): neither counts. A job of a later attempt that has no start
// time could be a copy.
func RunWithoutJobs(run github.Run, jobs []github.Job, now time.Time) bool {
	if run.Status == "completed" || slices.ContainsFunc(jobs, func(j github.Job) bool {
		return max(j.Attempt, 1) == max(run.Attempt, 1) && (run.Attempt <= 1 || j.Started != nil && !j.Started.Before(j.Created))
	}) {
		return false
	}
	began := run.Created
	if run.Started != nil && run.Started.After(began) {
		began = *run.Started
	}
	return began.IsZero() || now.Sub(began) < RunJobsWait
}

// SavePollJobs stores the jobs of run that were read at now. A run whose jobs
// are still to come (RunWithoutJobs), also since it was let go, stays unread.
func (s *Store) SavePollJobs(ctx context.Context, repo string, run github.Run, jobs []github.Job, now time.Time) error {
	_, err := s.SaveOpenRunJobs(ctx, repo, run, jobs, now)
	return err
}

// SaveOpenRunJobs is SavePollJobs, and reports whether run's jobs are still to come.
func (s *Store) SaveOpenRunJobs(ctx context.Context, repo string, run github.Run, jobs []github.Job, now time.Time) (toCome bool, err error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	attempt := max(run.Attempt, 1)
	repo = strings.ToLower(repo)
	// When the attempt began comes from the row: not every caller's run has it.
	// Let go at a time to come: the clock was set back.
	var began int64
	err = tx.QueryRowContext(ctx, `SELECT MAX(COALESCE(run_started_at,0),CASE WHEN released_at<=? THEN released_at ELSE 0 END)
		FROM runs WHERE id=? AND repo=? AND updated_at=? AND run_attempt=? AND status=?`,
		s.now().Add(ClockSlack).Unix(), run.ID, repo, run.Updated.Unix(), attempt, run.Status).Scan(&began)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if at := Time(began); began > 0 && (run.Started == nil || at.After(*run.Started)) {
		run.Started = &at
	}
	toCome = RunWithoutJobs(run, jobs, now)
	if len(jobs) != 0 {
		stmt, err := tx.PrepareContext(ctx, upsertPollJobSQL)
		if err != nil {
			return false, err
		}
		defer stmt.Close()
		for _, job := range jobs {
			if err := upsertPollJob(ctx, stmt, repo, run, job, attempt, now); err != nil {
				return false, err
			}
		}
	}
	if err := attributeJobs(ctx, tx, "run_id=?", run.ID, now); err != nil {
		return false, err
	}
	// These joins cannot match without a Windows host or an unmatched
	// usage record respectively. Check inside the same write transaction.
	var windows, usage bool
	if err := tx.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM machines WHERE os='windows' AND revoked_at IS NULL),
		EXISTS(SELECT 1 FROM job_usage WHERE job_id IS NULL)`).Scan(&windows, &usage); err != nil {
		return false, err
	}
	if windows {
		if err := resolveWindowsServiceJobs(ctx, tx, now, windowsRunScope, run.ID); err != nil {
			return false, err
		}
	}
	if usage {
		if err := matchJobUsage(ctx, tx, usageOfRun, run.ID); err != nil {
			return false, err
		}
	}
	again, err := s.noteSetups(ctx, tx, run, jobs, now)
	if err != nil {
		return false, err
	}
	synced := any(run.Updated.Unix())
	if toCome || again {
		synced = nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE runs SET jobs_synced_updated_at=?,jobs_synced_attempt=?,jobs_read_at=?
		WHERE id=? AND updated_at=? AND run_attempt=?`, synced, attempt, now.Unix(), run.ID, run.Updated.Unix(), attempt); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM state WHERE key=?", JobRunFailureKey(run.ID)); err != nil {
		return false, err
	}
	return toCome, tx.Commit()
}

// JobNotStarted reports a GitHub job status no runner has started yet.
// GitHub sends started_at = created_at on such a job; it is not a start.
func JobNotStarted(status string) bool {
	switch status {
	case "queued", "waiting", "pending", "requested":
		return true
	}
	return false
}

// ConfirmUnchangedRunJobs is the poller's cheap confirmation of an open
// run GitHub still shows unchanged (SPEC.md §3.1 "Open runs are re-read
// until final"): when the stored run is still at run's updated_at, attempt
// and status, its jobs were last read at exactly that updated_at and
// attempt, and that read is no older than readSince, its open jobs that
// read saw are confirmed at now without asking GitHub for them again. It
// reports false, changing nothing, when any of that does not hold: the
// caller reads the jobs instead. The read itself stays as old as it was
// (runs.jobs_read_at, JobRecord.JobsReadAt).
//
// now is when the sync that lists run began, never the time of a queue read
// made during it: that read may not have reached the run, and what the
// listing showed is as old as the listing.
func (s *Store) ConfirmUnchangedRunJobs(ctx context.Context, repo string, run github.Run, readSince, now time.Time) (bool, error) {
	if run.Status == "completed" {
		return false, nil
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var readAt int64
	err = tx.QueryRowContext(ctx, `SELECT jobs_read_at FROM runs WHERE id=? AND repo=? AND updated_at=? AND run_attempt=? AND status=?
		AND jobs_synced_updated_at=updated_at AND jobs_synced_attempt=run_attempt AND jobs_read_at>=?`,
		run.ID, strings.ToLower(repo), run.Updated.Unix(), max(run.Attempt, 1), run.Status, readSince.Unix()).Scan(&readAt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// A fast queue read during this sync may have read them after now: they are
	// confirmed at that read already, and a read time never goes back. From
	// further ahead than a sync takes, the clock was set back: read them again.
	if readAt > now.Unix() {
		return readAt <= now.Add(maxSyncTime).Unix(), nil
	}
	// Only jobs that read returned (or a later confirmation kept): an open
	// job GitHub left out of it stays as unconfirmed as it was.
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET synced_at=? WHERE run_id=? AND status<>'completed' AND synced_at>=?`,
		now.Unix(), run.ID, readAt); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

const upsertPollJobSQL = `INSERT INTO jobs(id,run_id,run_attempt,repo,workflow_name,name,head_branch,
	head_sha,event,status,conclusion,created_at,started_at,completed_at,runner_id,runner_name,runner_group_name,labels_json,html_url,synced_at,
	first_waiting_at,first_started_seen_at)
	VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
	ON CONFLICT(id) DO UPDATE SET run_attempt=CASE WHEN ? THEN jobs.run_attempt ELSE excluded.run_attempt END,
	repo=excluded.repo,workflow_name=excluded.workflow_name,name=excluded.name,
	head_branch=excluded.head_branch,head_sha=excluded.head_sha,event=excluded.event,status=excluded.status,
	conclusion=excluded.conclusion,created_at=excluded.created_at,started_at=excluded.started_at,completed_at=excluded.completed_at,
	ran_on=CASE WHEN jobs.runner_id IS excluded.runner_id AND jobs.runner_name=excluded.runner_name THEN jobs.ran_on ELSE '' END,
	machine_id=CASE WHEN jobs.runner_id IS excluded.runner_id AND jobs.runner_name=excluded.runner_name THEN jobs.machine_id END,
	runner_id=excluded.runner_id,runner_name=excluded.runner_name,runner_group_name=excluded.runner_group_name,
	labels_json=CASE WHEN excluded.labels_json='null' THEN jobs.labels_json ELSE excluded.labels_json END,
	html_url=excluded.html_url,synced_at=excluded.synced_at,
	first_waiting_at=COALESCE(jobs.first_waiting_at,excluded.first_waiting_at),
	first_started_seen_at=COALESCE(jobs.first_started_seen_at,excluded.first_started_seen_at),
	released_at=CASE WHEN excluded.status IN ('waiting','pending','requested') THEN NULL
	  WHEN jobs.status IN ('waiting','pending','requested') AND excluded.status IN ('queued','in_progress','completed') THEN ? ELSE jobs.released_at END`

func upsertPollJob(ctx context.Context, stmt *sql.Stmt, repo string, run github.Run, job github.Job, attempt int, now time.Time) error {
	if JobNotStarted(job.Status) {
		job.Started = nil
	}
	missingAttempt := job.Attempt == 0
	if missingAttempt {
		job.Attempt = attempt
	}
	if job.RunnerID != nil && *job.RunnerID == 0 {
		job.RunnerID = nil
	}
	if job.Created.IsZero() {
		return ErrInvalidPollJob
	}
	firstSeen := func(seen bool) any {
		if seen {
			return now.Unix()
		}
		return nil
	}
	released := any(now.Unix()) // or before it started, when it did since
	if job.Started != nil && job.Started.Before(now) {
		released = job.Started.Unix()
	}
	if job.Status == "completed" && job.RunnerID == nil && job.RunnerName == "" {
		released = nil // it ended while it was held: its start is none (NeverStarted)
	}
	_, err := stmt.ExecContext(ctx,
		job.ID, run.ID, job.Attempt, repo, firstText(job.Workflow, run.Name), job.Name, firstText(job.Branch, run.Branch),
		firstText(job.SHA, run.SHA), firstText(job.Event, run.Event), job.Status, job.Conclusion, job.Created.Unix(),
		jobUnix(job.Started), jobUnix(job.Completed), job.RunnerID, job.RunnerName, job.RunnerGroup, jobLabels(job.Labels), job.URL, now.Unix(), firstSeen(job.Status == "queued"), firstSeen(job.Started != nil), missingAttempt, released)
	return err
}

func (s *Store) RetryAttribution(ctx context.Context, machineID string, now time.Time) error {
	if machineID == "" {
		return nil
	}
	// The jobs of the last 72 h: created then, or let go then (#686).
	for _, col := range []string{"created", "released"} {
		if err := resolveJobs(ctx, s.DB, " INDEXED BY jobs_by_"+col, `j.`+col+`_at>=? AND (
			j.runner_id IN (SELECT github_runner_id FROM runners WHERE machine_id=? AND github_runner_id IS NOT NULL)
			OR j.runner_name IN (SELECT name FROM runners WHERE machine_id=? AND name<>''))`,
			now, now.Add(-72*time.Hour).Unix(), machineID, machineID); err != nil {
			return err
		}
	}
	if err := resolveWindowsServiceJobs(ctx, s.DB, now, windowsMachineScope, machineID); err != nil {
		return err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := matchJobUsage(ctx, tx, usageOfMachine, machineID); err != nil {
		return err
	}
	return tx.Commit()
}

func attributeJobs(ctx context.Context, db pollRunExecutor, where string, arg any, now time.Time) error {
	return resolveJobs(ctx, db, "", "j."+where, now, arg)
}

func resolveJobs(ctx context.Context, db pollRunExecutor, index, where string, now time.Time, args ...any) error {
	// Limit heartbeat work by time and the reporting machine's identities,
	// then resolve those identities against all compatible fleet reports.
	_, err := db.ExecContext(ctx, `WITH target AS MATERIALIZED (
	  SELECT id,repo,runner_id,runner_name,runner_group_name FROM jobs j`+index+`
	  WHERE `+where+` AND j.machine_id IS NULL
	), candidates AS MATERIALIZED (
	  SELECT j.id, r.machine_id, (j.runner_id IS NOT NULL AND j.runner_id=r.github_runner_id) AS exact,
	    (j.runner_id IS NULL OR r.github_runner_id IS NULL) AS name_eligible
	  FROM target j JOIN runners r ON
	    (j.runner_id=r.github_runner_id OR (j.runner_name<>'' AND j.runner_name=r.name))
	  JOIN machines m ON m.id=r.machine_id AND m.revoked_at IS NULL
	  WHERE (lower(r.scope)=j.repo OR lower(r.scope)=substr(j.repo,1,instr(j.repo,'/')-1))
	    AND NOT `+legacyWindowsServiceHint("r", "m")+`
	    AND (j.runner_id=r.github_runner_id OR (j.runner_name<>'' AND j.runner_name=r.name AND m.last_seen_at>=?))
	), resolved AS MATERIALIZED (
	  SELECT id, CASE
	    WHEN count(DISTINCT CASE WHEN exact THEN machine_id END)=1 THEN min(CASE WHEN exact THEN machine_id END)
	    WHEN count(DISTINCT CASE WHEN exact THEN machine_id END)=0 AND count(DISTINCT machine_id)=1 AND min(name_eligible)=1 THEN min(machine_id)
	  END AS machine_id FROM candidates GROUP BY id
	), changes AS MATERIALIZED (
	  SELECT j.id,r.machine_id,CASE
	    WHEN r.machine_id IS NOT NULL THEN 'fleet'
	    WHEN j.runner_id IS NULL AND j.runner_name='' AND j.runner_group_name='' THEN ''
	    WHEN j.runner_group_name='GitHub Actions' THEN 'hosted'
	    ELSE 'other' END AS ran_on
	  FROM target j LEFT JOIN resolved r ON j.id=r.id
	)
	UPDATE jobs SET machine_id=changes.machine_id,ran_on=changes.ran_on FROM changes WHERE jobs.id=changes.id
	AND (jobs.machine_id IS NOT changes.machine_id OR jobs.ran_on IS NOT changes.ran_on)`, append(args, now.Add(-72*time.Hour).Unix())...)
	return err
}

func (s *Store) SaveGitHubRunners(ctx context.Context, repo string, runners []github.Runner, now time.Time) error {
	repo = strings.ToLower(repo)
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
	if len(runners) > 0 {
		if err := resolveWindowsServiceJobs(ctx, tx, now, windowsRepoScope, repo); err != nil {
			return err
		}
	}
	listed := make([]GitHubRunnerRow, len(runners))
	for i, r := range runners {
		listed[i] = GitHubRunnerRow{ID: r.ID, Name: r.Name}
	}
	if err := listRead(ctx, tx, repo, now, listed); err != nil {
		return err
	}
	return tx.Commit()
}

// ClearGitHubRunners forgets a repository's list that GitHub refuses. That
// says nothing about the runners on it.
func (s *Store) ClearGitHubRunners(ctx context.Context, repo string) error {
	_, err := s.DB.ExecContext(ctx, "DELETE FROM gh_runners WHERE repo=?", strings.ToLower(repo))
	return err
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

// jobLabels is [] for an empty list and null for none at all (nil): GitHub's
// answer had no labels field, so what the job asks for is not known. The
// upsert never replaces known labels by null.
func jobLabels(values []string) string {
	raw, _ := json.Marshal(values)
	return string(raw)
}

// MarkRunGone records that GitHub no longer has a run (it 404s while the
// repository itself still lists): the run and its open jobs become
// completed with conclusion "gone", so they stop reading as running.
func (s *Store) MarkRunGone(ctx context.Context, repo string, runID int64, now time.Time) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	repo = strings.ToLower(repo)
	if _, err := tx.ExecContext(ctx, `UPDATE runs SET status='completed',conclusion='gone' WHERE id=? AND repo=?`, runID, repo); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET status='completed',conclusion='gone',synced_at=?
		WHERE run_id=? AND repo=? AND status<>'completed'`, now.Unix(), runID, repo); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM state WHERE key=?", JobRunFailureKey(runID)); err != nil {
		return err
	}
	return tx.Commit()
}

// JobGitHubStatus is the poller's stored status, with Stale as of now. Every
// reader of open jobs, dashboard and MCP, and the marks on job rows take Stale
// from here, so they never disagree.
func (s *Store) JobGitHubStatus(ctx context.Context) (api.GitHubStatus, error) {
	var status api.GitHubStatus
	if _, err := s.GetState(ctx, "github_status", &status); err != nil {
		return status, err
	}
	interval, err := s.pollInterval(ctx)
	if err != nil {
		return status, err
	}
	// Also for a time stored by a server that did not cap it, since stopped.
	status.CurrentUntil = CapCurrentUntil(status.CurrentUntil, status.LastSuccessAt)
	status.Stale = SyncStale(status, s.now(), interval)
	// A credential removed since the last cycle is not in the status yet.
	status.Stale = status.Stale || s.GitHubUsable != nil && !s.GitHubUsable(ctx)
	status.Queue = nil // never stored with the status
	if status.Configured {
		q, err := s.queueRead(ctx, status.LastSuccessAt)
		if err != nil {
			return status, err
		}
		// A full sync reads the queue too. One by a server before the queue
		// read was recorded is the read until the next.
		if at := status.LastSuccessAt; at != nil && (q.ReadAt == nil || q.ReadAt.Before(*at)) {
			q.ReadAt = at
			setQueueStale(&q, s.now())
		}
		status.Queue = &q
	}
	return status, nil
}

// maxSyncTime is longer than any sync takes.
const maxSyncTime = 15 * time.Minute

// QueueStaleAfter: nothing acts on a queue read older than this (SPEC.md §3.1
// "Queue read"): no machine is started or stopped, no VM is called for, and
// an agent that reads the jobs is told so.
const QueueStaleAfter = 90 * time.Second

// QueueDisplayStaleAfter: the page marks the waiting figures as stale when
// the queue read is older than this, or the last fast read failed. It is also
// how old a job's own read may be at the queue read for it to count as seen.
const QueueDisplayStaleAfter = 3 * time.Minute

// QueueStale: nothing may act on q at now, by QueueStaleAfter. nil: not read.
// A read from the future is none either (ClockSlack): the clock was set back. Nor
// is one before a full sync succeeded with the credential in use.
func QueueStale(q *api.QueueRead, now time.Time) bool {
	return q == nil || q.ReadAt == nil || q.NeverSynced || ReadTooOld(*q.ReadAt, now, QueueStaleAfter)
}

// QueueHoldsStops is why no machine may be stopped at now on what q says of
// the queue, in words; "" when one may. nil: never read. No stop rests on a
// list of open runs, or on the jobs of an open run, read over QueueStaleAfter
// before now. The ages are judged at now, so q may be asked about again right
// before a stop. q is one from the store (QueueRead, JobGitHubStatus): any
// other lacks Oldest, and holds.
// Every caller that stops something asks here. It gives no count, so the words
// stay the same while the reason does. While the fast read fails, that is the
// reason of every hold, whatever full syncs bring meanwhile; it is none itself.
func QueueHoldsStops(q *api.QueueRead, now time.Time) string {
	why := queueHolds(q, now)
	if why != "" && q != nil && q.ReadAt != nil && !q.NeverSynced && q.Failed {
		return "the last queue read failed"
	}
	return why
}

// QueueCompleteAsOf is the time that all of the queue is known from: every
// open run that is read with it, with all its jobs, was read then or later. It
// is the oldest of those reads, not q.ReadAt. nil while a stop would be held at
// now (QueueHoldsStops): something is missing, or that time is too old. It goes
// by GitHub's lists alone: BusyWithoutJob compares them with what the agents see.
func QueueCompleteAsOf(q *api.QueueRead, now time.Time) *time.Time {
	if QueueHoldsStops(q, now) != "" {
		return nil
	}
	return q.Oldest
}

func queueHolds(q *api.QueueRead, now time.Time) string {
	switch {
	case q == nil || q.ReadAt == nil:
		return "the waiting jobs were never read from GitHub"
	case q.NeverSynced:
		return "no full GitHub sync has succeeded yet with this credential"
	case q.Stale || QueueStale(q, now):
		return "the last read of the waiting jobs is too old"
	case q.RunsUnread > 0:
		return "the jobs of some open runs are not read yet"
	case q.ListCapped:
		return "a repository's list of open runs is not read in full"
	case q.Oldest == nil || ReadTooOld(*q.Oldest, now, QueueStaleAfter):
		return "the jobs of an open run, or a repository's list of open runs, were read too long ago"
	}
	return ""
}

// setQueueStale computes both marks of q at now.
func setQueueStale(q *api.QueueRead, now time.Time) {
	q.Stale = QueueStale(q, now)
	q.DisplayStale = q.Failed || q.ReadAt == nil || q.NeverSynced || ReadTooOld(*q.ReadAt, now, QueueDisplayStaleAfter)
}

// LongWait: a wait over this is confirmed by one more read of its run before
// it counts in a sample, a warning or a decision.
const LongWait = 5 * time.Minute

const stateQueueRead = "github_queue"

// stateQueueLists is what the open runs are known from (queueLists).
const stateQueueLists = "github_queue_lists"

type queueLists struct {
	// NeverSynced: the credential is new, and no full sync has succeeded.
	NeverSynced bool `json:"never_synced,omitempty"`
	// ReadAt is, per watched repository, when the last list of its open runs
	// that was read in full began, in Unix seconds; 0 when the one after it
	// was cut. nil: by a server that did not record them.
	ReadAt map[string]int64 `json:"read_at"`
}

// QueueNewCredential notes that polling goes on with another credential:
// nothing acts on the queue until a full sync has succeeded with it. What the
// other one's reads left out says nothing of this one's, nor does its pause.
func (s *Store) QueueNewCredential(ctx context.Context) error {
	q, err := s.QueueRead(ctx)
	if err != nil {
		return err
	}
	if err := s.PutState(ctx, stateQueueLists, queueLists{NeverSynced: true, ReadAt: map[string]int64{}}); err != nil {
		return err
	}
	// The pause goes last: its end is logged only when nothing failed.
	if q.IncompleteSince == nil && q.PauseReason == "" {
		return nil
	}
	q.IncompleteSince, q.PauseReason, q.PausedUntil, q.PausedSince = nil, "", nil, nil
	return s.SaveQueueRead(ctx, q)
}

// SaveQueueLists notes which lists of open runs a read that began at readAt
// got: read in full, and cut. full: a full sync succeeded, so never_synced is
// over. It reads none of these lists: it lists new runs only, and an old one
// that was started again is in the fast read's lists alone. Only the poll loop
// writes them.
func (s *Store) SaveQueueLists(ctx context.Context, readAt time.Time, full bool, read, cut []string) error {
	var l queueLists
	if _, err := s.GetState(ctx, stateQueueLists, &l); err != nil {
		return err
	}
	watched, err := s.watchedRepos(ctx)
	if err != nil {
		return err
	}
	l.forgetAhead(s.now().Add(ClockSlack).Unix())
	next := map[string]int64{}
	for _, r := range watched {
		if at, ok := l.ReadAt[r]; ok {
			next[r] = at
		}
		switch {
		case slices.Contains(cut, r):
			next[r] = 0
		case slices.Contains(read, r):
			next[r] = max(next[r], readAt.Unix())
		}
	}
	return s.PutState(ctx, stateQueueLists, queueLists{NeverSynced: l.NeverSynced && !full, ReadAt: next})
}

func (s *Store) watchedRepos(ctx context.Context) ([]string, error) {
	var repos []string
	_, err := s.GetSetting(ctx, SettingWatchedRepos, &repos)
	return CanonicalJobRepos(repos), err
}

// QueueRead is the state of the queue read, all but its times and errors as
// of now. JobGitHubStatus gives it with a full sync that no queue read
// recorded (GitHubStatus.Queue): read that one to decide.
func (s *Store) QueueRead(ctx context.Context) (api.QueueRead, error) {
	var status api.GitHubStatus
	if _, err := s.GetState(ctx, "github_status", &status); err != nil {
		return api.QueueRead{}, err
	}
	return s.queueRead(ctx, status.LastSuccessAt)
}

func (s *Store) queueRead(ctx context.Context, lastSuccess *time.Time) (api.QueueRead, error) {
	var q api.QueueRead
	if _, err := s.GetState(ctx, stateQueueRead, &q); err != nil {
		return q, err
	}
	var l queueLists
	if _, err := s.GetState(ctx, stateQueueLists, &l); err != nil {
		return q, err
	}
	q.NeverSynced = l.NeverSynced || lastSuccess == nil
	watched, err := s.watchedRepos(ctx)
	if err != nil {
		return q, err
	}
	if l.ReadAt != nil && q.ReadAt != nil {
		q.ListCapped = slices.ContainsFunc(watched, func(r string) bool {
			at, ok := l.ReadAt[r]
			return !ok || q.ReadAt.Unix()-at > int64(QueueStaleAfter/time.Second)
		})
	}
	if l.ReadAt != nil && len(watched) > 0 {
		oldest, err := s.oldestJobsRead(ctx, watched)
		if err != nil {
			return q, err
		}
		for _, r := range watched {
			oldest = min(oldest, l.ReadAt[r])
		}
		at := Time(oldest)
		q.Oldest = &at
	}
	unread, err := s.UnreadRuns(ctx)
	q.RunsUnread = len(unread)
	setQueueStale(&q, s.now())
	return q, err
}

// oldestJobsRead is when the jobs of the watched repositories' open runs were
// read, the longest ago: 0 when one never was, math.MaxInt64 with none open.
func (s *Store) oldestJobsRead(ctx context.Context, watched []string) (int64, error) {
	var args []any
	for _, r := range watched {
		args = append(args, r)
	}
	var oldest sql.NullInt64
	err := s.DB.QueryRowContext(ctx, `SELECT MIN(COALESCE(jobs_read_at,0)) FROM runs
		WHERE `+runOpen+` AND conclusion<>'gone' AND `+runInQueue(s.now())+`
		AND repo IN (`+strings.TrimSuffix(strings.Repeat("?,", len(watched)), ",")+`)`, args...).Scan(&oldest)
	if !oldest.Valid {
		return math.MaxInt64, err
	}
	return oldest.Int64, err
}

// SaveQueueRead stores the times and errors of the queue read. What QueueRead
// computes is never stored.
func (s *Store) SaveQueueRead(ctx context.Context, q api.QueueRead) error {
	q.Stale, q.DisplayStale, q.NeverSynced, q.ListCapped, q.RunsUnread = false, false, false, false, 0
	return s.PutState(ctx, stateQueueRead, q)
}

// QueueHorizon is how long ago a run may have been created, started again or
// changed to be read with the queue; one in progress is read for longer
// (runInQueue).
const QueueHorizon = 72 * time.Hour

// runOpenedAt is when a run's current attempt began: GitHub keeps created_at
// when a run is started again and moves run_started_at (#653). A run that
// GitHub lists as queued for good has neither within QueueHorizon, so it is
// not read again and again.
const runOpenedAt = `MAX(created_at,COALESCE(run_started_at,0))`

// RunLimit is how long GitHub lets a workflow run go on: 35 days.
const RunLimit = 35 * 24 * time.Hour

// runInQueue is the SQL condition for the open runs that are read with the
// queue at now: a run can get a waiting job long after it began (#686).
//   - Its current attempt began within QueueHorizon.
//   - GitHub changed it within QueueHorizon (updated_at). GitHub moves it
//     when a job of the run starts, and often when one is queued: the job
//     after a long job then shows as a queued run with a new updated_at.
//   - A read saw it let go within QueueHorizon (released_at): GitHub may move
//     nothing when an approval comes after days.
//   - It is in progress and began within RunLimit: GitHub does not move
//     updated_at for every job that is queued, and the run may stay in
//     progress while the next job waits.
//
// A run that GitHub lists as queued for good, or holds for days, is none of
// these, except for QueueHorizon after GitHub touches it, as it does with such
// runs in bulk.
func runInQueue(now time.Time) string {
	from := now.Add(-QueueHorizon).Unix()
	return fmt.Sprintf(`(%s>=%d OR updated_at>=%d OR released_at>=%d OR (status='in_progress' AND %s>=%d))`,
		runOpenedAt, from, from, from, runOpenedAt, now.Add(-RunLimit).Unix())
}

// UnreadRun is an open run whose jobs are not known as of the queue read.
type UnreadRun struct {
	ID             int64
	Repo, Workflow string
	// Since is when its jobs were last read, or when its current attempt
	// began or a read saw it let go if that is later or they never were.
	Since time.Time
}

const runUnread = `(jobs_synced_updated_at IS NOT updated_at OR jobs_synced_attempt IS NOT run_attempt)`

// UnreadRuns lists the unread runs of the watched repositories, the longest
// unread first: those not read at their updated_at and attempt, those whose
// jobs GitHub has not created yet (RunWithoutJobs), and those read
// over QueueStaleAfter before the queue was, or in the future. GitHub does not promise that
// updated_at moves when a job is queued, so the jobs of the latter are not
// known either, whatever confirmed them since.
func (s *Store) UnreadRuns(ctx context.Context) ([]UnreadRun, error) {
	watched, err := s.watchedRepos(ctx)
	if err != nil || len(watched) == 0 {
		return nil, err
	}
	var q api.QueueRead
	if _, err := s.GetState(ctx, stateQueueRead, &q); err != nil {
		return nil, err
	}
	readSince := int64(0) // never read: the first rule alone
	if q.ReadAt != nil {
		readSince = q.ReadAt.Add(-QueueStaleAfter).Unix()
	}
	args := []any{readSince, s.now().Add(ClockSlack).Unix()}
	for _, r := range watched {
		args = append(args, r)
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT id,repo,workflow_name,MAX(COALESCE(jobs_read_at,0),COALESCE(released_at,0),`+runOpenedAt+`) AS since
		FROM runs WHERE `+runOpen+` AND conclusion<>'gone' AND `+runInQueue(s.now())+` AND (`+runUnread+` OR COALESCE(jobs_read_at,0)<? OR jobs_read_at>?)
		AND repo IN (`+strings.TrimSuffix(strings.Repeat("?,", len(watched)), ",")+`) ORDER BY since,id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UnreadRun
	for rows.Next() {
		var r UnreadRun
		var since int64
		if err := rows.Scan(&r.ID, &r.Repo, &r.Workflow, &since); err != nil {
			return nil, err
		}
		r.Since = Time(since)
		out = append(out, r)
	}
	return out, rows.Err()
}

// MarkRunUnread makes an open run count as unread: GitHub did not give its
// jobs, so what is stored of them says nothing of now.
func (s *Store) MarkRunUnread(ctx context.Context, repo string, runID int64) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE runs SET jobs_synced_updated_at=NULL WHERE id=? AND repo=? AND status<>'completed'`, runID, strings.ToLower(repo))
	return err
}

// QueueRun is an open run as the store has it, for the fast queue read.
type QueueRun struct {
	Run github.Run
	// Waiting: one of its stored jobs has not started. Unread: its jobs were
	// not read at the run's updated_at and attempt, or are still to come.
	Waiting, Unread bool
	// JobsReadAt is when GitHub was last asked for its jobs; zero: never.
	JobsReadAt time.Time
}

// queueRunsSQL is QueueRuns' query for one repository. It goes by the status:
// open runs are few, and a repository's stored runs only become more (41 ms
// at 100,000 runs by runs_by_repo_created, which SQLite takes by itself).
// runs_by_status is in the first schema, so every database has it.
func queueRunsSQL(now time.Time) string {
	return `SELECT id,workflow_name,event,head_branch,head_sha,status,conclusion,run_attempt,created_at,updated_at,
		EXISTS (SELECT 1 FROM jobs j WHERE j.run_id=runs.id AND j.status IN ('queued','waiting','pending','requested')),
		` + runUnread + `,COALESCE(jobs_read_at,0),COALESCE(run_started_at,0)
		FROM runs INDEXED BY runs_by_status WHERE repo=? AND ` + runOpen + ` AND conclusion<>'gone' AND ` + runInQueue(now) + `
		ORDER BY created_at DESC,id DESC`
}

// QueueRuns lists repo's stored runs that are open (runOpen) and are read with
// the queue at now (runInQueue), newest first.
func (s *Store) QueueRuns(ctx context.Context, repo string, now time.Time) ([]QueueRun, error) {
	rows, err := s.DB.QueryContext(ctx, queueRunsSQL(now), strings.ToLower(repo))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QueueRun
	for rows.Next() {
		var q QueueRun
		var created, updated, read, started int64
		if err := rows.Scan(&q.Run.ID, &q.Run.Name, &q.Run.Event, &q.Run.Branch, &q.Run.SHA, &q.Run.Status, &q.Run.Conclusion,
			&q.Run.Attempt, &created, &updated, &q.Waiting, &q.Unread, &read, &started); err != nil {
			return nil, err
		}
		if started > 0 {
			at := Time(started)
			q.Run.Started = &at
		}
		if q.Run.Created, q.Run.Updated = Time(created), Time(updated); read > 0 {
			q.JobsReadAt = Time(read)
		}
		out = append(out, q)
	}
	return out, rows.Err()
}

// RepoRun is a stored run and its repository.
type RepoRun struct {
	Repo string
	Run  github.Run
}

// LongWaitRuns lists, oldest job first and at most limit, the runs with a
// queued job that waits since before waitsBefore and that no read since readSince saw.
// Nothing waits in a run that finished since its jobs were read (endedUnread).
// A run that is held for long counts too, also one runInQueue leaves out.
func (s *Store) LongWaitRuns(ctx context.Context, from, waitsBefore, readSince time.Time, limit int) ([]RepoRun, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT r.repo,r.id,r.workflow_name,r.event,r.head_branch,r.head_sha,r.status,r.conclusion,r.run_attempt,r.created_at,r.updated_at
		FROM runs r JOIN (SELECT run_id, MIN(`+waitsSince("")+`) AS oldest FROM jobs
			WHERE status='queued' AND `+openSince("", from)+` AND `+waitsSince("")+`<? AND COALESCE(synced_at,0)<? GROUP BY run_id) j ON j.run_id=r.id
		WHERE r.conclusion<>'gone' AND NOT (r.status='completed' AND r.jobs_synced_updated_at IS NULL) ORDER BY j.oldest,r.id LIMIT ?`, waitsBefore.Unix(), readSince.Unix(), limit)
	if err != nil {
		return nil, err
	}
	return scanRepoRuns(rows)
}

func scanRepoRuns(rows *sql.Rows) ([]RepoRun, error) {
	defer rows.Close()
	var out []RepoRun
	for rows.Next() {
		var l RepoRun
		var created, updated int64
		if err := rows.Scan(&l.Repo, &l.Run.ID, &l.Run.Name, &l.Run.Event, &l.Run.Branch, &l.Run.SHA, &l.Run.Status, &l.Run.Conclusion,
			&l.Run.Attempt, &created, &updated); err != nil {
			return nil, err
		}
		l.Run.Created, l.Run.Updated = Time(created), Time(updated)
		out = append(out, l)
	}
	return out, rows.Err()
}

// EndedRuns lists, the one that ended first first and at most limit (all when it
// is negative), the finished
// runs of repos with an open job left whose jobs were not read since
// (endedUnread). One whose read failed is left to the full sync, which retries it.
func (s *Store) EndedRuns(ctx context.Context, repos []string, limit int) ([]RepoRun, error) {
	if len(repos) == 0 {
		return nil, nil
	}
	var args []any
	for _, r := range repos {
		args = append(args, strings.ToLower(r))
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT repo,id,workflow_name,event,head_branch,head_sha,status,conclusion,run_attempt,created_at,updated_at
		FROM runs WHERE id IN (SELECT j.run_id FROM jobs j WHERE `+jobActive+` AND `+endedUnread("j")+`)
		AND repo IN (`+strings.TrimSuffix(strings.Repeat("?,", len(repos)), ",")+`)
		AND NOT EXISTS (SELECT 1 FROM state WHERE key='github_run_failures/'||runs.id)
		ORDER BY updated_at,id LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	return scanRepoRuns(rows)
}

// JobFirstSeen is when a read first saw job id waiting for a runner and first
// saw it started; nil where none did.
func (s *Store) JobFirstSeen(ctx context.Context, id int64) (waiting, started *time.Time, err error) {
	var w, st sql.NullInt64
	err = s.DB.QueryRowContext(ctx, `SELECT first_waiting_at,first_started_seen_at FROM jobs WHERE id=?`, id).Scan(&w, &st)
	return NullTime(w), NullTime(st), err
}

// pollInterval is the poll interval in Settings, in seconds.
func (s *Store) pollInterval(ctx context.Context) (int, error) {
	interval := 60
	_, err := s.GetSetting(ctx, SettingPollIntervalS, &interval)
	return interval, err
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
