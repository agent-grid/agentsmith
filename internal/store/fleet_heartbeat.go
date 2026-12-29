package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// SampleMaxFuture and SampleRetention bound which sample times are stored.
const (
	SampleMaxFuture = 5 * time.Minute
	SampleRetention = 7 * 24 * time.Hour
)

// HeartbeatResult says what a heartbeat changed.
type HeartbeatResult struct {
	SamplesStored   int
	SnapshotApplied bool // false when runners_ok was false or the snapshot was stale
	RunnersChanged  bool // a runner appeared or its identity changed
	// Drain is the instruction for the reply (SPEC.md §3.4), after this
	// heartbeat's effect on it (a reboot return).
	Drain api.DrainOrder
	// StopsRecorded acknowledges the reported stops stored with their drain.
	StopsRecorded []api.StopAck
	// JobUsageRecorded acknowledges Heartbeat.JobUsage: its highest seq.
	JobUsageRecorded int64
}

// ApplyHeartbeat records one heartbeat for a machine in one transaction:
// host facts and last_seen_at (server receipt time now), samples within
// [now-7d, now+5m] (deduplicated on time), and, when runnersOK and sentAt is
// not older than the stored snapshot, the runner set keyed by root hash.
// It returns ErrNotFound when the machine is revoked or gone.
func (s *Store) ApplyHeartbeat(ctx context.Context, machineID string, now time.Time, hb api.Heartbeat) (HeartbeatResult, error) {
	return s.ApplyHeartbeatWith(ctx, machineID, now, HeartbeatContext{AgentSentAt: hb.SentAt}, hb)
}

// ApplyHeartbeatWith is ApplyHeartbeat with what the server knows beyond the
// body: its own start, and whether it rewrote sent_at (SPEC.md §3.4).
func (s *Store) ApplyHeartbeatWith(ctx context.Context, machineID string, now time.Time, hc HeartbeatContext, hb api.Heartbeat) (HeartbeatResult, error) {
	var out HeartbeatResult
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback() }()

	// last_seen_at before this heartbeat: the end of a silence (§3.4). Not one
	// that ForgetReadsAhead wrote: the server saw no silence then.
	var prevSeen, storedSent sql.NullInt64
	var storedSubsec int64
	// storedRewritten: its sent_at was the server's. It is above every usable one so
	// far, or as far ahead of its own receipt, which its runners have, as is allowed:
	// a later usable one, or one from before the clock was set back, can be higher.
	var storedRewritten bool
	// The snapshot watermark is unchanged until this transaction applies
	// the runner report, so read it with the previous receipt.
	if err := tx.QueryRowContext(ctx, `SELECT CASE WHEN heartbeat_received_ns IS NOT NULL THEN last_seen_at END,
		runners_sent_at, runners_sent_subsec_ns, COALESCE(runners_sent_at > COALESCE(drain_ready_sent_at, 0)
			OR runners_sent_at >= (SELECT NULLIF(MAX(last_seen_at), 0) FROM runners WHERE machine_id = machines.id) + ?, 0) FROM machines WHERE id = ?`,
		int64(SampleMaxFuture/time.Second), machineID).
		Scan(&prevSeen, &storedSent, &storedSubsec, &storedRewritten); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	// Liveness and host facts come from the newest receipt: a heartbeat that
	// commits after a later one never moves last_seen_at backwards. One ahead
	// of the clock itself, not only of this receipt, is from before the clock was
	// set back, and no later one.
	clock := s.now()
	h := hb.Host
	protocol := max(hb.ProtocolVersion, 1)
	res, err := tx.ExecContext(ctx,
		`UPDATE machines SET hostname = ?, os = ?, arch = ?, cpu_model = ?, cores = ?, mem_total = ?, kernel = ?,
		        uptime_s = ?, agent_version = ?, last_seen_at = ?, protocol_version = ?, runs_as_root = ?, swap_total = ?,
		        heartbeat_received_ns = ?, runner_snapshot_current = 0
		 WHERE id = ? AND revoked_at IS NULL AND token_hash IS NOT NULL
		   AND (last_seen_at IS NULL OR last_seen_at <= ? OR last_seen_at > ?)
		   AND (heartbeat_received_ns IS NULL OR heartbeat_received_ns <= ? OR heartbeat_received_ns > ?)`,
		h.Hostname, h.OS, h.Arch, h.CPUModel, h.Cores, clampU64(h.MemTotal), h.Kernel,
		clampU64(h.UptimeS), h.AgentVersion, Unix(now), protocol, boolInt(h.RunsAsRoot), nullU64(h.SwapTotal), now.UnixNano(), machineID,
		Unix(now), Unix(clock.Add(ClockSlack)), now.UnixNano(), clock.Add(ClockSlack).UnixNano())
	latest := oneRow(res, err)
	if errors.Is(latest, ErrNotFound) {
		var live int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM machines WHERE id = ? AND revoked_at IS NULL AND token_hash IS NOT NULL`, machineID).Scan(&live); err != nil {
			return out, err
		}
		if live == 0 {
			return out, ErrNotFound
		}
	} else if latest != nil {
		return out, latest
	}
	if latest == nil {
		if err := recordBoot(ctx, tx, machineID, hc.AgentSentAt, now, h.UptimeS); err != nil {
			return out, err
		}
	}
	// A report ends every stop mark (SPEC.md §3.2). It clears a refusal
	// only when received later; in the same second the refusal wins.
	if _, err := tx.ExecContext(ctx,
		`UPDATE machines SET stopped_at = CASE WHEN stopped_by <> '' THEN 0 ELSE stopped_at END, stopped_by = '',
			rejected_reason = CASE WHEN rejected_last_at < ?1 THEN '' ELSE rejected_reason END,
			rejected_since = CASE WHEN rejected_last_at < ?1 THEN NULL ELSE rejected_since END,
			rejected_last_at = CASE WHEN rejected_last_at < ?1 THEN NULL ELSE rejected_last_at END
		 WHERE id = ?2 AND (stopped_by <> '' OR rejected_last_at < ?1)`, Unix(now), machineID); err != nil {
		return out, err
	}

	if len(hb.Samples) > 0 {
		stmt, err := tx.PrepareContext(ctx,
			`INSERT OR IGNORE INTO samples (machine_id, t, cpu_pct, load1, load5, load15, mem_used, swap_used,
			   disk_total, disk_used, runners_online, runners_busy, disks_json, `+cpuColumns+`, `+pressureColumns+`) VALUES (?`+strings.Repeat(", ?", 29)+`)`)
		if err != nil {
			return out, err
		}
		defer stmt.Close()
		lo, hi := now.Add(-SampleRetention), now.Add(SampleMaxFuture)
		for _, sm := range hb.Samples {
			if sm.T.Before(lo) || sm.T.After(hi) {
				continue
			}
			disks, err := disksJSON(sm.Disks)
			if err != nil {
				return out, err
			}
			r, err := stmt.ExecContext(ctx, append([]any{machineID, Unix(sm.T), sm.CPUPct, sm.Load1, sm.Load5, sm.Load15,
				clampU64(sm.MemUsed), clampU64(sm.SwapUsed), clampU64(sm.DiskTotal), clampU64(sm.DiskUsed),
				nullInt(sm.RunnersOnline), nullInt(sm.RunnersBusy), disks}, append(cpuArgs(sm.CPU), pressureArgs(sm.Pressure)...)...)...)
			if err != nil {
				return out, err
			}
			if n, _ := r.RowsAffected(); n > 0 {
				out.SamplesStored++
				if err := storeCores(ctx, tx, machineID, Unix(sm.T), sm.CPU); err != nil {
					return out, err
				}
			}
		}
	}

	// Signal times move to the server's clock before they are stored.
	if hb.RunnersOK {
		hb.Runners = append([]api.RunnerState(nil), hb.Runners...)
		correctSkew(hb.Runners, hc.AgentSentAt, now)
	}
	if hb.RunnersOK {
		// One further ahead than a sent_at may be was stored before the server's
		// clock was set back: it orders nothing.
		stored := time.Unix(storedSent.Int64, storedSubsec)
		if !storedSent.Valid || !hb.SentAt.Before(stored) || stored.After(clock.Add(SampleMaxFuture)) {
			changed, err := replaceRunners(ctx, tx, machineID, now, hb.Runners, h.OS == "windows", h.UptimeS)
			if err != nil {
				return out, err
			}
			// After a stored one whose sent_at the server rewrote, nobody knows that
			// this one is newer, so it isn't current. The next one can be.
			current := latest == nil && (hc.SentClamped || !storedRewritten)
			if _, err := tx.ExecContext(ctx, `UPDATE machines SET runners_sent_at = ?, runners_sent_subsec_ns = ?, runner_snapshot_current = ? WHERE id = ?`,
				Unix(hb.SentAt), hb.SentAt.Nanosecond(), boolInt(current), machineID); err != nil {
				return out, err
			}
			out.SnapshotApplied, out.RunnersChanged = true, changed
		}
	}
	// The provision allowlist the agent advertises (SPEC.md §3.5); NULL
	// when it sent none. Only the newest receipt writes it.
	if err := storeProvisionAllow(ctx, tx, machineID, now, hb.Provision, hb.Degraded); err != nil {
		return out, err
	}
	// Reported stops first: evidence is stored before any transition, and
	// whatever the runner snapshot's freshness.
	if out.StopsRecorded, err = recordReportedStops(ctx, tx, machineID, now, hc, hb.Drain); err != nil {
		return out, err
	}
	recorded, stored, err := recordJobUsage(ctx, tx, machineID, now, hc.AgentSentAt, hb.JobUsage)
	if err != nil {
		return out, err
	}
	out.JobUsageRecorded = recorded
	if stored {
		if err := matchJobUsage(ctx, tx, usageOfMachine, machineID); err != nil {
			return out, err
		}
	}
	out.Drain, err = applyDrainHeartbeat(ctx, tx, machineID, now, hc, prevSeen, hb, out.SnapshotApplied)
	if err != nil {
		return out, err
	}
	return out, tx.Commit()
}

type runnerKey struct {
	name, scope, identitySource, serviceScopeHint string
	gid                                           int64
	managed                                       bool
}

func (k runnerKey) runnerState() api.RunnerState {
	return api.RunnerState{Name: k.name, Scope: k.scope, IdentitySource: k.identitySource, ServiceScopeHint: k.serviceScopeHint,
		GitHubRunnerID: k.gid, Managed: k.managed}
}

func replaceRunners(ctx context.Context, tx *sql.Tx, machineID string, now time.Time, runners []api.RunnerState, windows bool, uptimeS uint64) (changed bool, err error) {
	reported, booted := int64(0), Unix(now)-clampU64(uptimeS)
	if uptimeS == 0 { // not known: any gap could hide a boot
		reported, booted = Unix(now.Add(-OnlineAfter)), 0
	}
	existing := map[string]runnerKey{}
	reports := map[windowsRunnerEvidence]struct{}{}
	rows, err := tx.QueryContext(ctx, `SELECT root_hash, name, scope, github_runner_id, identity_source, service_scope_hint, managed FROM runners WHERE machine_id = ?`, machineID)
	if err != nil {
		return false, err
	}
	for rows.Next() {
		var root string
		var k runnerKey
		var gid sql.NullInt64
		if err := rows.Scan(&root, &k.name, &k.scope, &gid, &k.identitySource, &k.serviceScopeHint, &k.managed); err != nil {
			rows.Close()
			return false, err
		}
		k.gid = gid.Int64
		existing[root] = k
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}

	seen := map[string]bool{}
	unplaced := slices.ContainsFunc(runners, func(r api.RunnerState) bool { return r.Busy && r.Name == "" && r.GitHubRunnerID == 0 })
	for _, r := range runners {
		seen[r.RootHash] = true
		goesOn := Unix(now.Add(-OnlineAfter)) // the oldest last report that this one goes on from
		if evidence := windowsServiceEvidence(r, windows); evidence.Hint != "" {
			reports[evidence] = struct{}{}
		}
		if old, ok := existing[r.RootHash]; !ok || old != (runnerKey{r.Name, r.Scope, r.IdentitySource, r.ServiceScopeHint, r.GitHubRunnerID, r.Managed}) {
			changed = true
			if ok {
				reports[previousRunnerEvidence(old.runnerState(), windows)] = struct{}{}
				// Registered again in the same directory: what it was is gone.
				if old.name != r.Name || old.scope != r.Scope || old.gid != r.GitHubRunnerID {
					goesOn = math.MaxInt64 // none: its idle time is another's
					if err := dropRunners(ctx, tx, machineID, r.RootHash, now); err != nil {
						return false, err
					}
				}
			}
		}
		labels := r.Labels
		if labels == nil {
			labels = []string{}
		}
		lj, _ := json.Marshal(labels)
		var gid any
		if r.GitHubRunnerID != 0 {
			gid = r.GitHubRunnerID
		}
		var idle any
		if !unplaced && provesIdle(r) {
			idle = Unix(now)
		}
		var busy any
		if r.Busy {
			busy = Unix(now)
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO runners (machine_id, root_hash, name, scope, github_runner_id, listener, busy, managed, failing,
			   version, labels_json, first_seen_at, last_seen_at, drain, signalled_at, interrupted, identity_source, service_scope_hint,
			   exposed, service_state, no_default_labels, idle_at, idle_since, quiet_since, busy_since)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(machine_id, root_hash) DO UPDATE SET name = excluded.name, scope = excluded.scope,
			   github_runner_id = excluded.github_runner_id, listener = excluded.listener, busy = excluded.busy,
			   managed = excluded.managed, failing = excluded.failing, version = excluded.version,
			   labels_json = excluded.labels_json, last_seen_at = excluded.last_seen_at, drain = excluded.drain,
			   signalled_at = excluded.signalled_at, interrupted = excluded.interrupted,
			   identity_source = excluded.identity_source, service_scope_hint = excluded.service_scope_hint,
			   exposed = excluded.exposed, service_state = excluded.service_state, no_default_labels = excluded.no_default_labels,
			   idle_since = CASE WHEN excluded.idle_at IS NULL THEN runners.idle_since
			     WHEN runners.busy = 0 AND runners.idle_at = runners.last_seen_at AND runners.last_seen_at >= ? AND runners.idle_since BETWEEN ? AND ? THEN runners.idle_since
			     ELSE excluded.idle_since END,
			   quiet_since = CASE WHEN excluded.idle_at IS NULL THEN runners.quiet_since
			     WHEN runners.busy = 0 AND runners.idle_at = runners.last_seen_at AND runners.last_seen_at >= ? AND runners.quiet_since BETWEEN ? AND ? THEN runners.quiet_since
			     ELSE excluded.idle_since END,
			   busy_since = CASE WHEN runners.busy = 1 AND excluded.busy = 1 AND runners.last_seen_at BETWEEN ? AND ? AND runners.busy_since BETWEEN ? AND ? THEN runners.busy_since
			     ELSE excluded.busy_since END,
			   idle_at = COALESCE(excluded.idle_at, runners.idle_at)`,
			machineID, r.RootHash, r.Name, r.Scope, gid, r.Listener, r.Busy, r.Managed, r.Failing,
			r.Version, string(lj), Unix(now), Unix(now), r.Drain, nullTimePtr(r.SignalledAt), r.Interrupted, r.IdentitySource, r.ServiceScopeHint,
			exposedColumn(r), r.ServiceState, r.NoDefaultLabels, idle, idle, idle, busy, goesOn, booted, Unix(now), // idle since a time to come: the clock was set back
			reported, booted, Unix(now), // a gap between reports ends no quiet time, a boot does
			goesOn, Unix(now.Add(ClockSlack)), booted, Unix(now)) // busy since: as idle since, but not from a last report to come either
		if err != nil {
			return false, err
		}
	}
	var gone []GoneRunner
	for root, old := range existing {
		if !seen[root] {
			gone = append(gone, GoneRunner{MachineID: machineID, RootHash: root, Name: old.name, Scope: old.scope, ID: old.gid, At: now.UTC()})
			reports[previousRunnerEvidence(old.runnerState(), windows)] = struct{}{}
			if err := dropRunners(ctx, tx, machineID, root, now); err != nil {
				return false, err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM runners WHERE machine_id = ? AND root_hash = ?`, machineID, root); err != nil {
				return false, err
			}
		}
	}
	if err := noteGone(ctx, tx, now, machineID, gone, runners); err != nil {
		return false, err
	}
	return changed, retrySnapshotServiceJobs(ctx, tx, now, reports)
}

// provesIdle reports whether r shows a runner without a job (SPEC.md §3.1
// "Probably finished"): its listener is up, it has no worker, and the agent
// could see it. Where Windows denies the agent a runner's service, the agent
// reports the service by name, with a listener and never a worker, flagged
// unknown, and the real listener and worker as another runner with neither
// name nor id. While one such runner is busy, its job may be any runner's, so
// replaceRunners takes no idle report of that heartbeat as proof.
func provesIdle(r api.RunnerState) bool {
	return r.Listener && !r.Busy && !slices.Contains(r.Exposed, api.ExposedUnknown)
}

// exposedColumn stores an observed runner's exposure codes comma-joined;
// a managed runner never carries them.
func exposedColumn(r api.RunnerState) string {
	if r.Managed {
		return ""
	}
	return strings.Join(r.Exposed, ",")
}

func nullTimePtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return Unix(*t)
}

func nullInt(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

// Refusal is one heartbeat the server refused with 426 (SPEC.md §9.1).
type Refusal struct {
	ProtocolVersion int     // as sent; 1 for a missing or zero value
	AgentVersion    *string // host.agent_version when it was a readable string; nil leaves the stored one
	Reason          string  // api.ReasonAgentTooOld | api.ReasonAgentTooNew
}

// RecordRefusal stores a refused heartbeat for a live machine, in one
// transaction: only the protocol, the agent version when readable, the
// reason and both times. Samples, the runner snapshot, other host facts and
// last_seen_at are untouched. It is recorded only when its receipt time is
// not earlier than the last accepted heartbeat. It returns ErrNotFound when
// the machine is revoked or gone.
func (s *Store) RecordRefusal(ctx context.Context, machineID string, now time.Time, r Refusal) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var live int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM machines WHERE id = ? AND revoked_at IS NULL AND token_hash IS NOT NULL`, machineID).Scan(&live); err != nil {
		return err
	}
	if live == 0 {
		return ErrNotFound
	}
	var version any
	if r.AgentVersion != nil {
		version = *r.AgentVersion
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE machines SET protocol_version = ?, agent_version = COALESCE(?, agent_version),
		        rejected_since = CASE WHEN rejected_reason = ? AND rejected_since IS NOT NULL THEN rejected_since ELSE ? END,
		        rejected_reason = ?, rejected_last_at = ?
		 WHERE id = ? AND (last_seen_at IS NULL OR last_seen_at <= ?)`,
		max(r.ProtocolVersion, 1), version, r.Reason, Unix(now), r.Reason, Unix(now), machineID, Unix(now)); err != nil {
		return err
	}
	return tx.Commit()
}

// boolInt stores a Go bool in an INTEGER 0/1 column.
func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
