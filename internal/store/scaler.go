package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/scaler"
)

// The scaler's settings, last decision and rows (SPEC.md §3.10).

// ScalerRetention is how long its rows are kept.
const ScalerRetention = 90 * 24 * time.Hour

// AuditScalerSettings is the audit_log action of a settings change.
const AuditScalerSettings = "scaler_settings"

const stateScaler = "scaler"

// ErrScalerMoved: another decision was recorded since the one this one is from.
var ErrScalerMoved = errors.New("another scaler decision was recorded meanwhile")

// UpdateScalerSettings changes the settings in one transaction, with one audit
// row. fn also gets the starts and stops under way then; an error from it writes
// nothing. With a passwordHash that must still be the admin password's.
func (s *Store) UpdateScalerSettings(ctx context.Context, passwordHash, actor string, now time.Time, fn func(cur api.ScalerSettings, open []api.ScalerAction) (api.ScalerSettings, error)) error {
	write, err := s.beginCheckpoint(ctx) // immediate: no other writer until it ends
	if err != nil {
		return err
	}
	defer write.close()
	tx := write.tx
	if passwordHash != "" {
		if err := checkPasswordHashTx(ctx, tx, passwordHash); err != nil {
			return err
		}
	}
	cur, err := scalerSettings(ctx, tx)
	if err != nil {
		return err
	}
	open, err := scalerActions(ctx, tx, `SELECT `+scalerColumns+` FROM scaler_actions WHERE ended_at = 0 ORDER BY id`)
	if err != nil {
		return err
	}
	next, err := fn(cur, open)
	if err != nil || reflect.DeepEqual(cur, next) {
		return err
	}
	if next.StartEnabled && !cur.StartEnabled || next.StopEnabled && !cur.StopEnabled {
		p, err := handsOff(ctx, tx)
		if err != nil {
			return err
		}
		if p.Version != 0 && p.Controller != "scaler" {
			return ErrHandsOff
		}
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := putSettingTx(ctx, tx, SettingScaler, raw); err != nil {
		return err
	}
	if err := auditMCPAccess(ctx, tx, now, actor, AuditScalerSettings, map[string]api.ScalerSettings{"old": cur, "new": next}); err != nil {
		return err
	}
	if err := write.invalidateRoster(ctx, actor, now); err != nil {
		return err
	}
	return write.commit(ctx)
}

// ScalerSettings returns the settings, the defaults when unset.
func (s *Store) ScalerSettings(ctx context.Context) (api.ScalerSettings, error) {
	return scalerSettings(ctx, s.DB)
}

func scalerSettings(ctx context.Context, q queryer) (api.ScalerSettings, error) {
	out := api.DefaultScalerSettings()
	var raw string
	err := q.QueryRowContext(ctx, `SELECT value_json FROM settings WHERE key = ?`, SettingScaler).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	return out, json.Unmarshal([]byte(raw), &out)
}

// ScalerState reads the last decision into dst, as RecordScaler stored it. raw
// is "" when there is none.
func (s *Store) ScalerState(ctx context.Context, dst any) (raw string, err error) {
	raw, err = scalerState(ctx, s.DB)
	if err != nil || raw == "" {
		return raw, err
	}
	return raw, json.Unmarshal([]byte(raw), dst)
}

func scalerState(ctx context.Context, q queryer) (raw string, err error) {
	err = q.QueryRowContext(ctx, `SELECT value_json FROM state WHERE key = ?`, stateScaler).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return raw, err
}

// ScalerEnd is how an open row ended. Covers, unless nil, are the jobs that a
// start which ended "on" still covers: it has no listener for its others.
type ScalerEnd struct {
	How    string
	Covers []string
}

// RecordScaler stores a decision made at at: the state in place of prev, the new
// rows, and how open ones ended. All or nothing; ErrScalerMoved when the state
// is no longer prev.
func (s *Store) RecordScaler(ctx context.Context, at time.Time, prev string, state any, rows []api.ScalerAction, ended map[int64]ScalerEnd) error {
	next, err := json.Marshal(state)
	if err != nil {
		return err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	cur, err := scalerState(ctx, tx)
	if err != nil {
		return err
	}
	if cur != prev {
		return ErrScalerMoved
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO state (key, value_json, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`, stateScaler, string(next), Unix(at)); err != nil {
		return err
	}
	// The clock was set back: what is open began now at the latest, or it would
	// stay open until that time comes again. A follower can also have
	// finished since the decision began. Invalidate observations only for
	// dates more than ClockSlack in the future under the write lock.
	if _, err := tx.ExecContext(ctx, `UPDATE scaler_actions SET
		timing_reset = timing_reset OR MAX(at, confirmed_at, ended_at) > ?2,
		at = MIN(at, ?1), sent_at = MIN(sent_at, ?1), tried_at = MIN(tried_at, ?1), confirmed_at = MIN(confirmed_at, ?1), idle_since = MIN(idle_since, ?1), due_at = MIN(due_at, ?1), ended_at = MIN(ended_at, ?1)
		WHERE (at > ?1 OR confirmed_at > ?1 OR ended_at > ?1) AND (ended_at = 0 OR ended = 'failed')`, Unix(at), Unix(s.now().Add(ClockSlack))); err != nil {
		return err
	}
	for id, end := range ended {
		how := end.How
		// A follower can discover a stopped or unreadable VM after the
		// decision. A stale runner list must not clear that reservation.
		var blocked bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM scaler_actions WHERE id=? AND "+pendingStartPower+")", id).Scan(&blocked); err != nil {
			return err
		}
		if blocked {
			continue
		}
		if how == "on" { // a runner is online: the machine is on, whatever Azure answered
			if _, err := scalerPowerTx(ctx, tx, id, true, at); err != nil {
				return err
			}
		}
		// Save the reason with the failed action, atomically with releasing
		// its demand. The VM is still running and remains billable.
		if how == "listener_missing" {
			if _, err := tx.ExecContext(ctx, `UPDATE scaler_actions SET ended_at=?, ended='failed', error=?
				WHERE id=? AND ended_at=0 AND action='start' AND stage='confirmed'`, Unix(at), how, id); err != nil {
				return err
			}
			continue
		}
		if end.Covers != nil {
			covers, err := json.Marshal(end.Covers)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE scaler_actions SET takes_json = ?, error = ? WHERE id = ? AND ended_at = 0`, string(covers), scaler.ErrShort, id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE scaler_actions SET ended_at = ?, ended = ? WHERE id = ? AND ended_at = 0`, Unix(at), how, id); err != nil {
			return err
		}
	}
	for _, a := range rows {
		if _, err := addScalerRow(ctx, tx, a); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func addScalerRow(ctx context.Context, tx *sql.Tx, a api.ScalerAction) (id int64, err error) {
	var js [3]string
	for i, v := range []any{a.Demand, a.Takes, a.Steps} {
		raw, err := json.Marshal(v)
		if err != nil {
			return 0, err
		}
		if js[i] = string(raw); js[i] == "null" {
			js[i] = "[]"
		}
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO scaler_actions (at, machine_id, action, kind, refused, detail, requires,
		demand_json, takes_json, waited_s, idle_s, usd_per_hour, steps_json, ended_at, ended, stage, sent_at, tried_at, tries, idle_since, due_at, azure_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		Unix(a.At), a.MachineID, a.Action, a.Kind, a.Refused, a.Detail, a.Requires, js[0], js[1], a.WaitedS, a.IdleS, a.USDPerHour, js[2],
		nullZero(a.EndedAt), a.Ended, a.Stage, nullZero(a.SentAt), nullZero(a.TriedAt), a.Tries, nullZero(a.IdleSince), nullZero(a.DueAt), a.AzureID)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func nullZero(t *time.Time) int64 {
	if t == nil {
		return 0
	}
	return Unix(*t)
}

const scalerBeforeTakes = `id, at, machine_id, action, kind, refused, detail, requires, demand_json, `
const scalerAfterTakes = `, waited_s, idle_s, usd_per_hour, steps_json, ended_at, ended, stage, sent_at, tried_at, confirmed_at, idle_since, due_at, tries, error, lost_job, azure_id, start_request, start_state, start_released, start_power, start_power_since, start_read_error`
const scalerColumns = scalerBeforeTakes + "takes_json" + scalerAfterTakes

// OpenScalerActions are the starts and stops that are not over, and those really
// sent or failed that ended at since or later, oldest first. When they were
// decided says nothing: one can stay open for hours.
func (s *Store) OpenScalerActions(ctx context.Context, since time.Time) ([]api.ScalerAction, error) {
	return scalerActions(ctx, s.DB, `SELECT `+scalerBeforeTakes+assignedJobs+scalerAfterTakes+` FROM scaler_actions a WHERE ended_at = 0
		OR (ended_at >= ? AND (ended = 'failed' OR kind = 'auto' AND stage <> '')) ORDER BY id`, Unix(since))
}

// ScalerActions are the newest rows, newest first.
func (s *Store) ScalerActions(ctx context.Context, limit int) ([]api.ScalerAction, error) {
	return scalerActions(ctx, s.DB, `SELECT `+scalerColumns+` FROM scaler_actions ORDER BY id DESC LIMIT ?`, limit)
}

func scalerActions(ctx context.Context, db queryer, q string, args ...any) ([]api.ScalerAction, error) {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.ScalerAction{}
	for rows.Next() {
		var a api.ScalerAction
		var at, ended int64
		var times [5]int64
		var demand, takes, steps string
		if err := rows.Scan(&a.ID, &at, &a.MachineID, &a.Action, &a.Kind, &a.Refused, &a.Detail, &a.Requires, &demand, &takes,
			&a.WaitedS, &a.IdleS, &a.USDPerHour, &steps, &ended, &a.Ended,
			&a.Stage, &times[0], &times[1], &times[2], &times[3], &times[4], &a.Tries, &a.Error, &a.LostJob, &a.AzureID,
			&a.RequestID, &a.StartState, &a.StartReleased, &a.StartPower, &a.StartPowerSince, &a.StartReadError); err != nil {
			return nil, err
		}
		a.At = Time(at)
		if ended != 0 {
			t := Time(ended)
			a.EndedAt = &t
		}
		for i, dst := range []**time.Time{&a.SentAt, &a.TriedAt, &a.ConfirmedAt, &a.IdleSince, &a.DueAt} {
			if times[i] != 0 {
				t := Time(times[i])
				*dst = &t
			}
		}
		for raw, dst := range map[*string]any{&demand: &a.Demand, &takes: &a.Takes, &steps: &a.Steps} {
			if err := json.Unmarshal([]byte(*raw), dst); err != nil {
				return nil, err
			}
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// RunnerIdleSince is, per machine id and root hash, since when a runner is idle,
// for those whose last report shows them idle. A time without reports, as while
// the agent or the server is upgraded, is no end of it; a boot is. Nor is one
// known while the last report at now of a machine that still reports did not
// renew its runners, as while the agent's clock is behind the time of its last
// list. One that is silent is not idle, whatever this says, and may be off.
func (s *Store) RunnerIdleSince(ctx context.Context, now time.Time) (map[[2]string]time.Time, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT r.machine_id, r.root_hash, r.quiet_since FROM runners r JOIN machines m ON m.id = r.machine_id
		WHERE r.listener = 1 AND r.busy = 0 AND r.quiet_since IS NOT NULL AND r.idle_at = r.last_seen_at 
		AND (ABS(m.last_seen_at - r.last_seen_at) <= ? OR m.last_seen_at < ?)`, int64(ClockSlack/time.Second), Unix(now.Add(-OnlineAfter)))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[[2]string]time.Time{}
	for rows.Next() {
		var k [2]string
		var t int64
		if err := rows.Scan(&k[0], &k[1], &t); err != nil {
			return nil, err
		}
		out[k] = Time(t)
	}
	return out, rows.Err()
}

// RunnerWork is that GitHub says that a runner has a job, or when it last had one.
type RunnerWork struct {
	Repo, Runner string // lower case
	MachineID    string // "" when no machine is known for it
	Running      bool
	StartedAt    time.Time // of one that is running, if GitHub said it
	EndedAt      time.Time
}

// runnerWorkMax is how long a job can take: GitHub ends it after five days.
const runnerWorkMax = 5 * 24 * time.Hour

// The + keeps SQLite from reading every completed job by its status: the last
// ones are few by jobs_by_completed.
const runnerWorkSQL = `SELECT lower(repo), lower(runner_name), COALESCE(machine_id, ''), 1, COALESCE(started_at, 0) FROM jobs
		WHERE status = 'in_progress' AND (created_at >= ?1 OR released_at >= ?1)
		UNION ALL
		SELECT lower(repo), lower(runner_name), COALESCE(machine_id, ''), 0, MAX(completed_at) FROM jobs
		WHERE +status = 'completed' AND completed_at >= ?2 AND runner_name <> '' GROUP BY 1, 2, 3`

// RunnerWork is the jobs in progress, and per runner the last job that ended
// after since.
func (s *Store) RunnerWork(ctx context.Context, now, since time.Time) ([]RunnerWork, error) {
	rows, err := s.DB.QueryContext(ctx, runnerWorkSQL,
		Unix(now.Add(-runnerWorkMax)), Unix(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunnerWork
	for rows.Next() {
		var w RunnerWork
		var at int64
		if err := rows.Scan(&w.Repo, &w.Runner, &w.MachineID, &w.Running, &at); err != nil {
			return nil, err
		}
		if !w.Running {
			w.EndedAt = Time(at)
		} else if at > 0 {
			w.StartedAt = Time(at)
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// JobAsk is what jobs of one repo asked for.
type JobAsk struct {
	Repo   string
	Labels []string
}

const jobLabelSetsSQL = `SELECT DISTINCT repo, labels_json FROM jobs WHERE created_at >= ?1`

// JobLabelSets are the different label sets per repo of the jobs created since,
// in any state.
func (s *Store) JobLabelSets(ctx context.Context, since time.Time) ([]JobAsk, error) {
	rows, err := s.DB.QueryContext(ctx, jobLabelSetsSQL, Unix(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []JobAsk
	for rows.Next() {
		var a JobAsk
		var labels string
		if err := rows.Scan(&a.Repo, &labels); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(labels), &a.Labels); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ScalerDryRunUSD is what the starts of the dry run, held ones included, would
// have cost from from until now: each machine for as long as its row was open.
func (s *Store) ScalerDryRunUSD(ctx context.Context, from, now time.Time) (usd float64, err error) {
	err = s.DB.QueryRowContext(ctx, `SELECT COALESCE(SUM(usd_per_hour * MAX(0, CASE ended_at WHEN 0 THEN ?2 ELSE MIN(ended_at, ?2) END - MAX(at, ?1))) / 3600, 0)
		FROM scaler_actions WHERE action = 'start' AND kind = 'dry_run' AND refused IN ('', 'held') AND (ended_at = 0 OR ended_at > ?1)`,
		Unix(from), Unix(now)).Scan(&usd)
	return usd, err
}
