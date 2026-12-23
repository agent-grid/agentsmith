package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/burst"
)

// The ledger of burst VMs (SPEC.md §3.8): burst.Ledger.

const burstVMColumns = `id, name, org, repo, labels_json, runner_group, state, state_at, created_at, expires_at,
	creating_at, sent_at, answered_at, free_since, deleted_at, runner_id, ran_job, end_reason, usd_per_hour, rev, outcome, judged_at`

func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func timeOrZero(sec int64) time.Time {
	if sec == 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0).UTC()
}

// audit_log actions of on-demand VMs (SPEC.md §3.8 "Audit").
const (
	AuditBurstStart       = "burst_vm_start"
	AuditBurstStartFailed = "burst_vm_start_failed"
	AuditBurstDeleted     = "burst_vm_deleted"
	AuditBurstReap        = "burst_reaper_delete"
	AuditBurstPause       = "burst_pause"
	AuditBurstResume      = "burst_resume"
	AuditBurstDeleteAll   = "burst_delete_all"
)

// burstAudit is the detail of each. Only names, settings and fixed codes: never
// a credential, a runner's config or what a provider answered.
type burstAudit struct {
	VM     string      `json:"vm,omitempty"`   // the name, also that of its runner
	Kind   string      `json:"kind,omitempty"` // of a reaper delete: burst.KindVM or KindRunner
	Reason string      `json:"reason,omitempty"`
	Pool   *burst.Pool `json:"pool,omitempty"`
	Org    string      `json:"org,omitempty"`  // of a runner
	Repo   string      `json:"repo,omitempty"` // whose waiting job it was started for
	Size   string      `json:"size,omitempty"`
	// ExpiresAt is the end time, Unix seconds.
	ExpiresAt int64 `json:"expires_at,omitempty"`
	// NoVM: it ended before the cloud was asked for a VM.
	NoVM bool `json:"no_vm,omitempty"`
}

// burstTx runs fn in one transaction.
func (s *Store) burstTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// InsertBurstVM writes a new row, and that the VM is being started.
func (s *Store) InsertBurstVM(ctx context.Context, r burst.Row) error {
	return s.insertBurstVM(ctx, r, func(*sql.Tx) error { return nil })
}

// InsertBurstVMIf is InsertBurstVM if, in the same transaction, both
// credentials are stored and may allows the settings. From then on the row
// keeps them from being removed or moved to another account.
func (s *Store) InsertBurstVMIf(ctx context.Context, r burst.Row, may func(api.BurstSettings) error) error {
	return s.insertBurstVM(ctx, r, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM secrets WHERE key IN (?, ?) AND value <> ''`, SecretBurstAzure, SecretBurstGitHub).Scan(&n); err != nil {
			return err
		}
		if n != 2 {
			return errors.New("a credential of on-demand VMs was removed")
		}
		cur, err := burstSettings(ctx, tx)
		if err != nil {
			return err
		}
		return may(cur)
	})
}

func (s *Store) insertBurstVM(ctx context.Context, r burst.Row, check func(*sql.Tx) error) error {
	labels, err := json.Marshal(r.Labels)
	if err != nil {
		return err
	}
	pool := r.Pool()
	return s.burstTx(ctx, func(tx *sql.Tx) error {
		if err := check(tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO burst_vms (`+burstVMColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			r.ID, r.Name, r.Org, r.Repo, string(labels), r.Group, string(r.State), unixOrZero(r.StateAt), unixOrZero(r.CreatedAt), unixOrZero(r.ExpiresAt),
			unixOrZero(r.CreatingAt), unixOrZero(r.SentAt), unixOrZero(r.AnsweredAt), unixOrZero(r.FreeSince), unixOrZero(r.DeletedAt),
			r.RunnerID, r.RanJob, r.EndReason, r.USDPerHour, r.Rev, string(r.Outcome), unixOrZero(r.JudgedAt)); err != nil {
			return err
		}
		return auditMCPAccess(ctx, tx, r.CreatedAt, ActorServer, AuditBurstStart,
			burstAudit{VM: r.Name, Reason: "overdue_job", Pool: &pool, Repo: r.Repo, Size: r.Size, ExpiresAt: unixOrZero(r.ExpiresAt)})
	})
}

// UpdateBurstVM writes what changes during a VM's life, if the row still has
// r.Rev and is not deleted, and says whether it did. The outcome is not part
// of it: JudgeBurstVM. The end of a VM is written only with its audit
// row. A failed start is written without it too, and the answer is then true
// with the error: the VM or runner must go, and the failure must count. The
// later audit row, that the VM is deleted, gives the same reason.
func (s *Store) UpdateBurstVM(ctx context.Context, r burst.Row) (ok bool, err error) {
	var auditErr error
	err = s.burstTx(ctx, func(tx *sql.Tx) error {
		var before string
		err := tx.QueryRowContext(ctx, `SELECT end_reason FROM burst_vms WHERE id = ? AND rev = ? AND state <> 'deleted'`, r.ID, r.Rev).Scan(&before)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := updateBurstVM(ctx, tx, r); err != nil {
			return err
		}
		if r.StartFailed() && r.EndReason != before {
			pool := r.Pool()
			auditErr = auditMCPAccess(ctx, tx, s.now(), ActorServer, AuditBurstStartFailed, burstAudit{VM: r.Name, Reason: r.EndReason, Pool: &pool})
		}
		if r.State == burst.Deleted {
			if err := auditMCPAccess(ctx, tx, s.now(), ActorServer, AuditBurstDeleted, burstAudit{VM: r.Name, Reason: r.EndReason, NoVM: r.SentAt.IsZero()}); err != nil {
				return err
			}
		}
		ok = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return ok, auditErr
}

func updateBurstVM(ctx context.Context, tx *sql.Tx, r burst.Row) error {
	_, err := tx.ExecContext(ctx, `UPDATE burst_vms SET state = ?, state_at = ?, creating_at = ?, sent_at = ?, answered_at = ?,
		free_since = ?, deleted_at = ?, runner_id = ?, ran_job = ?, end_reason = ?, rev = rev + 1
		WHERE id = ?`,
		string(r.State), unixOrZero(r.StateAt), unixOrZero(r.CreatingAt), unixOrZero(r.SentAt), unixOrZero(r.AnsweredAt),
		unixOrZero(r.FreeSince), unixOrZero(r.DeletedAt), r.RunnerID, r.RanJob, r.EndReason, r.ID)
	return err
}

// AuditBurstReap writes that the reaper deletes a VM or runner, once for each.
func (s *Store) AuditBurstReap(ctx context.Context, r burst.Removed, at time.Time) error {
	return s.burstTx(ctx, func(tx *sql.Tx) error {
		var told bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM audit_log WHERE machine_id = '' AND action = ?
			AND json_extract(detail_json, '$.vm') = ? AND json_extract(detail_json, '$.kind') = ?)`, AuditBurstReap, r.Name, r.Kind).Scan(&told); err != nil || told {
			return err
		}
		return auditMCPAccess(ctx, tx, at, ActorServer, AuditBurstReap, burstAudit{VM: r.Name, Kind: r.Kind, Reason: r.Reason, Org: r.Org})
	})
}

// LiveBurstVMs is every row that is not deleted, oldest first.
func (s *Store) LiveBurstVMs(ctx context.Context) ([]burst.Row, error) {
	return s.burstVMs(ctx, nil, `state <> 'deleted' ORDER BY created_at, id`)
}

// BurstVMsSince is every row that is live or was deleted after since.
func (s *Store) BurstVMsSince(ctx context.Context, since time.Time) ([]burst.Row, error) {
	return s.burstVMs(ctx, nil, `state <> 'deleted' OR deleted_at > ? ORDER BY created_at, id`, since.Unix())
}

// UnjudgedBurstVMs is every row that has ended and has no outcome.
func (s *Store) UnjudgedBurstVMs(ctx context.Context) ([]burst.Row, error) {
	return s.burstVMs(ctx, nil, `end_reason <> '' AND outcome = '' ORDER BY created_at, id`)
}

// BurstJobRunners is every runner of a VM without an outcome that a synced job
// names, with the organization of the job.
func (s *Store) BurstJobRunners(ctx context.Context) ([]burst.RunnerRef, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT DISTINCT lower(substr(repo, 1, instr(repo, '/') - 1)), runner_id FROM jobs
		WHERE runner_id IN (SELECT runner_id FROM burst_vms WHERE runner_id <> 0 AND outcome = '')`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []burst.RunnerRef
	for rows.Next() {
		var r burst.RunnerRef
		if err := rows.Scan(&r.Org, &r.ID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// JudgeBurstVM writes an ended VM's outcome, once. It leaves rev alone: a pass
// may be moving the row, and never writes the outcome.
func (s *Store) JudgeBurstVM(ctx context.Context, id string, o burst.Outcome, at time.Time) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE burst_vms SET outcome = ?, judged_at = ? WHERE id = ? AND end_reason <> '' AND outcome = ''`,
		string(o), at.Unix(), id)
	return err
}

// JudgedBurstVMs is the pool's rows judged after after, newest first, down to
// the first that ran a job and was judged at settled or before.
func (s *Store) JudgedBurstVMs(ctx context.Context, pool burst.Pool, after, settled time.Time) ([]burst.Row, error) {
	key, done := pool.Key(), false
	return s.burstVMs(ctx, func(r burst.Row) (keep, more bool) {
		if r.Pool().Key() != key {
			return false, true
		}
		// The whole of that second, whatever the order in it.
		if done && r.JudgedAt.Before(settled) {
			return false, false
		}
		if r.Outcome == burst.OutcomeRan && !r.JudgedAt.After(settled) {
			done, settled = true, r.JudgedAt
		}
		return true, true
	}, `outcome <> '' AND judged_at > ? ORDER BY judged_at DESC, id`, unixOrZero(after))
}

// burstVMs reads rows. pick says of each, in order, whether it is wanted and
// whether to read on; nil takes all.
func (s *Store) burstVMs(ctx context.Context, pick func(burst.Row) (keep, more bool), where string, args ...any) ([]burst.Row, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+burstVMColumns+` FROM burst_vms WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []burst.Row
	for rows.Next() {
		var r burst.Row
		var labels, state, outcome string
		var at [9]int64
		if err := rows.Scan(&r.ID, &r.Name, &r.Org, &r.Repo, &labels, &r.Group, &state, &at[0], &at[1], &at[2],
			&at[3], &at[4], &at[5], &at[6], &at[7], &r.RunnerID, &r.RanJob, &r.EndReason, &r.USDPerHour, &r.Rev, &outcome, &at[8]); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(labels), &r.Labels); err != nil {
			return nil, err
		}
		r.State, r.Outcome = burst.State(state), burst.Outcome(outcome)
		for i, t := range []*time.Time{&r.StateAt, &r.CreatedAt, &r.ExpiresAt, &r.CreatingAt, &r.SentAt, &r.AnsweredAt, &r.FreeSince, &r.DeletedAt, &r.JudgedAt} {
			*t = timeOrZero(at[i])
		}
		keep, more := true, true
		if pick != nil {
			keep, more = pick(r)
		}
		if keep {
			out = append(out, r)
		}
		if !more {
			break
		}
	}
	return out, rows.Err()
}

// BurstOrgs is every organization with a burst VM that is live or was deleted
// at since or later.
func (s *Store) BurstOrgs(ctx context.Context, since time.Time) ([]string, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT DISTINCT org FROM burst_vms WHERE state <> 'deleted' OR deleted_at >= ? ORDER BY org`, since.Unix())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var org string
		if err := rows.Scan(&org); err != nil {
			return nil, err
		}
		out = append(out, org)
	}
	return out, rows.Err()
}

// BurstPause is the stored pause. A missing row is an error: nobody can say
// that burst is not paused.
func (s *Store) BurstPause(ctx context.Context) (burst.Pause, error) {
	var p burst.Pause
	var at, resumed int64
	var pool string
	err := s.DB.QueryRowContext(ctx, `SELECT paused_at, reason, pool_json, resumed_at FROM burst_pause WHERE id = 1`).Scan(&at, &p.Reason, &pool, &resumed)
	if err != nil {
		return burst.Pause{}, err
	}
	p.At, p.ResumedAt = timeOrZero(at), timeOrZero(resumed)
	if pool != "" {
		p.Pool = new(burst.Pool)
		if err := json.Unmarshal([]byte(pool), p.Pool); err != nil {
			return burst.Pause{}, err
		}
	}
	return p, nil
}

// PauseBurst stores a pause, unless there is one.
func (s *Store) PauseBurst(ctx context.Context, p burst.Pause) error {
	pool := ""
	if p.Pool != nil {
		b, err := json.Marshal(p.Pool)
		if err != nil {
			return err
		}
		pool = string(b)
	}
	return s.burstTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO burst_pause (id, paused_at, reason, pool_json) VALUES (1, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET paused_at = excluded.paused_at, reason = excluded.reason, pool_json = excluded.pool_json
		WHERE burst_pause.paused_at = 0`, p.At.Unix(), p.Reason, pool)
		return auditIfChanged(ctx, tx, res, err, p.At, cmp.Or(p.By, ActorServer), AuditBurstPause, burstAudit{Reason: p.Reason, Pool: p.Pool})
	})
}

// auditIfChanged writes the audit row of a write that changed something.
func auditIfChanged(ctx context.Context, tx *sql.Tx, res sql.Result, err error, at time.Time, actor, action string, d burstAudit) error {
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	return auditMCPAccess(ctx, tx, at, actor, action, d)
}

// AuditBurstDeleteAll writes who asked for Delete all, also when burst is
// paused already. The passwordHash must still be the admin password's.
func (s *Store) AuditBurstDeleteAll(ctx context.Context, by, passwordHash string, at time.Time) error {
	return s.burstTx(ctx, func(tx *sql.Tx) error {
		if err := checkPasswordHashTx(ctx, tx, passwordHash); err != nil {
			return err
		}
		return auditMCPAccess(ctx, tx, at, by, AuditBurstDeleteAll, burstAudit{})
	})
}

// ResumeBurst ends the pause, if there is one. A passwordHash that is not
// empty must still be the admin password's.
func (s *Store) ResumeBurst(ctx context.Context, by, passwordHash string, at time.Time) error {
	return s.burstTx(ctx, func(tx *sql.Tx) error {
		if passwordHash != "" {
			if err := checkPasswordHashTx(ctx, tx, passwordHash); err != nil {
				return err
			}
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO burst_pause (id, resumed_at) VALUES (1, ?)
		ON CONFLICT (id) DO UPDATE SET paused_at = 0, reason = '', pool_json = '', resumed_at = excluded.resumed_at
		WHERE burst_pause.paused_at <> 0`, at.Unix())
		return auditIfChanged(ctx, tx, res, err, at, by, AuditBurstResume, burstAudit{})
	})
}
