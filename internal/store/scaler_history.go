package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// HistoryVerification is the owner's statement about independent records.
// Only local dispatch times, identity and power can be checked here.
type HistoryVerification struct {
	Version                                                      int64
	MachineID, AzureID, VMID, VerifiedBy, Evidence, OtherWriters string
	AllRequestsResolved                                          bool
	QuietUntil, ActivityReadAt                                   int64
}

const (
	quietSeconds = 24 * 60 * 60
	// An extra allowance for delayed activity entries, never proof of delivery.
	activityMargin = 30 * 60
)

var vmIdentity = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func validVMID(id string) bool {
	return vmIdentity.MatchString(id) && id != "00000000-0000-0000-0000-000000000000"
}

type priorHistory struct {
	vm, unique, writers  string
	registered, verified int64
}

func verifiedHistory(ctx context.Context, tx *sql.Tx) (map[string]priorHistory, error) {
	rows, err := tx.QueryContext(ctx, `SELECT h.machine_id,h.azure_id,h.vm_id,h.registered_at,h.verified_at,h.other_writers
FROM scaler_history h JOIN machines m ON m.id=h.machine_id AND m.created_at=h.registered_at
WHERE m.revoked_at IS NULL AND h.evidence<>'' AND h.verified_by<>'' AND h.other_writers IN ('none','settled')
AND h.quiet_until>0 AND h.activity_read_at-h.quiet_until>=? AND h.activity_read_at<=h.verified_at`, activityMargin)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]priorHistory{}
	for rows.Next() {
		var id string
		var h priorHistory
		if err := rows.Scan(&id, &h.vm, &h.unique, &h.registered, &h.verified, &h.writers); err != nil {
			return nil, err
		}
		if validVMID(h.unique) {
			out[id] = h
		}
	}
	return out, rows.Err()
}

// Either identity can carry an outstanding obligation, including a legacy
// retry or a stop journal entry. Only the exact pair can grant permission.
func lastDispatch(ctx context.Context, tx *sql.Tx, id, vm string) (int64, error) {
	var last int64
	err := tx.QueryRowContext(ctx, `SELECT max(
 COALESCE((SELECT max(max(sent_at,tried_at,coalesce(called_at,0))) FROM scaler_actions
 WHERE kind='auto' AND (machine_id=?1 OR azure_id=?2 COLLATE NOCASE)),0),
 COALESCE((SELECT max(sent_at) FROM scaler_stops WHERE machine_id=?1 OR azure_id=?2 COLLATE NOCASE),0))`, id, vm).Scan(&last)
	return last, err
}

type historyCheck struct {
	azure            api.ScalerAzure
	exclusion        string
	registered, last int64
}

func (v HistoryVerification) check(ctx context.Context, tx *sql.Tx, r HandsOffRecord, set api.ScalerSettings, open []pendingEffect) (historyCheck, error) {
	var check historyCheck
	if v.Version != r.Version {
		return check, ErrHandsOffVersion
	}
	rule, ok := r.pair(v.MachineID, v.AzureID)
	if !ok || r.Version == 0 || !rule.HandsOff || !slices.ContainsFunc(set.Machines, func(m api.ScalerMachine) bool { return m.MachineID == v.MachineID && m.AzureID == v.AzureID }) {
		return check, errors.New("verify a configured, enrolled and excluded pair")
	}
	for _, e := range open {
		if r.matches(e, v.MachineID, v.AzureID) {
			return check, errors.New("settle all open requests, permits and holds for this pair first")
		}
	}
	check.azure = set.Azure
	err := tx.QueryRowContext(ctx, `SELECT e.id,m.created_at FROM scaler_exclusions e JOIN machines m ON m.id=e.machine_id
 WHERE e.machine_id=? AND e.azure_id=? AND e.ended=0 AND e.since=? AND m.revoked_at IS NULL`, v.MachineID, v.AzureID, r.Since[v.MachineID]).Scan(&check.exclusion, &check.registered)
	if errors.Is(err, sql.ErrNoRows) {
		return check, errors.New("active registration and exclusion required")
	}
	if err != nil {
		return check, err
	}
	// The quiet day may predate enrollment. Check the tail while the
	// current machine is fenced, including after a re-registration.
	if v.ActivityReadAt < max(check.registered, r.Since[v.MachineID]) {
		return check, errors.New("read the activity log again under the current exclusion")
	}
	check.last, err = lastDispatch(ctx, tx, v.MachineID, v.AzureID)
	if err != nil {
		return check, err
	}
	if check.last > v.QuietUntil-quietSeconds {
		return check, errors.New("verify a full day without scaler requests after the latest attempt")
	}
	return check, nil
}

// VerifyHistory reads the VM outside the write transaction. It repeats every
// admission check before recording the proof, including for a preview.
func (s *Store) VerifyHistory(ctx context.Context, v HistoryVerification, apply bool, now func() time.Time, read func(context.Context, api.ScalerAzure, string) (string, string, error)) (HandsOffStatus, error) {
	var none HandsOffStatus
	if !v.AllRequestsResolved || !reasonCode.MatchString(v.VerifiedBy) || !reasonCode.MatchString(v.Evidence) ||
		!validVMID(v.VMID) || (v.OtherWriters != "none" && v.OtherWriters != "settled") || v.QuietUntil < quietSeconds || v.ActivityReadAt-v.QuietUntil < activityMargin || v.ActivityReadAt > Unix(now()) || v.ActivityReadAt <= 0 {
		return none, errors.New("require full independent evidence, resolved requests, VM identity and a log read at least 30 minutes after the quiet day")
	}
	var before historyCheck
	var started time.Time
	pass := func(commit bool) (HandsOffStatus, error) {
		write, err := s.beginCheckpoint(ctx)
		if err != nil {
			return none, err
		}
		defer write.close()
		tx := write.tx
		r, err := handsOff(ctx, tx)
		if err != nil {
			return none, err
		}
		set, err := scalerSettings(ctx, tx)
		if err != nil {
			return none, err
		}
		open, err := pendingEffects(ctx, tx)
		if err != nil {
			return none, err
		}
		check, err := v.check(ctx, tx, r, set, open)
		if err != nil {
			return none, err
		}
		if !commit {
			before = check
			return none, nil
		}
		at := now()
		if before != check || at.Before(started) || at.Sub(started) >= 5*time.Second || ctx.Err() != nil {
			return none, errors.New("history or VM read changed or expired, check again")
		}
		if !apply {
			return none, nil
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO scaler_history(machine_id,azure_id,registered_at,vm_id,verified_at,verified_by,evidence,other_writers,quiet_until,activity_read_at) VALUES(?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(machine_id) DO UPDATE SET azure_id=excluded.azure_id,registered_at=excluded.registered_at,
vm_id=excluded.vm_id,verified_at=excluded.verified_at,verified_by=excluded.verified_by,evidence=excluded.evidence,
other_writers=excluded.other_writers,quiet_until=excluded.quiet_until,activity_read_at=excluded.activity_read_at`, v.MachineID, v.AzureID, check.registered, strings.ToLower(v.VMID), Unix(at), v.VerifiedBy, v.Evidence, v.OtherWriters, v.QuietUntil, v.ActivityReadAt)
		if err != nil {
			return none, err
		}
		if err := auditMCPAccess(ctx, tx, at, ActorCLI, "scaler_history_verified", map[string]any{"machine_id": v.MachineID, "azure_id": v.AzureID, "vm_id": v.VMID, "owner_uid": os.Geteuid(), "verified_by": v.VerifiedBy, "evidence": v.Evidence, "other_writers_attested": v.OtherWriters, "quiet_until": v.QuietUntil, "activity_read_at": v.ActivityReadAt}); err != nil {
			return none, err
		}
		r.Version++
		r.Changed = Unix(at)
		return write.saveRules(ctx, r, set, open, at)
	}
	if _, err := pass(false); err != nil {
		return none, err
	}
	started = now()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	unique, state, err := read(ctx, before.azure, v.AzureID)
	if err != nil || !strings.EqualFold(unique, v.VMID) || state != "deallocated" {
		return none, errors.New("need a fresh deallocated reading for the same VM instance")
	}
	return pass(true)
}

// Revoke prior proof even when a roster edit is later reversed.
func forgetUnlisted(ctx context.Context, tx *sql.Tx, key string) (int64, error) {
	result, err := tx.ExecContext(ctx, `DELETE FROM scaler_history WHERE NOT EXISTS (
SELECT 1 FROM settings s,json_each(s.value_json,'$.machines') m WHERE s.key=? AND
json_extract(m.value,'$.machine_id')=scaler_history.machine_id AND
json_extract(m.value,'$.azure_id')=scaler_history.azure_id)`, key)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (w *checkpointWrite) voidHistory(ctx context.Context, actor string, id, vm string, now time.Time) error {
	result, err := w.tx.ExecContext(ctx, `DELETE FROM scaler_history WHERE machine_id=? OR azure_id=? COLLATE NOCASE`, id, vm)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	return w.historyChanged(ctx, actor, n, now)
}

func (w *checkpointWrite) historyChanged(ctx context.Context, actor string, n int64, now time.Time) error {
	if n == 0 {
		return nil
	}
	r, err := handsOff(ctx, w.tx)
	// Never legitimize a checkpoint mismatch or block disabling the switches.
	if errors.Is(err, ErrHandsOffRead) || errors.Is(err, ErrRollback) {
		return nil
	}
	if err != nil || r.Version == 0 {
		return err
	}
	r.Version++
	r.Changed = Unix(now)
	return w.persistRules(ctx, actor, r, now)
}

func (w *checkpointWrite) invalidateRoster(ctx context.Context, actor string, now time.Time) error {
	n, err := forgetUnlisted(ctx, w.tx, SettingScaler)
	if err != nil {
		return err
	}
	return w.historyChanged(ctx, actor, n, now)
}

// Lower-level settings helpers must not let a removed pair inherit a
// verification by reappearing before the next show.
func (s *Store) replaceRoster(ctx context.Context, raw []byte) error {
	write, err := s.beginCheckpoint(ctx)
	if err != nil {
		return err
	}
	defer write.close()
	tx := write.tx
	if raw == nil {
		_, err = tx.ExecContext(ctx, "DELETE FROM settings WHERE key=?", SettingScaler)
	} else {
		err = putSettingTx(ctx, tx, SettingScaler, raw)
	}
	if err != nil {
		return err
	}
	if err := write.invalidateRoster(ctx, ActorServer, time.Now()); err != nil {
		return err
	}
	return write.commit(ctx)
}
