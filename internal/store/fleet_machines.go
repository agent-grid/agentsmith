package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// MachineRow is a machine as stored.
type MachineRow struct {
	ID          string
	DisplayName string
	Host        api.Host
	CreatedAt   time.Time
	LastSeenAt  *time.Time // receipt time of the last accepted heartbeat
	// ProtocolVersion is the agent protocol last reported (1 for legacy).
	ProtocolVersion int
	// Rejected is set while the latest heartbeat attempt was refused (426).
	Rejected *api.AgentRejection
	// Stopped is the stored stop mark; StopMark says whether it applies.
	Stopped *api.MachineStop
}

// StopMark is the mark while it applies: the machine is not current and its
// agent is not one that calls and is refused.
func (m MachineRow) StopMark(now time.Time) *api.MachineStop {
	if m.Current(now) || m.Rejected != nil {
		return nil
	}
	return m.Stopped
}

// Current is the one rule for "current" (SPEC.md §9.1): the last accepted
// heartbeat is at most OnlineAfter old, not in the future (ClockSlack), and no refusal was recorded at or
// after it. CurrentSQL is the same rule for queries over machines m.
func (m MachineRow) Current(now time.Time) bool {
	if m.LastSeenAt == nil || ReadTooOld(*m.LastSeenAt, now, OnlineAfter) {
		return false
	}
	return m.Rejected == nil || m.Rejected.LastAt.Before(*m.LastSeenAt)
}

// CurrentSQL is MachineRow.Current as a predicate over machines m; its one
// parameter is the cutoff (now − OnlineAfter) in unix seconds.
var CurrentSQL = `(m.last_seen_at - ? BETWEEN 0 AND ` + currentSpanS + ` AND (m.rejected_last_at IS NULL OR m.rejected_last_at < m.last_seen_at))`

const machineCols = `id, display_name, hostname, os, arch, cpu_model, cores, mem_total, kernel, uptime_s, agent_version, created_at, last_seen_at,
	protocol_version, rejected_reason, rejected_since, rejected_last_at, runs_as_root, swap_total, stopped_at, stopped_by`

func scanMachine(sc interface{ Scan(...any) error }) (MachineRow, error) {
	var m MachineRow
	var mem, up, created int64
	var seen, since, last, swap sql.NullInt64
	var reason, stoppedBy string
	var stoppedAt int64
	var root int
	err := sc.Scan(&m.ID, &m.DisplayName, &m.Host.Hostname, &m.Host.OS, &m.Host.Arch, &m.Host.CPUModel,
		&m.Host.Cores, &mem, &m.Host.Kernel, &up, &m.Host.AgentVersion, &created, &seen,
		&m.ProtocolVersion, &reason, &since, &last, &root, &swap, &stoppedAt, &stoppedBy)
	m.Host.RunsAsRoot = root != 0
	if swap.Valid {
		m.Host.SwapTotal = new(uint64(max(swap.Int64, 0)))
	}
	if err != nil {
		return m, err
	}
	if stoppedAt > 0 {
		m.Stopped = &api.MachineStop{At: Time(stoppedAt), By: stoppedBy}
	}
	m.Host.MemTotal, m.Host.UptimeS = uint64(max(mem, 0)), uint64(max(up, 0))
	m.CreatedAt, m.LastSeenAt = Time(created), NullTime(seen)
	if reason != "" && since.Valid && last.Valid {
		m.Rejected = &api.AgentRejection{Reason: reason, Since: Time(since.Int64), LastAt: Time(last.Int64)}
	}
	return m, nil
}

// ListMachines returns every machine that is not revoked, by display name.
func (s *Store) ListMachines(ctx context.Context) ([]MachineRow, error) {
	rows, err := s.DB.QueryContext(ctx,
		`SELECT `+machineCols+` FROM machines WHERE revoked_at IS NULL ORDER BY display_name COLLATE NOCASE, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MachineRow
	for rows.Next() {
		m, err := scanMachine(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// GetMachine returns one machine that is not revoked, or ErrNotFound.
func (s *Store) GetMachine(ctx context.Context, id string) (MachineRow, error) {
	m, err := scanMachine(s.DB.QueryRowContext(ctx,
		`SELECT `+machineCols+` FROM machines WHERE id = ? AND revoked_at IS NULL`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	return m, err
}

// MachineIDByTokenHash resolves an agent credential hash to its machine.
// Revoked machines have no token hash, so they never match.
func (s *Store) MachineIDByTokenHash(ctx context.Context, hash string) (string, error) {
	var id string
	err := s.DB.QueryRowContext(ctx,
		`SELECT id FROM machines WHERE token_hash = ? AND revoked_at IS NULL`, hash).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return id, err
}

// RenameMachine sets a live machine's display name and, in the same
// transaction, writes one machine_rename audit row (old and new name as
// data, by's actor and IP). The same name again changes nothing and writes
// no row, like the drain no-ops. A revoked or missing machine is
// ErrNotFound and writes nothing. The caller bounds name's length.
func (s *Store) RenameMachine(ctx context.Context, id, name string, by DrainActor) error {
	return s.RenameMachineIf(ctx, id, name, "", by, nil)
}

// RenameMachineIf is RenameMachine unless check, in the same transaction,
// refuses it for what the machines cost, or passwordHash, "" for none, is no
// longer the admin password's.
func (s *Store) RenameMachineIf(ctx context.Context, id, name, passwordHash string, by DrainActor, check func(cur VMCostChange) error) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if passwordHash != "" {
		if err := checkPasswordHashTx(ctx, tx, passwordHash); err != nil {
			return err
		}
	}
	var old string
	err = tx.QueryRowContext(ctx, `SELECT display_name FROM machines WHERE id = ? AND revoked_at IS NULL`, id).Scan(&old)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if old == name {
		return nil
	}
	if check != nil {
		cur, err := vmCosts(ctx, tx)
		if err != nil {
			return err
		}
		if err := check(cur); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE machines SET display_name = ? WHERE id = ? AND revoked_at IS NULL`, name, id); err != nil {
		return err
	}
	if err := audit(ctx, tx, s.now(), by.Actor, ActionMachineRename, id, auditDetail{OldName: old, NewName: name, IP: by.IP}); err != nil {
		return err
	}
	return tx.Commit()
}

// RemovedMachine is a machine that was removed, with its last display name.
type RemovedMachine struct {
	Name string
	At   time.Time
}

// RemovedMachines are those of ids that were removed.
func (s *Store) RemovedMachines(ctx context.Context, ids []string) (map[string]RemovedMachine, error) {
	names := map[string]RemovedMachine{}
	if len(ids) == 0 {
		return names, nil
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT id, display_name, revoked_at FROM machines WHERE revoked_at IS NOT NULL AND id IN (SELECT value FROM json_each(?))`, string(list))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		var at int64
		if err := rows.Scan(&id, &name, &at); err != nil {
			return nil, err
		}
		names[id] = RemovedMachine{name, Time(at)}
	}
	return names, rows.Err()
}

// RevokeMachine revokes a machine whatever its drain state (Revoke with
// Force), as the dashboard.
func (s *Store) RevokeMachine(ctx context.Context, id string, now time.Time) error {
	return s.Revoke(ctx, id, now, RevokeOptions{Force: true, DrainActor: DrainActor{Actor: ActorDashboard}})
}

func oneRow(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// RunnerCounts are raw per-machine runner counts (machine liveness is
// applied by the caller).
type RunnerCounts struct {
	Total    int
	Listener int // runners with a live listener
	Busy     int // runners with a live listener and a worker
	Stopped  int // runners stopped on purpose (runnerStoppedSQL)
}

// runnerStoppedSQL is api.RunnerState.StoppedOnPurpose of runners row r.
const runnerStoppedSQL = `(r.managed = 0 AND r.listener = 0 AND r.service_state = '` + api.ServiceDisabled + `')`

// RunnerCountsByMachine returns runner counts keyed by machine id.
func (s *Store) RunnerCountsByMachine(ctx context.Context) (map[string]RunnerCounts, error) {
	rows, err := s.DB.QueryContext(ctx,
		`SELECT machine_id, COUNT(*), COALESCE(SUM(listener), 0), COALESCE(SUM(CASE WHEN listener = 1 AND busy = 1 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(`+runnerStoppedSQL+`), 0)
		 FROM runners r GROUP BY machine_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]RunnerCounts{}
	for rows.Next() {
		var id string
		var c RunnerCounts
		if err := rows.Scan(&id, &c.Total, &c.Listener, &c.Busy, &c.Stopped); err != nil {
			return nil, err
		}
		out[id] = c
	}
	return out, rows.Err()
}

// ListRunners returns the runners of one machine, by name then root hash.
// GitHub's view (labels, status) is joined from gh_runners when known.
func (s *Store) ListRunners(ctx context.Context, machineID string) ([]api.Runner, error) {
	return s.listRunners(ctx, s.DB, machineID)
}

func (s *Store) listRunners(ctx context.Context, q queryer, machineID string) ([]api.Runner, error) {
	now := s.now()
	rows, err := q.QueryContext(ctx, windowsServiceRunners(windowsMachineScope)+`
		SELECT r.root_hash, r.name, r.scope, r.github_runner_id, r.listener, r.busy, r.managed, r.failing,
		       r.version, r.labels_json, r.last_seen_at, r.identity_source, r.service_scope_hint, r.exposed, r.service_state, r.no_default_labels,
		       g.labels_json, g.status
		FROM runners r
		LEFT JOIN resolved w ON w.machine_id=r.machine_id AND w.root_hash=r.root_hash
		LEFT JOIN gh_runners g ON g.id=COALESCE(r.github_runner_id,w.id) AND g.repo=COALESCE(w.repo,lower(r.scope)) AND `+sameRunnerName("g")+`
		WHERE r.machine_id=? ORDER BY r.name COLLATE NOCASE, r.root_hash`,
		append(windowsEvidenceArgs(now, machineID), machineID)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.Runner{}
	for rows.Next() {
		var r api.Runner
		var gid sql.NullInt64
		var labels string
		var ghLabels, ghStatus sql.NullString
		var seen int64
		var exposed string
		if err := rows.Scan(&r.RootHash, &r.Name, &r.Scope, &gid, &r.Listener, &r.Busy, &r.Managed, &r.Failing,
			&r.Version, &labels, &seen, &r.IdentitySource, &r.ServiceScopeHint, &exposed, &r.ServiceState, &r.NoDefaultLabels, &ghLabels, &ghStatus); err != nil {
			return nil, err
		}
		r.GitHubRunnerID = gid.Int64
		if exposed != "" {
			r.Exposed = strings.Split(exposed, ",")
		}
		_ = json.Unmarshal([]byte(labels), &r.Labels)
		if ghLabels.Valid {
			_ = json.Unmarshal([]byte(ghLabels.String), &r.GitHubLabels)
		}
		r.GitHubStatus = ghStatus.String
		r.MachineID = machineID
		if seen > 0 { // 0: forgotten (ForgetReadsAhead)
			r.LastSeenAt = Time(seen)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
