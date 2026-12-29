package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/agent-grid/agentsmith/internal/github"
)

// Jobs that failed before their first step (SPEC.md §3.11). GitHub sends a job's
// steps with the job, so finding them costs no request.

const (
	// setupStep is GitHub's name of the step in which a runner's own hook can
	// refuse a job (ACTIONS_RUNNER_HOOK_JOB_STARTED). It can fail otherwise too.
	setupStep = "Set up runner"
	// JobSetupKept is for how long after its end a failed job is looked at.
	JobSetupKept = 24 * time.Hour
	// setupReads is how often a finished run is read for the missing steps of a
	// failed job.
	setupReads = 5

	jobSetupPrefix = "job_setup/" // in the state table, with the job's id
	jobSetupEnd    = "job_setup0" // after all of them
)

// SetupFailure is a job that failed in setupStep, so before its own first step, or, with Unread, one
// whose steps GitHub doesn't give, so that nobody knows.
type SetupFailure struct {
	ID                    int64
	Repo, Workflow, Event string
	Labels                []string
	Ended                 time.Time
	Unread                bool
}

// noteSetups keeps which jobs of run failed in setupStep. The row holds
// 0, or how often the steps were asked for in vain. again: ask once more.
func noteSetups(ctx context.Context, tx *sql.Tx, run github.Run, jobs []github.Job, now time.Time) (again bool, err error) {
	for _, j := range jobs {
		ran := j.RunnerID != nil && *j.RunnerID != 0 || j.RunnerName != ""
		if j.Status != "completed" || j.Conclusion != "failure" || !ran || j.Completed == nil || j.Completed.Before(now.Add(-JobSetupKept)) {
			continue
		}
		key, reads := jobSetupPrefix+strconv.FormatInt(j.ID, 10), 0
		switch {
		case len(j.Steps) == 0:
			err := tx.QueryRowContext(ctx, `SELECT CAST(value_json AS INTEGER) FROM state WHERE key=?`, key).Scan(&reads)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return false, err
			}
			if run.Status == "completed" { // an open one is read again anyway
				reads++
				again = again || reads < setupReads
			}
			reads = max(reads, 1)
		case !slices.ContainsFunc(j.Steps, func(s github.Step) bool { return s.Name == setupStep && s.Conclusion == "failure" }):
			if _, err := tx.ExecContext(ctx, `DELETE FROM state WHERE key=?`, key); err != nil {
				return false, err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM state WHERE key>=? AND key<? AND updated_at<?`, jobSetupPrefix, jobSetupEnd, now.Add(-2*JobSetupKept).Unix()); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO state(key,value_json,updated_at) VALUES (?,?,?)
			ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json,updated_at=excluded.updated_at`, key, strconv.Itoa(reads), now.Unix()); err != nil {
			return false, err
		}
	}
	return again, nil
}

// SetupFailures lists the jobs that failed that way since then, without the
// copies that a re-run makes of them.
func (s *Store) SetupFailures(ctx context.Context, since time.Time) ([]SetupFailure, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT j.id,j.repo,j.workflow_name,j.event,j.labels_json,j.completed_at,CAST(st.value_json AS INTEGER)>0
		FROM state st JOIN jobs j ON j.id=CAST(substr(st.key,?) AS INTEGER)
		WHERE st.key>=? AND st.key<? AND j.completed_at>=? AND `+notCopied("j.")+` ORDER BY j.completed_at,j.id`,
		len(jobSetupPrefix)+1, jobSetupPrefix, jobSetupEnd, since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SetupFailure
	for rows.Next() {
		var f SetupFailure
		var labels string
		var ended int64
		if err := rows.Scan(&f.ID, &f.Repo, &f.Workflow, &f.Event, &labels, &ended, &f.Unread); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(labels), &f.Labels) // one bad row doesn't hide the others
		f.Ended = Time(ended)
		out = append(out, f)
	}
	return out, rows.Err()
}
