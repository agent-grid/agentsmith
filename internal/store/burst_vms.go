package store

import (
	"context"
	"encoding/json"
	"time"

	"github.com/agent-grid/agentsmith/internal/burst"
)

// The ledger of burst VMs (SPEC.md §3.8): burst.Ledger.

const burstVMColumns = `id, name, org, repo, labels_json, runner_group, state, state_at, created_at, expires_at,
	creating_at, sent_at, answered_at, free_since, deleted_at, runner_id, ran_job, end_reason, usd_per_hour, rev`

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

// InsertBurstVM writes a new row.
func (s *Store) InsertBurstVM(ctx context.Context, r burst.Row) error {
	labels, err := json.Marshal(r.Labels)
	if err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `INSERT INTO burst_vms (`+burstVMColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.Name, r.Org, r.Repo, string(labels), r.Group, string(r.State), unixOrZero(r.StateAt), unixOrZero(r.CreatedAt), unixOrZero(r.ExpiresAt),
		unixOrZero(r.CreatingAt), unixOrZero(r.SentAt), unixOrZero(r.AnsweredAt), unixOrZero(r.FreeSince), unixOrZero(r.DeletedAt),
		r.RunnerID, r.RanJob, r.EndReason, r.USDPerHour, r.Rev)
	return err
}

// UpdateBurstVM writes what changes during a VM's life, if the row still has
// r.Rev and is not deleted, and says whether it did.
func (s *Store) UpdateBurstVM(ctx context.Context, r burst.Row) (bool, error) {
	res, err := s.DB.ExecContext(ctx, `UPDATE burst_vms SET state = ?, state_at = ?, creating_at = ?, sent_at = ?, answered_at = ?,
		free_since = ?, deleted_at = ?, runner_id = ?, ran_job = ?, end_reason = ?, rev = rev + 1
		WHERE id = ? AND rev = ? AND state <> 'deleted'`,
		string(r.State), unixOrZero(r.StateAt), unixOrZero(r.CreatingAt), unixOrZero(r.SentAt), unixOrZero(r.AnsweredAt),
		unixOrZero(r.FreeSince), unixOrZero(r.DeletedAt), r.RunnerID, r.RanJob, r.EndReason, r.ID, r.Rev)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// LiveBurstVMs is every row that is not deleted, oldest first.
func (s *Store) LiveBurstVMs(ctx context.Context) ([]burst.Row, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+burstVMColumns+` FROM burst_vms WHERE state <> 'deleted' ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []burst.Row
	for rows.Next() {
		var r burst.Row
		var labels, state string
		var at [8]int64
		if err := rows.Scan(&r.ID, &r.Name, &r.Org, &r.Repo, &labels, &r.Group, &state, &at[0], &at[1], &at[2],
			&at[3], &at[4], &at[5], &at[6], &at[7], &r.RunnerID, &r.RanJob, &r.EndReason, &r.USDPerHour, &r.Rev); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(labels), &r.Labels); err != nil {
			return nil, err
		}
		r.State = burst.State(state)
		for i, t := range []*time.Time{&r.StateAt, &r.CreatedAt, &r.ExpiresAt, &r.CreatingAt, &r.SentAt, &r.AnsweredAt, &r.FreeSince, &r.DeletedAt} {
			*t = timeOrZero(at[i])
		}
		out = append(out, r)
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
