package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/provider"
)

type JobQuery struct {
	Repo, Workflow, Name, Machine, RanOn, Status, Conclusion, Branch string
	Event                                                            string
	Provider                                                         string    // api.Provider*; classified on read
	StartedFrom, StartedTo                                           time.Time // bounds and ordering for machine history
	From, To, CursorTime                                             time.Time
	CursorID                                                         int64
	Limit                                                            int
	ActiveOnly, CompletedNewestFirst                                 bool
	ID                                                               int64 // one job by GitHub id
	// Repos, when set, keeps jobs of these repos only (the project filter,
	// SPEC §7.1); canonical lower-case names.
	Repos []string
	// OutsideRunningAfter, when set, keeps only jobs that ran outside the
	// fleet (hosted or other), started, and did not complete at or before
	// it: the only ones the Overview's outside-the-fleet series can use
	// from before its window (issue #189).
	OutsideRunningAfter time.Time
	// RunningAfter, when set, keeps only jobs that started and did not
	// complete at or before it: with To before a window, the jobs created
	// earlier that were still running when it opened or started in it.
	RunningAfter time.Time
	// WaitEndedFrom, when set, keeps only jobs that a runner took, or that
	// were cancelled, at or after it: a superset of the waits that ended
	// since, for Store.Waits to narrow.
	WaitEndedFrom time.Time
	// IncludeCopies keeps re-run copies (api.Job.Copied): for the Jobs list
	// and lookups of one job only. Every statistic reads without them
	// (SPEC.md §6 "Re-run copies").
	IncludeCopies bool
	// IncludeSkipped keeps skipped jobs: for the page of one job only, which
	// an open page asks for again after GitHub skipped the job.
	IncludeSkipped bool
	// Open, when set, keeps the jobs of one count of OpenJobTotals, by its
	// rule: api.JobsRunning or api.JobsLikelyDone. Never a re-run copy.
	Open string
	// LetGo adds the jobs created before From that were let go in the period
	// (SPEC.md §3.1 "Released"), for the lists of jobs. The statistics read by
	// creation; a filter on open jobs always has them.
	LetGo bool
}

// openOnly: the filters leave open jobs only.
func (q JobQuery) openOnly() bool {
	return q.ActiveOnly || q.Open != "" || JobNotStarted(q.Status) || q.Status == "in_progress"
}

type JobRecord struct {
	api.Job
	OS string
	// ForkPR: the job's run is a pull request from a fork (false when
	// unknown). Not in api.Job: the MCP tools and api.JobDetail say it.
	ForkPR bool
	// AskedOwn: a job that never started may have asked for one of the
	// operator's own runners (provider.MayAskOwn; Store.Waits adds those a
	// fleet runner's labels match). Read by Wait.
	AskedOwn bool
	// Superseded: a job cancelled before a runner took it, whose run a newer
	// one replaced (supersededJob). False on every other job.
	Superseded bool
	// EarlierRead: an open job that counts as confirmed, but was last read by
	// a sync before the last one: its run waits its turn (freshness).
	EarlierRead bool
	// JobsReadAt, on an open job: when GitHub was last asked for it. Earlier
	// than ConfirmedAt when its unchanged run confirmed it without a request
	// (ConfirmUnchangedRunJobs). nil: never read.
	JobsReadAt *time.Time
	// LabelsUnread: GitHub's answer for the job had no labels field, so an
	// empty Labels does not mean that the job names none.
	LabelsUnread bool
}

// QueryJobs lists jobs. A Provider filter other than the fleet, and a RanOn
// of own-no-agent or other, are applied after classification, so pages are
// read until Limit jobs match.
func (s *Store) QueryJobs(ctx context.Context, q JobQuery) ([]JobRecord, error) {
	rules, err := s.ProviderRules(ctx)
	if err != nil {
		return nil, err
	}
	fresh, err := s.jobFreshness(ctx)
	if err != nil {
		return nil, err
	}
	classified := q.RanOn == api.RanOnOwnNoAgent || q.RanOn == api.RanOnOther
	switch {
	case q.Provider == "" && !classified:
		return queryJobs(ctx, s.DB, q, rules, fresh, false)
	case q.Provider == api.ProviderFleet:
		if q.RanOn != "" && q.RanOn != api.RanOnFleet {
			return []JobRecord{}, nil
		}
		q.RanOn = api.RanOnFleet
		return queryJobs(ctx, s.DB, q, rules, fresh, false)
	}
	want, ranOn, limit := q.Provider, q.RanOn, q.Limit
	if ranOn == api.RanOnOwnNoAgent {
		// Not in the database: "other" rows, and "hosted" ones a rule names.
		// RanOnOther stays: every such job is stored as "other".
		q.RanOn = ""
	}
	out := make([]JobRecord, 0)
	if q.CompletedNewestFirst {
		q.Limit = 0 // cursor paging follows created_at only
	} else if limit > 0 {
		q.Limit = max(limit*4, 200)
	}
	for {
		page, err := queryJobs(ctx, s.DB, q, rules, fresh, true)
		if err != nil {
			return nil, err
		}
		for _, job := range page {
			if (want == "" || job.Provider == want) && (ranOn == "" || job.RanOn == ranOn) {
				out = append(out, job)
				if limit > 0 && len(out) == limit {
					return out, nil
				}
			}
		}
		if q.Limit == 0 || len(page) < q.Limit {
			return out, nil
		}
		last := page[len(page)-1]
		q.CursorTime, q.CursorID = last.CreatedAt, last.ID
	}
}

// jobActive: the job has not completed.
const jobActive = "j.status IN ('in_progress','queued','waiting','pending','requested')"

// waitsSince in SQL is api.Job.WaitsSince.
func waitsSince(prefix string) string {
	return "COALESCE(" + prefix + "released_at," + prefix + "created_at)"
}

// openSince in SQL: the open job was created at from or later, or let go then
// (#686). No index has both: read it by jobs_by_status, open jobs are few.
func openSince(prefix string, from time.Time) string {
	t := strconv.FormatInt(Unix(from), 10)
	return "(" + prefix + "created_at>=" + t + " OR " + prefix + "released_at>=" + t + ")"
}

const jobsNotSkipped = "j.conclusion<>'skipped'"

// notCopied is the SQL side of api.Job.Copied, negated: a re-run copy is a
// finished job GitHub copied into a later attempt (run_attempt > 1), keeping
// the original's start, so it started before it was created (SPEC.md §6
// "Re-run copies"). prefix is the table alias with its dot ("j."), or "".
func notCopied(prefix string) string {
	return "(" + prefix + "run_attempt<=1 OR " + prefix + "started_at IS NULL OR " + prefix + "started_at>=" + prefix + "created_at)"
}

// countedJob is the statistics population in SQL, the same rule as
// api.Job.Counted: not skipped and not a re-run copy. Every minute, count,
// duration and queue statistic reads its jobs through it (or QueryJobs,
// which applies it unless IncludeCopies).
func countedJob(prefix string) string {
	return prefix + "conclusion<>'skipped' AND " + notCopied(prefix)
}

// startedJob is api.Job.NeverStarted in SQL, negated: every query that reads
// started_at as a start needs it, or a job cancelled while it waited counts
// as started the moment it was created.
func startedJob(prefix string) string {
	return "NOT (" + prefix + "status='completed' AND COALESCE(" + prefix + "runner_id,0)=0 AND " + prefix + "runner_name='')"
}

// isCopy is api.Job.Copied from a job's row: a later attempt that started
// before it was created. A first attempt is never a copy.
func isCopy(attempt int, created int64, started sql.NullInt64) bool {
	return attempt > 1 && started.Valid && started.Int64 < created
}

const jobStartWindow = " AND j.started_at>=? AND j.started_at<=?"

type jobReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func queryJobs(ctx context.Context, db jobReader, q JobQuery, rules []api.ProviderRule, fresh freshness, outside bool) ([]JobRecord, error) {
	out, err := []JobRecord{}, error(nil)
	letGoToo := q.LetGo && !q.From.IsZero() && !q.openOnly() && !q.CompletedNewestFirst && q.StartedFrom.IsZero()
	// A page that goes on from a job let go has read all the others.
	if !letGoToo || q.CursorTime.IsZero() || !q.CursorTime.Before(q.From.Truncate(time.Second)) {
		out, err = queryJobRows(ctx, db, q, rules, fresh, outside, false)
	}
	if err != nil || !letGoToo || q.Limit > 0 && len(out) >= q.Limit {
		return out, err
	}
	// Those let go in the period were created before it, so they come after all
	// the others: a page and its cursor go on into them, each part by its index.
	if q.Limit > 0 {
		q.Limit -= len(out)
	}
	letGo, err := queryJobRows(ctx, db, q, rules, fresh, outside, true)
	return append(out, letGo...), err
}

// queryJobRows is one query of queryJobs: the jobs created in the period, or
// with letGo those created before it and let go in it.
func queryJobRows(ctx context.Context, db jobReader, q JobQuery, rules []api.ProviderRule, fresh freshness, outside, letGo bool) ([]JobRecord, error) {
	query := `SELECT ` + jobCols(fresh) + ` FROM jobs j`
	if q.Machine != "" && !q.StartedFrom.IsZero() {
		query += " INDEXED BY jobs_by_machine"
	} else if letGo {
		query += " INDEXED BY jobs_by_released"
	} else if !q.From.IsZero() && q.openOnly() {
		query += " INDEXED BY jobs_by_status"
	} else if !q.From.IsZero() && (q.Machine != "" || q.Status != "" || q.CompletedNewestFirst) {
		query += " INDEXED BY jobs_by_created"
	}
	query += " LEFT JOIN machines m ON j.machine_id=m.id WHERE "
	if q.IncludeSkipped {
		query += "1"
	} else {
		query += jobsNotSkipped
	}
	if !q.IncludeCopies {
		query += " AND " + notCopied("j.")
	}
	var args []any
	for _, filter := range []struct{ column, value string }{
		{"repo", strings.ToLower(q.Repo)}, {"workflow_name", q.Workflow}, {"name", q.Name}, {"machine_id", q.Machine},
		{"ran_on", q.RanOn}, {"status", q.Status}, {"conclusion", q.Conclusion}, {"head_branch", q.Branch},
		{"event", q.Event},
	} {
		if filter.value != "" {
			query += " AND j." + filter.column + "=?"
			args = append(args, filter.value)
		}
	}
	if q.ID > 0 {
		query += " AND j.id=?"
		args = append(args, q.ID)
	}
	if len(q.Repos) > 0 {
		query += " AND j.repo IN (" + strings.TrimSuffix(strings.Repeat("?,", len(q.Repos)), ",") + ")"
		for _, r := range q.Repos {
			args = append(args, strings.ToLower(r))
		}
	}
	if letGo {
		query += " AND j.released_at>=? AND j.created_at<?"
		args = append(args, q.From.Unix(), q.From.Unix())
		if !q.To.IsZero() {
			query += " AND j.released_at<=?"
			args = append(args, q.To.Unix())
		}
	} else if q.openOnly() && !q.From.IsZero() {
		query += " AND " + openSince("j.", q.From)
		if q.LetGo && !q.To.IsZero() { // in the period, not after it
			query += " AND (j.created_at>=? OR j.released_at<=?)"
			args = append(args, q.From.Unix(), q.To.Unix())
		}
	} else if !q.From.IsZero() {
		query += " AND j.created_at>=?"
		args = append(args, q.From.Unix())
	}
	if !q.To.IsZero() {
		query += " AND j.created_at<=?"
		args = append(args, q.To.Unix())
	}
	if !q.StartedFrom.IsZero() {
		query += jobStartWindow
		args = append(args, q.StartedFrom.Unix(), q.StartedTo.Unix())
	}
	if !q.CursorTime.IsZero() {
		query += " AND (j.created_at,j.id)<(?,?)"
		args = append(args, q.CursorTime.Unix(), q.CursorID)
	}
	if outside {
		query += " AND j.ran_on IN ('hosted','other')"
	}
	if !q.OutsideRunningAfter.IsZero() {
		query += " AND j.ran_on IN ('hosted','other') AND j.started_at IS NOT NULL AND (j.completed_at IS NULL OR j.completed_at>?)"
		args = append(args, q.OutsideRunningAfter.Unix())
	}
	if !q.RunningAfter.IsZero() {
		query += " AND j.started_at IS NOT NULL AND (j.completed_at IS NULL OR j.completed_at>?)"
		args = append(args, q.RunningAfter.Unix())
	}
	if !q.WaitEndedFrom.IsZero() {
		query += " AND (j.started_at>=? OR (j.status='completed' AND j.conclusion='cancelled' AND j.completed_at>=?))"
		args = append(args, q.WaitEndedFrom.Unix(), q.WaitEndedFrom.Unix())
	}
	if q.ActiveOnly {
		query += " AND " + jobActive
	}
	switch q.Open {
	case api.JobsRunning:
		query += " AND j.status='in_progress' AND " + notCopied("j.") + " AND " + fresh.known("j") + " AND " + probablyFinishedAt(fresh.now) + " IS NULL"
	case api.JobsLikelyDone:
		query += " AND j.status='in_progress' AND " + notCopied("j.") + " AND " + probablyFinishedAt(fresh.now) + " IS NOT NULL"
	}
	if q.CompletedNewestFirst {
		query += " AND j.status='completed' AND j.completed_at IS NOT NULL ORDER BY j.completed_at DESC,j.id DESC"
	} else if !q.StartedFrom.IsZero() {
		query += " ORDER BY j.started_at DESC,j.id DESC"
	} else {
		query += " ORDER BY j.created_at DESC,j.id DESC"
	}
	if q.Limit > 0 {
		query += " LIMIT ?"
		args = append(args, q.Limit)
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]JobRecord, 0)
	for rows.Next() {
		item, err := scanJob(rows, rules, fresh)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// RunActor is the login GitHub names for a run, of a re-run who started it
// first; "" when the run or its actor is not known.
func (s *Store) RunActor(ctx context.Context, runID int64) (string, error) {
	var actor string
	err := s.DB.QueryRowContext(ctx, `SELECT actor FROM runs WHERE id=?`, runID).Scan(&actor)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return actor, err
}

// OpenJobTotals counts the open jobs created or let go in [from, to] in the database:
// all that QueryJobs would list with ActiveOnly and no Limit, split by the
// rule scanJob marks them with (confirmed, or last known while stale).
func (s *Store) OpenJobTotals(ctx context.Context, from, to time.Time, repos ...string) (api.OpenTotals, error) {
	var out api.OpenTotals
	fresh, err := s.jobFreshness(ctx)
	if err != nil {
		return out, err
	}
	// A probably finished job is in no other count.
	args := []any{Unix(fresh.now.Add(-OnlineAfter))} // CurrentSQL's cutoff
	counts := `SELECT COUNT(*),
		COUNT(CASE WHEN known AND status NOT IN ('in_progress','pending') THEN 1 END),
		COUNT(CASE WHEN known AND status='queued' THEN 1 END),
		COUNT(CASE WHEN known AND status='pending' THEN 1 END),
		MIN(CASE WHEN known AND status NOT IN ('in_progress','pending') THEN waits_since END),
		COUNT(CASE WHEN known AND NOT finished AND status='in_progress' THEN 1 END),
		COUNT(CASE WHEN known AND NOT finished AND status='in_progress' AND ran_on='` + api.RanOnFleet + `' THEN 1 END),
		COUNT(CASE WHEN known AND NOT finished AND status='in_progress' AND ran_on='` + api.RanOnFleet + `' AND serving THEN 1 END),
		COUNT(CASE WHEN finished THEN 1 END),
		COUNT(CASE WHEN earlier AND status NOT IN ('in_progress','pending') THEN 1 END),
		MIN(CASE WHEN earlier AND status NOT IN ('in_progress','pending') THEN synced_at END),
		COUNT(CASE WHEN earlier AND NOT finished AND status='in_progress' THEN 1 END),
		MIN(CASE WHEN earlier AND NOT finished AND status='in_progress' THEN synced_at END)`
	// On a serving machine, and not on a runner whose listener is down: no count
	// of busy runners has that one. A job no known runner matches stays in.
	serving := `EXISTS(SELECT 1 FROM machines m WHERE m.id=j.machine_id AND m.revoked_at IS NULL AND ` + CurrentSQL + ` AND NOT ` + drainHoldsSQL + `
		AND COALESCE((SELECT MAX(k.listener) FROM runners k WHERE k.machine_id=m.id AND ` + runnerOfJob("k") + `),1)) AS serving,`
	query := `j.status,j.created_at,j.ran_on,j.runner_name,j.runner_group_name,j.labels_json,j.synced_at,` + waitsSince("j.") + ` AS waits_since,` +
		fresh.known("j") + ` AS known,` + fresh.earlier("j") + ` AS earlier,` + probablyFinishedAt(fresh.now) + ` IS NOT NULL AS finished FROM jobs j INDEXED BY jobs_by_status
		WHERE ` + jobsNotSkipped + " AND " + notCopied("j.") + " AND " + jobActive + " AND " + openSince("j.", from) + " AND j.created_at<=?"
	args = append(args, to.Unix())
	if len(repos) > 0 {
		query += " AND j.repo IN (" + strings.TrimSuffix(strings.Repeat("?,", len(repos)), ",") + ")"
		for _, r := range repos {
			args = append(args, strings.ToLower(r))
		}
	}
	var oldest, waitingRead, runningRead sql.NullInt64
	var waitingEarlier, runningEarlier int
	if err := s.DB.QueryRowContext(ctx, counts+" FROM (SELECT "+serving+query+")", args...).Scan(&out.Total, &out.Waiting, &out.Queued, &out.Pending, &oldest, &out.Running, &out.RunningFleet, &out.RunningServing, &out.ProbablyFinished,
		&waitingEarlier, &waitingRead, &runningEarlier, &runningRead); err != nil {
		return out, err
	}
	out.WaitingEarlierRead, out.RunningEarlierRead = earlierRead(waitingEarlier, waitingRead), earlierRead(runningEarlier, runningRead)
	out.OldestCreatedAt = NullTime(oldest)
	out.Unconfirmed = out.Total - out.Waiting - out.Pending - out.Running - out.ProbablyFinished
	own, err := s.runningOwnNoAgent(ctx, query, args[1:])
	// The two reads are not one snapshot: never more than the first one saw.
	out.RunningOwnNoAgent = min(own, out.Running-out.RunningFleet)
	return out, err
}

// runningOwnNoAgent counts OpenJobTotals' running jobs on the operator's own
// runners without an agent, which only the classifier can tell from other
// runners the database holds as "other". jobs is its subquery after SELECT,
// still open.
func (s *Store) runningOwnNoAgent(ctx context.Context, jobs string, args []any) (int, error) {
	rules, err := s.ProviderRules(ctx)
	if err != nil {
		return 0, err
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT ran_on,labels_json,runner_name,runner_group_name FROM (SELECT `+jobs+
		`) WHERE known AND NOT finished AND status='in_progress' AND ran_on IN ('hosted','other')`, args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var ranOn, raw, name, group string
		var labels []string
		if err := rows.Scan(&ranOn, &raw, &name, &group); err != nil {
			return 0, err
		}
		if err := json.Unmarshal([]byte(raw), &labels); err != nil {
			return 0, err
		}
		if provider.Classify(ranOn, labels, name, group, rules) == api.ProviderOwnNoAgent {
			n++
		}
	}
	return n, rows.Err()
}

// ProbablyFinishedAfter is how long after a job's start (GitHub's clock) its
// runner must be reported idle (the server's clock) to count as evidence. It
// covers an idle report made before the start but received after it, a worker
// process that has not appeared yet, and small clock differences.
const ProbablyFinishedAfter = 30 * time.Second

// probablyFinishedAt is Job.ProbablyFinishedAt in SQL for job j, NULL without
// evidence (SPEC.md §3.1 "Probably finished"): a runner runs one job at a
// time, so one its agent reported idle after the job started has finished it,
// busy again since or not. The report must also be later than the last time
// GitHub itself showed the job in progress (runs.jobs_read_at, not synced_at:
// confirming an unchanged run reads no job), and the agent must still report
// the runner. Every runner that could be the job's must agree.
func probablyFinishedAt(now time.Time) string {
	after := `j.started_at+` + strconv.Itoa(int(ProbablyFinishedAfter/time.Second))
	return `(CASE WHEN j.status='in_progress' AND j.ran_on='` + api.RanOnFleet + `' AND j.started_at IS NOT NULL THEN (
		SELECT CASE WHEN MIN(COALESCE(k.idle_at,0))>MAX(` + after + `,COALESCE((SELECT r.jobs_read_at FROM runs r WHERE r.id=j.run_id),j.synced_at,0))
			AND MIN(k.last_seen_at)>=` + strconv.FormatInt(Unix(now.Add(-OnlineAfter)), 10) + `
			THEN CASE WHEN MAX(k.idle_since)>j.started_at THEN MAX(k.idle_since) ELSE ` + after + ` END END
		FROM runners k WHERE k.machine_id=j.machine_id AND ` + runnerOfJob("k") + `
	) END)`
}

// runnerOfJob: runner alias a is the one job j is on, by id; by name only where
// one of the two has no id, as a new runner can take an old one's name.
func runnerOfJob(a string) string {
	return `(` + a + `.github_runner_id=j.runner_id OR ((` + a + `.github_runner_id IS NULL OR j.runner_id IS NULL) AND ` + a + `.name<>'' AND ` + a + `.name=j.runner_name)) AND ` + runnerScopeFits(a)
}

// jobCols is what scanJob reads, over jobs j LEFT JOIN machines m.
func jobCols(fresh freshness) string {
	return `j.id,j.run_id,j.run_attempt,j.repo,j.workflow_name,j.name,j.head_branch,j.event,j.head_sha,j.status,
		j.conclusion,j.created_at,j.started_at,j.completed_at,j.runner_id,j.runner_name,j.runner_group_name,
		j.ran_on,COALESCE(j.machine_id,''),COALESCE(m.display_name,''),COALESCE(m.os,''),j.labels_json,j.html_url,
		COALESCE((SELECT r.fork_pr FROM runs r WHERE r.id=j.run_id),0),j.synced_at,` + supersededJob + `,` + probablyFinishedAt(fresh.now) + `,` + fresh.known("j") + `,` + fresh.earlier("j") + `,
		(SELECT r.jobs_read_at FROM runs r WHERE r.id=j.run_id),j.released_at`
}

// supersededJob is JobRecord.Superseded in SQL. GitHub's job record does not
// say why a job was cancelled, so the runs around it do: a run of the same
// repo, branch, workflow name and event, created after the job's own run and
// at most 60 s after the job completed. completed_at, not the run's
// updated_at: a re-run moves that one.
const supersededJob = `CASE WHEN j.status='completed' AND j.conclusion='cancelled' AND COALESCE(j.runner_id,0)=0 AND j.runner_name='' THEN
		EXISTS(SELECT 1 FROM runs mine CROSS JOIN runs newer INDEXED BY runs_by_repo_created
		WHERE mine.id=j.run_id AND mine.head_branch<>'' AND newer.repo=mine.repo
		AND newer.created_at>mine.created_at AND newer.created_at<=j.completed_at+60
		AND newer.head_branch=mine.head_branch AND newer.workflow_name=mine.workflow_name AND newer.event=mine.event) ELSE 0 END`

// UnconfirmedAfter is how long after the last successful GitHub sync the
// poller counts as not syncing: three poll intervals, at least 5 minutes.
func UnconfirmedAfter(pollIntervalS int) time.Duration {
	return max(3*time.Duration(pollIntervalS)*time.Second, 5*time.Minute)
}

// SyncCurrentMax caps GitHubStatus.CurrentUntil: however far apart cycles are
// spaced, open jobs are only last known once the last successful sync is this
// old.
const SyncCurrentMax = 15 * time.Minute

// CapCurrentUntil is until, at most SyncCurrentMax after the last successful
// sync; nil without either.
func CapCurrentUntil(until, lastSuccess *time.Time) *time.Time {
	if until == nil || lastSuccess == nil {
		return nil
	}
	if limit := lastSuccess.Add(SyncCurrentMax); until.After(limit) {
		return &limit
	}
	return until
}

// SyncStale is the one rule for whether open jobs are current or only last
// known (SPEC.md §3.1 "Current or last known"). They are current while GitHub
// is connected, polling is not paused, and the last successful sync is within
// UnconfirmedAfter or, when that cycle was spaced out, still before
// CurrentUntil: the next one is not due yet, and SyncCurrentMax is not over
// (CapCurrentUntil). A pause ends with the next cycle,
// not at its own time.
// pollIntervalS is the one in Settings; the poller may be on a longer one.
func SyncStale(g api.GitHubStatus, now time.Time, pollIntervalS int) bool {
	if !g.Configured || g.Connection == api.GitHubAppReconnectNeeded || g.PauseReason != "" || g.NextRetryAt != nil || g.LastSuccessAt == nil {
		return true
	}
	return now.Sub(*g.LastSuccessAt) > UnconfirmedAfter(max(pollIntervalS, g.PollIntervalS)) &&
		(g.CurrentUntil == nil || now.After(*g.CurrentUntil))
}

// ConfirmedSyncs is how many of the last successful syncs an open job's last
// read may lie back and still confirm it; ConfirmedSyncsMax is how long before
// the last one the first of them may have started. Open runs are re-read in
// turns, so most syncs do not read them all.
const (
	ConfirmedSyncs    = 3
	ConfirmedSyncsMax = time.Hour
)

// ConfirmedFrom is the one bound for whether an open job is confirmed
// (SPEC.md §3.1 "Unconfirmed jobs"): it was read then or later. That is the
// earlier of UnconfirmedAfter ago and the start of the third-last successful
// sync, so three syncs count as they really ran, however far pacing spaced
// them out, within ConfirmedSyncsMax. While g.Stale it is as it was at the
// last successful sync: what counted then stays, last known. Zero without a
// sync: no job is known to be open.
func ConfirmedFrom(g api.GitHubStatus, now time.Time, pollIntervalS int) time.Time {
	if g.LastSuccessAt == nil {
		return time.Time{}
	}
	last := *g.LastSuccessAt
	at := now
	if g.Stale || at.Before(last) {
		at = last
	}
	from, syncs := at.Add(-UnconfirmedAfter(max(pollIntervalS, g.PollIntervalS))), last
	if n := min(len(g.RecentSyncs), ConfirmedSyncs); n > 0 {
		syncs = g.RecentSyncs[n-1]
	}
	if limit := last.Add(-ConfirmedSyncsMax); syncs.Before(limit) {
		syncs = limit
	}
	for _, t := range []time.Time{syncs, last} {
		if t.Before(from) {
			from = t
		}
	}
	return from
}

// freshness is what decides whether an open job is confirmed or last known
// (SPEC.md §3.1), read once per query.
type freshness struct {
	stale         bool
	lastSuccess   time.Time // zero: never synced
	confirmedFrom time.Time // ConfirmedFrom
	now           time.Time
}

func (s *Store) jobFreshness(ctx context.Context) (freshness, error) {
	status, err := s.JobGitHubStatus(ctx)
	if err != nil {
		return freshness{}, err
	}
	interval, err := s.pollInterval(ctx)
	if err != nil {
		return freshness{}, err
	}
	now := s.now()
	f := freshness{stale: status.Stale, now: now, confirmedFrom: ConfirmedFrom(status, now, interval)}
	if status.LastSuccessAt != nil {
		f.lastSuccess = *status.LastSuccessAt
	}
	return f, nil
}

// known in SQL: open job j is confirmed, or last known while stale. It was
// read since confirmedFrom, and its run's jobs were not read since without it:
// GitHub then no longer lists it. Nor has its run
// finished without its jobs being read since (endedUnread): it is over then.
func (f freshness) known(j string) string {
	if f.lastSuccess.IsZero() {
		return "0"
	}
	return `(` + j + `.status<>'completed' AND COALESCE(` + j + `.synced_at>=` + strconv.FormatInt(Unix(f.confirmedFrom), 10) +
		` AND ` + readWithRun(j) + `,0)
		AND NOT ` + endedUnread(j) + `)`
}

// readWithRun in SQL: the last read of the jobs of j's run had j too, or j was
// confirmed since. An open job that such a read leaves out keeps its row and its
// status, but GitHub no longer lists it.
func readWithRun(j string) string {
	return j + `.synced_at>=COALESCE((SELECT r.jobs_read_at FROM runs r WHERE r.id=` + j + `.run_id),0)`
}

// endedUnread in SQL: the run of job j has finished, and its jobs were not read
// since (upsertPollRun clears jobs_synced_updated_at then). The fast queue read
// leaves some to the full sync. An open job of such a run is over, only its end
// is not known yet.
func endedUnread(j string) string {
	return `EXISTS (SELECT 1 FROM runs r WHERE r.id=` + j + `.run_id AND r.status='completed' AND r.jobs_synced_updated_at IS NULL)`
}

// earlier in SQL: j is confirmed by a read before the last successful sync.
// Never while stale: every job is then as of an old sync.
func (f freshness) earlier(j string) string {
	if f.stale || f.lastSuccess.IsZero() {
		return "0"
	}
	return `(` + f.known(j) + ` AND ` + j + `.synced_at<` + strconv.FormatInt(Unix(f.lastSuccess), 10) + `)`
}

// earlierRead is n jobs, the oldest read at at; nil for none.
func earlierRead(n int, at sql.NullInt64) *api.EarlierRead {
	if n == 0 || !at.Valid {
		return nil
	}
	return &api.EarlierRead{Jobs: n, ReadAt: Time(at.Int64)}
}

func scanJob(rows *sql.Rows, rules []api.ProviderRule, fresh freshness) (JobRecord, error) {
	var job JobRecord
	var created int64
	var started, completed, id, synced, finished, jobsRead, released sql.NullInt64
	var labels string
	var open bool
	err := rows.Scan(&job.ID, &job.RunID, &job.RunAttempt, &job.Repo, &job.Workflow, &job.Name, &job.Branch,
		&job.Event, &job.HeadSHA, &job.Status, &job.Conclusion, &created, &started, &completed, &id, &job.RunnerName,
		&job.RunnerGroup, &job.RanOn, &job.MachineID, &job.MachineName, &job.OS, &labels, &job.HTMLURL, &job.ForkPR, &synced, &job.Superseded, &finished, &open, &job.EarlierRead, &jobsRead, &released)
	if err != nil {
		return job, err
	}
	job.CreatedAt, job.StartedAt, job.CompletedAt = Time(created), NullTime(started), NullTime(completed)
	job.Copied = isCopy(job.RunAttempt, created, started)
	if id.Valid {
		job.RunnerID = &id.Int64
	}
	if JobNotStarted(job.Status) && started.Valid {
		// GitHub's started_at = created_at on a waiting job is not a start
		// (rows ingested before v16): no start, no queue time yet.
		started.Valid = false
		job.StartedAt = nil
	}
	job.ReleasedAt = NullTime(released)
	since := job.WaitsSince().Unix() // held before, for an approval or its concurrency group
	if job.NeverStarted() {
		// No runner took it: GitHub's started_at is no start here either. A
		// cancelled one waited until the cancel; one cancelled the second it
		// was created or let go never waited, which is no queue time, not 0.
		// With any other conclusion it may not have asked for a runner at all
		// (a check made through the Checks API), so it has no queue time either.
		started.Valid = false
		job.StartedAt = nil
		if job.Conclusion == "cancelled" && completed.Valid && completed.Int64 > since {
			queue := float64(completed.Int64 - since)
			job.QueueS = &queue
		}
	}
	if started.Valid && started.Int64 >= created {
		// released_at is a read's time on our clock: GitHub's start may be before it.
		queue := float64(max(started.Int64-since, 0))
		job.QueueS = &queue
	}
	if job.Status == "completed" && started.Valid && completed.Valid && completed.Int64 >= started.Int64 {
		duration := float64(completed.Int64 - started.Int64)
		job.DurationS = &duration
	}
	switch job.RanOn {
	case api.RanOnHosted:
		job.MachineName = "GitHub-hosted"
	case api.RanOnOther:
		job.MachineName = "other"
	}
	err = json.Unmarshal([]byte(labels), &job.Labels)
	if err == nil && job.Labels == nil {
		job.Labels, job.LabelsUnread = []string{}, true
	}
	job.Provider = provider.Classify(job.RanOn, job.Labels, job.RunnerName, job.RunnerGroup, rules)
	job.AskedOwn = job.NeverStarted() && provider.MayAskOwn(job.Labels, job.RunnerGroup, rules)
	if job.Provider == api.ProviderOwnNoAgent {
		job.RanOn, job.MachineName = api.RanOnOwnNoAgent, provider.Name(job.Provider)
	}
	if job.Status != "completed" {
		job.ConfirmedAt = NullTime(synced)
		if job.JobsReadAt = job.ConfirmedAt; jobsRead.Valid && synced.Valid && jobsRead.Int64 < synced.Int64 {
			job.JobsReadAt = NullTime(jobsRead)
		}
		job.ProbablyFinishedAt = NullTime(finished)
		job.Unconfirmed, job.LastKnown = fresh.stale || !open, fresh.stale && open && !finished.Valid
	}
	return job, err
}

type JobSample struct {
	MachineID, OS string
	T             time.Time
	CPU           float64
	Online, Busy  *int
}

func (s *Store) JobSamples(ctx context.Context, from, to time.Time) ([]JobSample, error) {
	// Machine by machine, each a primary-key range already in time order:
	// the same rows in the same order (machine id, then time) as one join
	// ORDER BY m.id,s.t, without sorting the window's samples (issue #189).
	machines, err := s.DB.QueryContext(ctx, `SELECT id,os FROM machines WHERE revoked_at IS NULL ORDER BY id`)
	if err != nil {
		return nil, err
	}
	type machine struct{ id, os string }
	var ms []machine
	for machines.Next() {
		var m machine
		if err := machines.Scan(&m.id, &m.os); err != nil {
			machines.Close()
			return nil, err
		}
		ms = append(ms, m)
	}
	machines.Close()
	if err := machines.Err(); err != nil {
		return nil, err
	}
	var samples []JobSample
	// The runner counts point into slabs, not one allocation per sample.
	var slab []int
	for _, m := range ms {
		rows, err := s.DB.QueryContext(ctx, `SELECT t,cpu_pct,runners_online,runners_busy FROM samples
			WHERE machine_id=? AND t BETWEEN ? AND ? ORDER BY t`, m.id, from.Unix(), to.Unix())
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var t int64
			var cpu float64
			var online, busy sql.NullInt64
			if err := rows.Scan(&t, &cpu, &online, &busy); err != nil {
				rows.Close()
				return nil, err
			}
			sample := JobSample{MachineID: m.id, OS: m.os, T: Time(t), CPU: cpu}
			if online.Valid || busy.Valid {
				if cap(slab)-len(slab) < 2 {
					slab = make([]int, 0, 8192)
				}
				if online.Valid {
					slab = append(slab, int(online.Int64))
					sample.Online = &slab[len(slab)-1]
				}
				if busy.Valid {
					slab = append(slab, int(busy.Int64))
					sample.Busy = &slab[len(slab)-1]
				}
			}
			samples = append(samples, sample)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return samples, nil
}

// JobFleetCounts counts machines and runners for the Overview. A machine
// with a drain that holds (drainHoldsSQL) and its runners count as Draining and
// nowhere else, so Total = Online + Offline + Draining + Stopped (SPEC.md §6).
// A drain undone on the machine itself holds nothing: that machine and its
// runners count as what they are. Revoked machines are left out.
func (s *Store) JobFleetCounts(ctx context.Context, now time.Time) (api.Counts, api.Counts, error) {
	cutoff := now.Add(-OnlineAfter).Unix()
	var machines, runners api.Counts
	const serving = `NOT ` + drainHoldsSQL
	// A machine with a stop mark that applies: its runners are held, whatever
	// their services say.
	marked := `(NOT COALESCE(` + CurrentSQL + `, 0) AND ` + stoppedSQL + `)`
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*),COUNT(CASE WHEN `+serving+` AND `+CurrentSQL+` THEN 1 END),
		COUNT(CASE WHEN `+serving+` AND `+CurrentSQL+` AND EXISTS(SELECT 1 FROM runners r WHERE r.machine_id=m.id AND r.listener=1 AND r.busy=1) THEN 1 END),
		COUNT(CASE WHEN NOT (`+serving+`) THEN 1 END),
		COUNT(CASE WHEN `+serving+` AND NOT `+CurrentSQL+` AND `+stoppedSQL+` THEN 1 END)
		FROM machines m WHERE revoked_at IS NULL`, cutoff, cutoff, cutoff).Scan(&machines.Total, &machines.Online, &machines.Busy, &machines.Draining, &machines.Stopped)
	if err != nil {
		return machines, runners, err
	}
	err = s.DB.QueryRowContext(ctx, `SELECT COUNT(*),COUNT(CASE WHEN `+serving+` AND `+CurrentSQL+` AND r.listener=1 THEN 1 END),
		COUNT(CASE WHEN `+serving+` AND `+CurrentSQL+` AND r.listener=1 AND r.busy=1 THEN 1 END),
		COUNT(CASE WHEN NOT (`+serving+`) THEN 1 END),
		COUNT(CASE WHEN `+serving+` AND NOT (`+marked+`) AND `+runnerStoppedSQL+` THEN 1 END),
		COUNT(CASE WHEN `+serving+` AND `+marked+` THEN 1 END)
		FROM runners r JOIN machines m ON m.id=r.machine_id WHERE m.revoked_at IS NULL`, cutoff, cutoff, cutoff, cutoff).
		Scan(&runners.Total, &runners.Online, &runners.Busy, &runners.Draining, &runners.Stopped, &runners.MachineStopped)
	machines.Offline = machines.Total - machines.Online - machines.Draining - machines.Stopped
	runners.Offline = runners.Total - runners.Online - runners.Draining - runners.Stopped - runners.MachineStopped
	return machines, runners, err
}

// JobDrainingMachines returns the machines with a drain that holds, revoked
// ones left out.
func (s *Store) JobDrainingMachines(ctx context.Context) (map[string]bool, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT m.id FROM machines m WHERE m.revoked_at IS NULL AND `+drainHoldsSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func (s *Store) JobMachines(ctx context.Context) ([]api.MachineRef, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id,display_name,os FROM machines WHERE revoked_at IS NULL ORDER BY display_name,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]api.MachineRef, 0)
	for rows.Next() {
		var m api.MachineRef
		if err := rows.Scan(&m.ID, &m.DisplayName, &m.OS); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) JobMergeCount(ctx context.Context, repos []string, from, to time.Time) (int, error) {
	repos = CanonicalJobRepos(repos)
	if len(repos) == 0 {
		return 0, nil
	}
	placeholders := strings.Repeat("?,", len(repos)-1) + "?"
	args := []any{from.Unix(), to.Unix()}
	for _, repo := range repos {
		args = append(args, repo)
	}
	var count int
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM (
	SELECT DISTINCT runs.repo,runs.head_sha,date(runs.created_at,'unixepoch') FROM runs JOIN repos ON repos.full_name=runs.repo
	WHERE runs.event='push' AND runs.head_branch=repos.default_branch AND repos.default_branch<>'' AND runs.head_sha<>''
	AND runs.created_at BETWEEN ? AND ? AND runs.repo IN (`+placeholders+`))`, args...).Scan(&count)
	return count, err
}

type WorkflowAttempt struct {
	Repo, Workflow string
	Seconds        float64
}

// JobWorkflowAttempts groups complete, non-skipped PR job sets at attempt
// granularity, including jobs finishing after the attempt's creation window.
func (s *Store) JobWorkflowAttempts(ctx context.Context, from, to time.Time) ([]WorkflowAttempt, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT j.repo,MAX(j.workflow_name),MAX(j.completed_at)-MIN(j.created_at)
	FROM jobs j WHERE `+countedJob("j.")+`
	AND (j.run_id,j.run_attempt) IN (
		SELECT run_id,run_attempt FROM jobs WHERE created_at BETWEEN ? AND ?
	) GROUP BY j.repo,j.run_id,j.run_attempt
	HAVING COUNT(CASE WHEN j.event IN ('pull_request','pull_request_target') THEN 1 END)>0
	AND COUNT(CASE WHEN j.status='completed' AND j.completed_at IS NOT NULL THEN 1 END)=COUNT(*)
	AND MIN(j.created_at) BETWEEN ? AND ? AND MAX(j.completed_at)>=MIN(j.created_at) AND MAX(j.completed_at)<=?`,
		from.Unix(), to.Unix(), from.Unix(), to.Unix(), to.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WorkflowAttempt
	for rows.Next() {
		var attempt WorkflowAttempt
		if err := rows.Scan(&attempt.Repo, &attempt.Workflow, &attempt.Seconds); err != nil {
			return nil, err
		}
		out = append(out, attempt)
	}
	return out, rows.Err()
}

// JobStarts counts jobs created and started in the window.
func (s *Store) JobStarts(ctx context.Context, from, to time.Time, bucket time.Duration, repos ...string) (map[int]int, error) {
	return s.OverviewJobStarts(ctx, from, from, to, bucket, false, repos...)
}

// JobStartsByTime includes jobs that were already waiting at from.
func (s *Store) JobStartsByTime(ctx context.Context, from, to time.Time, bucket time.Duration, repos ...string) (map[int]int, error) {
	return s.OverviewJobStarts(ctx, from, from, to, bucket, true, repos...)
}

// OverviewJobStarts counts all providers. Custom selections include jobs
// already waiting at from, with the same indexed lookback as Waits.
// Only the grouping uses origin, which may precede from.
func (s *Store) OverviewJobStarts(ctx context.Context, origin, from, to time.Time, bucket time.Duration, custom bool, repos ...string) (map[int]int, error) {
	createdFrom := from
	if custom {
		createdFrom = from.Add(-maxWait)
	}
	filter := ""
	args := []any{origin.Unix(), int64(bucket / time.Second), createdFrom.Unix(), to.Unix(), from.Unix(), to.Unix()}
	if len(repos) > 0 {
		filter = " AND repo IN (" + strings.TrimSuffix(strings.Repeat("?,", len(repos)), ",") + ")"
		for _, r := range repos {
			args = append(args, strings.ToLower(r))
		}
	}
	args = append(args, int(to.Sub(origin)/bucket)+1)
	rows, err := s.DB.QueryContext(ctx, `SELECT (started_at-?)/?, COUNT(*) FROM jobs INDEXED BY jobs_by_created
	WHERE created_at BETWEEN ? AND ? AND started_at BETWEEN ? AND ? AND `+countedJob("")+` AND `+startedJob("")+filter+` GROUP BY 1 LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := make(map[int]int)
	for rows.Next() {
		var i, n int
		if err := rows.Scan(&i, &n); err != nil {
			return nil, err
		}
		counts[i] = n
	}
	return counts, rows.Err()
}

// JobSampleMachines returns the machines that checked in or sent samples in
// [from, to], revoked ones left out: the machines coverage is counted over.
func (s *Store) JobSampleMachines(ctx context.Context, from, to time.Time) ([]string, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT m.id FROM machines m WHERE m.revoked_at IS NULL AND (
	m.last_seen_at BETWEEN ? AND ? OR EXISTS(SELECT 1 FROM samples s WHERE s.machine_id=m.id AND s.t BETWEEN ? AND ?)) ORDER BY m.id`,
		from.Unix(), to.Unix(), from.Unix(), to.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// MachinesServing is the stored evidence for the project filter's "serves a
// repo" (SPEC §7.1): the machines with a runner in GitHub's runner list for
// one of repos, or that ran a job of one since from. A runner's reported
// scope alone is not here: where it is registered is the caller's to say
// (internal/server's registeredRunners). A job counts by when it
// ran (completed, else started, else created), so a job created before from
// that ran after it counts. An older job counts only when it was running at
// the last successful sync, since from: in progress and confirmed then, current
// or last known (SPEC §3.1). A job GitHub stopped confirming, or one marked
// gone (completed, no completion time), doesn't.
// repos are canonical lower-case names.
func (s *Store) MachinesServing(ctx context.Context, repos []string, from time.Time) (map[string]bool, error) {
	out := map[string]bool{}
	if len(repos) == 0 {
		return out, nil
	}
	fresh, err := s.jobFreshness(ctx)
	if err != nil {
		return nil, err
	}
	in := "(" + strings.TrimSuffix(strings.Repeat("?,", len(repos)), ",") + ")"
	args := make([]any, 0, len(repos)*4+4)
	for _, repo := range repos {
		args = append(args, strings.ToLower(repo))
	}
	args = windowsEvidenceArgs(s.now(), args...)
	for range 2 {
		for _, r := range repos {
			args = append(args, strings.ToLower(r))
		}
	}
	args = append(args, from.Unix())
	// GitHub numbers repository runners per repository, so a GitHub runner
	// id names one of this machine's runners only together with the repo
	// (or, for an org runner, its owner) the runner is registered to (#186).
	// An org runner's id can collide with a repo runner's, so where both
	// sides have a name it must match too.
	// Running when last synced, so it ran since from: a paused sync drops no
	// machine.
	running := `0`
	if !fresh.lastSuccess.IsZero() && !fresh.lastSuccess.Before(from) {
		running = `(status='in_progress' AND started_at IS NOT NULL AND completed_at IS NULL AND ` + fresh.known("jobs") + `)`
	}
	scope := `SELECT repo,id FROM gh_runners WHERE repo IN ` + in
	rows, err := s.DB.QueryContext(ctx, windowsServiceRunners(scope)+`
	SELECT machine_id FROM resolved
	UNION SELECT r.machine_id FROM runners r JOIN gh_runners g ON g.id=r.github_runner_id
	  AND (LOWER(r.scope)=g.repo OR LOWER(r.scope)=substr(g.repo,1,instr(g.repo,'/')-1))
	  AND (r.name='' OR g.name='' OR LOWER(g.name)=LOWER(r.name)) WHERE LOWER(g.repo) IN `+in+`
	UNION SELECT machine_id FROM jobs WHERE machine_id IS NOT NULL AND machine_id<>'' AND repo IN `+in+`
	AND (COALESCE(completed_at, started_at, created_at)>=? OR `+running+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// OldestJob is when the oldest job record was created (of repos, when
// given: canonical lower-case names), or nil with none: where the
// dashboard's job history starts (SPEC.md §5.2). Skipped jobs count: they
// are still history GitHub reported.
func (s *Store) OldestJob(ctx context.Context, repos ...string) (*time.Time, error) {
	query, args := `SELECT MIN(created_at) FROM jobs`, []any{}
	if len(repos) > 0 {
		query += ` WHERE repo IN (` + strings.TrimSuffix(strings.Repeat("?,", len(repos)), ",") + `)`
		for _, r := range repos {
			args = append(args, strings.ToLower(r))
		}
	}
	var oldest sql.NullInt64
	if err := s.DB.QueryRowContext(ctx, query, args...).Scan(&oldest); err != nil {
		return nil, err
	}
	return NullTime(oldest), nil
}

// FleetStartsByDay counts the fleet jobs (not skipped, not re-run copies) that started in
// [from, to], per day since origin (index (started_at − origin) / 24 h),
// whenever they were created: selected by start time alone, so a job
// created long before the window (a stale or long-queued record) that
// starts inside it counts (SPEC.md §5.2, Overview.queue_trend
// jobs_started). repos: the project filter, canonical names.
func (s *Store) FleetStartsByDay(ctx context.Context, origin, from, to time.Time, repos ...string) (map[int]int, error) {
	return s.FleetStarts(ctx, origin, from, to, 24*time.Hour, repos...)
}

// FleetStarts uses the same population for the daily trend and queue
// buckets. Seek each distinct machine key in jobs_by_machine (including
// the final NULL for unattributed rows), then its start-time range. This
// needs no creation cutoff and includes machines no longer in the fleet.
func (s *Store) FleetStarts(ctx context.Context, origin, from, to time.Time, bucket time.Duration, repos ...string) (map[int]int, error) {
	filter := ""
	args := []any{origin.Unix(), int64(bucket / time.Second), from.Unix(), to.Unix()}
	if len(repos) > 0 {
		filter = " AND repo IN (" + strings.TrimSuffix(strings.Repeat("?,", len(repos)), ",") + ")"
		for _, r := range repos {
			args = append(args, strings.ToLower(r))
		}
	}
	rows, err := s.DB.QueryContext(ctx, `WITH RECURSIVE ids(machine) AS (
		SELECT MIN(machine_id) FROM jobs
		UNION ALL
		SELECT (SELECT MIN(machine_id) FROM jobs WHERE machine_id > ids.machine)
		FROM ids WHERE machine IS NOT NULL
	)
	SELECT (started_at-?)/?, COUNT(*) FROM ids
	CROSS JOIN jobs INDEXED BY jobs_by_machine ON machine_id IS ids.machine
	WHERE started_at BETWEEN ? AND ? AND `+countedJob("")+` AND ran_on='fleet'`+filter+` GROUP BY 1`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := make(map[int]int)
	for rows.Next() {
		var i, n int
		if err := rows.Scan(&i, &n); err != nil {
			return nil, err
		}
		counts[i] = n
	}
	return counts, rows.Err()
}
