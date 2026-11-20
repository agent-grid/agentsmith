package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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
	RunnersChanged  bool // a runner appeared or its name, scope or GitHub id changed
}

// ApplyHeartbeat records one heartbeat for a machine in one transaction:
// host facts and last_seen_at (server receipt time now), samples within
// [now-7d, now+5m] (deduplicated on time), and, when runnersOK and sentAt is
// not older than the stored snapshot, the runner set keyed by root hash.
// It returns ErrNotFound when the machine is revoked or gone.
func (s *Store) ApplyHeartbeat(ctx context.Context, machineID string, now time.Time, hb api.Heartbeat) (HeartbeatResult, error) {
	var out HeartbeatResult
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback() }()

	// Liveness and host facts come from the newest receipt: a heartbeat that
	// commits after a later one never moves last_seen_at backwards.
	h := hb.Host
	res, err := tx.ExecContext(ctx,
		`UPDATE machines SET hostname = ?, os = ?, arch = ?, cpu_model = ?, cores = ?, mem_total = ?, kernel = ?,
		        uptime_s = ?, agent_version = ?, last_seen_at = ?
		 WHERE id = ? AND revoked_at IS NULL AND token_hash IS NOT NULL
		   AND (last_seen_at IS NULL OR last_seen_at <= ?)`,
		h.Hostname, h.OS, h.Arch, h.CPUModel, h.Cores, clampU64(h.MemTotal), h.Kernel,
		clampU64(h.UptimeS), h.AgentVersion, Unix(now), machineID, Unix(now))
	if err := oneRow(res, err); errors.Is(err, ErrNotFound) {
		var live int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM machines WHERE id = ? AND revoked_at IS NULL AND token_hash IS NOT NULL`, machineID).Scan(&live); err != nil {
			return out, err
		}
		if live == 0 {
			return out, ErrNotFound
		}
	} else if err != nil {
		return out, err
	}

	if len(hb.Samples) > 0 {
		stmt, err := tx.PrepareContext(ctx,
			`INSERT OR IGNORE INTO samples (machine_id, t, cpu_pct, load1, load5, load15, mem_used, swap_used,
			   disk_total, disk_used, runners_online, runners_busy) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return out, err
		}
		defer stmt.Close()
		lo, hi := now.Add(-SampleRetention), now.Add(SampleMaxFuture)
		for _, sm := range hb.Samples {
			if sm.T.Before(lo) || sm.T.After(hi) {
				continue
			}
			r, err := stmt.ExecContext(ctx, machineID, Unix(sm.T), sm.CPUPct, sm.Load1, sm.Load5, sm.Load15,
				clampU64(sm.MemUsed), clampU64(sm.SwapUsed), clampU64(sm.DiskTotal), clampU64(sm.DiskUsed),
				nullInt(sm.RunnersOnline), nullInt(sm.RunnersBusy))
			if err != nil {
				return out, err
			}
			if n, _ := r.RowsAffected(); n > 0 {
				out.SamplesStored++
			}
		}
	}

	if hb.RunnersOK {
		var storedSent sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT runners_sent_at FROM machines WHERE id = ?`, machineID).Scan(&storedSent); err != nil {
			return out, err
		}
		if !storedSent.Valid || Unix(hb.SentAt) >= storedSent.Int64 {
			changed, err := replaceRunners(ctx, tx, machineID, now, hb.Runners)
			if err != nil {
				return out, err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE machines SET runners_sent_at = ? WHERE id = ?`, Unix(hb.SentAt), machineID); err != nil {
				return out, err
			}
			out.SnapshotApplied, out.RunnersChanged = true, changed
		}
	}
	return out, tx.Commit()
}

type runnerKey struct {
	name, scope string
	gid         int64
}

func replaceRunners(ctx context.Context, tx *sql.Tx, machineID string, now time.Time, runners []api.RunnerState) (changed bool, err error) {
	existing := map[string]runnerKey{}
	rows, err := tx.QueryContext(ctx, `SELECT root_hash, name, scope, github_runner_id FROM runners WHERE machine_id = ?`, machineID)
	if err != nil {
		return false, err
	}
	for rows.Next() {
		var root string
		var k runnerKey
		var gid sql.NullInt64
		if err := rows.Scan(&root, &k.name, &k.scope, &gid); err != nil {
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
	for _, r := range runners {
		seen[r.RootHash] = true
		if old, ok := existing[r.RootHash]; !ok || old != (runnerKey{r.Name, r.Scope, r.GitHubRunnerID}) {
			changed = true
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
		_, err := tx.ExecContext(ctx,
			`INSERT INTO runners (machine_id, root_hash, name, scope, github_runner_id, listener, busy, managed, failing,
			   version, labels_json, first_seen_at, last_seen_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(machine_id, root_hash) DO UPDATE SET name = excluded.name, scope = excluded.scope,
			   github_runner_id = excluded.github_runner_id, listener = excluded.listener, busy = excluded.busy,
			   managed = excluded.managed, failing = excluded.failing, version = excluded.version,
			   labels_json = excluded.labels_json, last_seen_at = excluded.last_seen_at`,
			machineID, r.RootHash, r.Name, r.Scope, gid, r.Listener, r.Busy, r.Managed, r.Failing,
			r.Version, string(lj), Unix(now), Unix(now))
		if err != nil {
			return false, err
		}
	}
	for root := range existing {
		if !seen[root] {
			if _, err := tx.ExecContext(ctx, `DELETE FROM runners WHERE machine_id = ? AND root_hash = ?`, machineID, root); err != nil {
				return false, err
			}
		}
	}
	return changed, nil
}

func nullInt(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}
