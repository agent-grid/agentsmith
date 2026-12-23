package store

import (
	"cmp"
	"context"
	"database/sql"
	"slices"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// Job usage (SPEC.md §3.3 "Usage per job"): one row per busy interval of a
// runner, attributed here to the GitHub job it ran.

// JobUsageUnmatchedRetention is how long a record no job matches is kept.
const JobUsageUnmatchedRetention = 7 * 24 * time.Hour

// A Worker starts within seconds of its job. A job that started longer before
// the record (Slack, seconds: mostly clock skew) or after it (Lead) is
// another one: a short job can lie wholly inside a record's last tick.
const (
	jobUsageStartSlack = 120
	jobUsageStartLead  = 10
)

// recordJobUsage stores a heartbeat's records and returns the highest seq,
// for the acknowledgement. A record that is a duplicate, or that lies outside
// the times kept, is acknowledged too: sending it again changes nothing.
func recordJobUsage(ctx context.Context, tx *sql.Tx, machineID string, now, agentSent time.Time, recs []api.JobUsage) (recorded int64, stored bool, err error) {
	var skew time.Duration
	if !agentSent.IsZero() {
		skew = now.Sub(agentSent)
	}
	for _, u := range recs {
		recorded = max(recorded, u.Seq)
		start, end := u.StartedAt.Add(skew), u.EndedAt.Add(skew)
		if end.Before(start) || start.Before(now.Add(-JobUsageUnmatchedRetention)) || end.After(now.Add(SampleMaxFuture)) {
			continue
		}
		var gid any
		if u.GitHubRunnerID != 0 {
			gid = u.GitHubRunnerID
		}
		// The key is the start on the agent's clock: the corrected one
		// moves a little with every resend.
		res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO job_usage (machine_id, root_hash, agent_started_ms, runner_name, github_runner_id,
			started_ms, ended_ms, cpu_s, peak_cores, mem_peak, mem_avg, mem_peak_sampled, swap_peak, swap_peak_sampled, disk_read, disk_written, partial)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			machineID, u.RootHash, u.StartedAt.UnixMilli(), u.Name, gid, start.UnixMilli(), end.UnixMilli(), u.CPUS, u.PeakCores,
			clampU64(u.MemPeak), clampU64(u.MemAvg), u.MemPeakSampled, nullU64(u.SwapPeak), u.SwapPeakSampled,
			nullU64(u.DiskReadBytes), nullU64(u.DiskWrittenBytes), u.Partial)
		if err != nil {
			return 0, false, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			stored = true
		}
	}
	return recorded, stored, nil
}

func nullU64(p *uint64) any {
	if p == nil {
		return nil
	}
	return clampU64(*p)
}

// Scopes of matchJobUsage: what may have become matchable.
const (
	usageOfMachine = "u.machine_id=?" // its records arrived, or its jobs were attributed
	usageOfRun     = "j.run_id=?"     // its jobs were synced
)

// matchJobUsage gives each unmatched record in scope the finished job on the
// same machine and runner that began with it and overlaps it most, one job per
// record. The overlap must cover at least half of the job: a record whose own job is not
// synced yet must not take the next one, which its last seconds can touch.
// Open jobs are left for a later pass: until GitHub says when they ended,
// any later interval would seem to overlap them.
func matchJobUsage(ctx context.Context, tx *sql.Tx, scope string, arg any) error {
	// GitHub's times are whole seconds: a job lasts to the end of its last.
	const overlap = `(MIN(u.ended_ms, (j.completed_at+1)*1000) - MAX(u.started_ms, j.started_at*1000))`
	rows, err := tx.QueryContext(ctx, `SELECT u.id, j.id, `+overlap+` FROM job_usage u JOIN jobs j ON j.machine_id=u.machine_id
		AND j.started_at BETWEEN u.started_ms/1000-? AND u.started_ms/1000+?
		WHERE u.job_id IS NULL AND `+scope+` AND j.status='completed' AND j.completed_at>=j.started_at AND `+notCopied("j.")+`
		AND ((u.github_runner_id IS NOT NULL AND u.github_runner_id=j.runner_id) OR (u.runner_name<>'' AND u.runner_name=j.runner_name))
		AND NOT EXISTS (SELECT 1 FROM runners r WHERE r.machine_id=u.machine_id AND r.root_hash=u.root_hash AND NOT `+runnerScopeFits("r")+`)
		AND NOT EXISTS (SELECT 1 FROM job_usage x WHERE x.job_id=j.id)
		AND `+overlap+`*2 >= (j.completed_at+1-j.started_at)*1000`, jobUsageStartSlack, jobUsageStartLead, arg)
	if err != nil {
		return err
	}
	type pair struct{ usage, job, overlap int64 }
	var pairs []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.usage, &p.job, &p.overlap); err != nil {
			rows.Close()
			return err
		}
		pairs = append(pairs, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	slices.SortFunc(pairs, func(a, b pair) int {
		return cmp.Or(cmp.Compare(b.overlap, a.overlap), cmp.Compare(a.usage, b.usage), cmp.Compare(a.job, b.job))
	})
	usages, jobs := map[int64]bool{}, map[int64]bool{}
	for _, p := range pairs {
		if usages[p.usage] || jobs[p.job] {
			continue
		}
		usages[p.usage], jobs[p.job] = true, true
		if _, err := tx.ExecContext(ctx, `UPDATE job_usage SET job_id=? WHERE id=?`, p.job, p.usage); err != nil {
			return err
		}
	}
	return nil
}

const jobUsageCols = `job_id, started_ms, ended_ms, cpu_s, peak_cores, mem_peak, mem_avg, mem_peak_sampled, swap_peak, swap_peak_sampled, disk_read, disk_written, partial`

// JobUsage is what these jobs used, by job id; a job not measured is absent.
func (s *Store) JobUsage(ctx context.Context, ids []int64) (map[int64]api.JobUsageStats, error) {
	out := map[int64]api.JobUsageStats{}
	for part := range slices.Chunk(ids, 500) {
		args := make([]any, len(part))
		for i, id := range part {
			args[i] = id
		}
		if err := s.jobUsage(ctx, out, `job_id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(part)), ",")+`)`, args...); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// JobUsageSince is what every job that began at or after from used, by job id.
func (s *Store) JobUsageSince(ctx context.Context, from time.Time) (map[int64]api.JobUsageStats, error) {
	out := map[int64]api.JobUsageStats{}
	// The slack covers clock skew; callers look up the jobs they read.
	return out, s.jobUsage(ctx, out, `job_id IS NOT NULL AND started_ms>=?`, from.UnixMilli()-jobUsageStartSlack*1000)
}

func (s *Store) jobUsage(ctx context.Context, out map[int64]api.JobUsageStats, where string, args ...any) error {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+jobUsageCols+` FROM job_usage WHERE `+where, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, start, end int64
		var swap, read, written sql.NullInt64
		var u api.JobUsageStats
		if err := rows.Scan(&id, &start, &end, &u.CPUS, &u.PeakCores, &u.MemPeak, &u.MemAvg, &u.MemPeakSampled, &swap, &u.SwapPeakSampled,
			&read, &written, &u.Partial); err != nil {
			return err
		}
		u.StartedAt, u.EndedAt = time.UnixMilli(start).UTC(), time.UnixMilli(end).UTC()
		if end > start {
			u.AvgCores = u.CPUS / (float64(end-start) / 1000)
		}
		for _, f := range []struct {
			from sql.NullInt64
			to   **uint64
		}{{swap, &u.SwapPeak}, {read, &u.DiskReadBytes}, {written, &u.DiskWrittenBytes}} {
			if f.from.Valid {
				v := uint64(f.from.Int64)
				*f.to = &v
			}
		}
		out[id] = u
	}
	return rows.Err()
}
