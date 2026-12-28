package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// The burst settings and credentials (SPEC.md §3.8). What depends on whether a
// VM may exist is checked and written in one transaction.

// ErrBurstVMsExist refuses what would leave a VM that can't be reached.
var ErrBurstVMsExist = errors.New("on-demand VMs still exist or are being deleted")

// StateBurstSince is the state key for when burst was last switched on from off
// (Unix seconds); no row: before this was recorded, or forgotten after
// the clock was set back (ForgetReadsAhead).
const StateBurstSince = "burst_since"

// audit_log actions.
const (
	AuditBurstSettings        = "burst_settings"
	AuditBurstCredentialSet   = "burst_credential_set"
	AuditBurstCredentialClear = "burst_credential_clear"
)

// UpdateBurstSettings changes the burst settings in one transaction, with one
// audit row. fn gets what is stored and returns what to store; live, for fn,
// says whether any VM may exist. An error from fn writes nothing. A
// nonempty passwordHash must still be the admin password's.
func (s *Store) UpdateBurstSettings(ctx context.Context, passwordHash, actor string, now time.Time,
	fn func(cur api.BurstSettings, live func() (bool, error)) (api.BurstSettings, error)) error {
	tx, err := s.DB.BeginTx(ctx, nil) // immediate: no other writer until it ends
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if passwordHash != "" {
		if err := checkPasswordHashTx(ctx, tx, passwordHash); err != nil {
			return err
		}
	}
	cur, err := burstSettings(ctx, tx)
	if err != nil {
		return err
	}
	next, err := fn(cur, func() (bool, error) { return burstVMsExist(ctx, tx) })
	if err != nil || reflect.DeepEqual(cur, next) {
		return err
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := putSettingTx(ctx, tx, SettingBurst, raw); err != nil {
		return err
	}
	if cur.Mode == api.BurstOff && next.Mode != api.BurstOff {
		if _, err := tx.ExecContext(ctx, `INSERT INTO state (key, value_json, updated_at) VALUES (?1, ?2, ?2)
			ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`, StateBurstSince, Unix(now)); err != nil {
			return err
		}
	}
	// The settings hold no credential.
	if err := auditMCPAccess(ctx, tx, now, actor, AuditBurstSettings, map[string]api.BurstSettings{"old": cur, "new": next}); err != nil {
		return err
	}
	return tx.Commit()
}

// BurstSettings returns the burst settings, the defaults when unset.
func (s *Store) BurstSettings(ctx context.Context) (api.BurstSettings, error) {
	return burstSettings(ctx, s.DB)
}

func burstSettings(ctx context.Context, q queryer) (api.BurstSettings, error) {
	out := api.DefaultBurstSettings()
	var raw string
	err := q.QueryRowContext(ctx, `SELECT value_json FROM settings WHERE key = ?`, SettingBurst).Scan(&raw)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return out, nil
	case err != nil:
		return out, err
	}
	err = json.Unmarshal([]byte(raw), &out)
	if out.Pools == nil {
		out.Pools = []api.BurstPool{}
	}
	return out, err
}

// StateBurstVMs is the state key of BurstVMList.
const StateBurstVMs = "burst_vm_list"

// BurstVMList is the cloud's last list that could be read: how many VMs of
// ours it named, with a row or without.
type BurstVMList struct {
	At  time.Time `json:"at"`
	VMs int       `json:"vms"`
}

// BurstVMsListed stores such a list.
func (s *Store) BurstVMsListed(ctx context.Context, n int, at time.Time) error {
	return s.PutState(ctx, StateBurstVMs, BurstVMList{At: at.UTC(), VMs: n})
}

// burstVMsExist reports whether a row is not deleted or the last list named a
// VM of ours: one without a row is deleted with the same credential.
func burstVMsExist(ctx context.Context, tx *sql.Tx) (bool, error) {
	var live bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM burst_vms WHERE state <> 'deleted')`).Scan(&live); err != nil || live {
		return live, err
	}
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT value_json FROM state WHERE key = ?`, StateBurstVMs).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var last BurstVMList
	err = json.Unmarshal([]byte(raw), &last)
	return last.VMs > 0, err
}

type burstCredentialAudit struct {
	Credential string `json:"credential"` // the secrets key, never the value
}

// SetBurstCredential stores SecretBurstAzure or SecretBurstGitHub in place of
// the one before.
func (s *Store) SetBurstCredential(ctx context.Context, key, value, actor string, now time.Time) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `INSERT INTO secrets (key, value, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`, key, value, Unix(now)); err != nil {
		return err
	}
	if err := auditMCPAccess(ctx, tx, now, actor, AuditBurstCredentialSet, burstCredentialAudit{key}); err != nil {
		return err
	}
	return tx.Commit()
}

// ClearBurstCredential removes one, unless a VM may exist
// (ErrBurstVMsExist) or that can't be read. found is false when none was
// stored.
func (s *Store) ClearBurstCredential(ctx context.Context, key, actor string, now time.Time) (found bool, err error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	live, err := burstVMsExist(ctx, tx)
	if err != nil {
		return false, err
	}
	if live {
		return false, ErrBurstVMsExist
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM secrets WHERE key = ?`, key)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	if err := auditMCPAccess(ctx, tx, now, actor, AuditBurstCredentialClear, burstCredentialAudit{key}); err != nil {
		return false, err
	}
	return true, tx.Commit()
}
