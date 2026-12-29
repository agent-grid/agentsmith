package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// LatestSample returns a machine's newest sample, or nil when it has none.
func (s *Store) LatestSample(ctx context.Context, machineID string) (*api.Sample, error) {
	var sm api.Sample
	var t, mem, swap, dt, du int64
	var on, busy sql.NullInt64
	var disks sql.NullString
	var cpu cpuRow
	var cores []byte
	var pressure api.Pressure
	err := s.DB.QueryRowContext(ctx,
		`SELECT t, cpu_pct, load1, load5, load15, mem_used, swap_used, disk_total, disk_used, runners_online, runners_busy, disks_json, `+cpuColumns+`, `+pressureColumns+`,
		   (SELECT cpu_cores FROM machines WHERE id = machine_id AND cpu_cores_t = t)
		 FROM samples WHERE machine_id = ? ORDER BY t DESC LIMIT 1`, machineID).
		Scan(append([]any{&t, &sm.CPUPct, &sm.Load1, &sm.Load5, &sm.Load15, &mem, &swap, &dt, &du, &on, &busy, &disks}, slices.Concat(cpu.dest(), pressureDest(&pressure), []any{&cores})...)...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sm.T = Time(t)
	sm.MemUsed, sm.SwapUsed, sm.DiskTotal, sm.DiskUsed = uint64(max(mem, 0)), uint64(max(swap, 0)), uint64(max(dt, 0)), uint64(max(du, 0))
	sm.RunnersOnline, sm.RunnersBusy = intPtr(on), intPtr(busy)
	sm.CPU = cpu.stats(cores)
	if pressure != (api.Pressure{}) {
		sm.Pressure = &pressure
	}
	if disks.Valid {
		if err := json.Unmarshal([]byte(disks.String), &sm.Disks); err != nil {
			return nil, err
		}
	}
	return &sm, nil
}

// disksJSON is a sample's disks_json: NULL without a list.
func disksJSON(d []api.DiskMount) (any, error) {
	if len(d) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(d)
	return string(b), err
}

// MountFullSince is the first sample of the trailing run, within [since,
// until], in which mount was at least pct % full, or nil. Samples without a
// disk list say nothing about it and neither end nor extend the run. It reads
// newest first and stops where the run does.
func (s *Store) MountFullSince(ctx context.Context, machineID, mount string, pct float64, since, until time.Time) (*time.Time, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT t, disks_json FROM samples
		 WHERE machine_id = ? AND t >= ? AND t <= ? AND disks_json IS NOT NULL ORDER BY t DESC`,
		machineID, Unix(since), Unix(until))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var at *time.Time
	for rows.Next() {
		var t int64
		var raw string
		if err := rows.Scan(&t, &raw); err != nil {
			return nil, err
		}
		var disks []api.DiskMount
		if err := json.Unmarshal([]byte(raw), &disks); err != nil {
			return nil, err
		}
		full := false
		for _, d := range disks {
			full = full || d.Mount == mount && d.Total > 0 && float64(d.Used)/float64(d.Total)*100 >= pct
		}
		if !full {
			break
		}
		at = new(Time(t))
	}
	return at, rows.Err()
}

// LastDisks is the newest disk list that the machine gave, however old.
func (s *Store) LastDisks(ctx context.Context, machineID string) (disks []api.DiskMount, err error) {
	var raw string
	err = s.DB.QueryRowContext(ctx, `SELECT disks_json FROM samples WHERE machine_id = ? AND disks_json IS NOT NULL ORDER BY t DESC LIMIT 1`, machineID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err == nil {
		err = json.Unmarshal([]byte(raw), &disks)
	}
	return disks, err
}

func intPtr(v sql.NullInt64) *int {
	if !v.Valid {
		return nil
	}
	i := int(v.Int64)
	return &i
}

// UtilSample is the slice of a sample that utilization and sparklines need.
// Online and Busy are nil when discovery failed at that tick.
type UtilSample struct {
	T         int64
	CPUPct    float64
	MemUsed   uint64
	SwapUsed  uint64
	DiskUsed  uint64
	DiskTotal uint64
	Online    *int
	Busy      *int
	// MemStallPct and MemLevel are api.Pressure's MemSomePct and MemLevel.
	MemStallPct *float64
	MemLevel    *int
}

// UtilSamples returns a machine's samples in [since, until], oldest first.
// until bounds the window at the request time: heartbeats may carry samples
// a few minutes ahead of the server clock, and those are not in "the last
// 24 h" yet.
func (s *Store) UtilSamples(ctx context.Context, machineID string, since, until time.Time) ([]UtilSample, error) {
	rows, err := s.DB.QueryContext(ctx,
		`SELECT t, cpu_pct, mem_used, swap_used, disk_used, disk_total, runners_online, runners_busy, psi_mem_some, mem_level FROM samples
		 WHERE machine_id = ? AND t >= ? AND t <= ? ORDER BY t`,
		machineID, Unix(since), Unix(until))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UtilSample
	for rows.Next() {
		var u UtilSample
		var on, busy sql.NullInt64
		if err := rows.Scan(&u.T, &u.CPUPct, &u.MemUsed, &u.SwapUsed, &u.DiskUsed, &u.DiskTotal, &on, &busy, &u.MemStallPct, &u.MemLevel); err != nil {
			return nil, err
		}
		u.Online, u.Busy = intPtr(on), intPtr(busy)
		out = append(out, u)
	}
	return out, rows.Err()
}

// SeriesBuckets averages a machine's samples since `since` into buckets of
// the given size, oldest first. memTotal converts memory to a percentage.
// busy_runners averages only samples whose counts are known.
func (s *Store) SeriesBuckets(ctx context.Context, machineID string, since time.Time, bucket time.Duration, memTotal uint64) ([]api.SamplePt, error) {
	b := int64(bucket / time.Second)
	if b < 1 {
		b = 1
	}
	rows, err := s.DB.QueryContext(ctx,
		`SELECT (t / ?) * ? AS bt, AVG(cpu_pct), `+cpuBucketSQL+`, AVG(mem_used), AVG(load1), AVG(runners_busy), COUNT(*), `+pressureBucketSQL+`
		 FROM samples WHERE machine_id = ? AND t >= ? GROUP BY bt ORDER BY bt`,
		b, b, machineID, Unix(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.SamplePt{}
	for rows.Next() {
		var p api.SamplePt
		var bt int64
		var mem float64
		var busy sql.NullFloat64
		if err := rows.Scan(&bt, &p.CPUPct, &p.CPUMaxPct, &p.CPUSaturatedPct, &mem, &p.Load1, &busy, &p.Samples,
			&p.PSICPUPct, &p.PSIMemPct, &p.PSIIOPct, &p.SwapInBps, &p.SwapOutBps, &p.MemLevel, &p.Thermal); err != nil {
			return nil, err
		}
		p.T = Time(bt)
		if memTotal > 0 {
			p.MemPct = mem / float64(memTotal) * 100
		}
		p.BusyRunners = busy.Float64
		out = append(out, p)
	}
	return out, rows.Err()
}

// JanitorResult counts what one janitor pass deleted.
type JanitorResult struct {
	Samples, QueueSamples, DroppedRunners, JobUsage, ScalerActions, ScalerStops, Sessions, JoinTokens int64
}

// Janitor archives expiring samples and deletes dropped runners older than SampleRetention, job
// usage no job matched within JobUsageUnmatchedRetention,
// scaler rows decided and over for ScalerRetention, expired sessions and join tokens that expired or have no uses left.
func (s *Store) Janitor(ctx context.Context, now time.Time) (JanitorResult, error) {
	var out JanitorResult
	steps := []struct {
		q   string
		arg int64
		n   *int64
	}{
		{`DELETE FROM dropped_runners WHERE dropped_at < ?`, Unix(now.Add(-SampleRetention)), &out.DroppedRunners},
		{`DELETE FROM job_usage WHERE job_id IS NULL AND ended_ms < ?*1000`, Unix(now.Add(-JobUsageUnmatchedRetention)), &out.JobUsage},
		{`DELETE FROM scaler_actions WHERE at < ?1 AND ended_at < ?1 AND NOT (kind = 'auto' AND ended_at = 0)`, Unix(now.Add(-ScalerRetention)), &out.ScalerActions},
		// One that may still work, that may yet be sent or whose hold is not
		// closed stays. Those never sent are many: each check that says no is one.
		{`DELETE FROM scaler_stops WHERE state IN ('off', 'refused', 'never_sent') AND ended_at < CASE state WHEN 'never_sent' THEN ?1 + ` + neverSentSooner + ` ELSE ?1 END
			AND NOT EXISTS (SELECT 1 FROM scaler_holds h WHERE h.id = scaler_stops.hold_id AND h.phase <> 'closed')`, Unix(now.Add(-ScalerRetention)), &out.ScalerStops},
		{`DELETE FROM sessions WHERE expires_at <= ?`, Unix(now), &out.Sessions},
		// Short codes stay a day past expiry so the dashboard can still say
		// who used one; long tokens go as soon as they are dead.
		{`DELETE FROM join_tokens WHERE (kind <> 'short' AND (expires_at <= ?1 OR uses_left <= 0)) OR (kind = 'short' AND expires_at <= ?1 - 86400)`, Unix(now), &out.JoinTokens},
	}
	for _, st := range steps {
		res, err := s.DB.ExecContext(ctx, st.q, st.arg)
		if err != nil {
			return out, err
		}
		*st.n, _ = res.RowsAffected()
	}
	err := s.archiveOverview(ctx, now, &out)
	return out, err
}

// SampleNear returns the runner counts of the machine's sample nearest t
// within ±within, or nils when there is none (SPEC.md §3.5 placement).
func (s *Store) SampleNear(ctx context.Context, machineID string, t time.Time, within time.Duration) (online, busy *int, err error) {
	var on, bu sql.NullInt64
	err = s.DB.QueryRowContext(ctx, `SELECT runners_online, runners_busy FROM samples WHERE machine_id = ? AND t BETWEEN ? AND ?
		ORDER BY ABS(t - ?), t LIMIT 1`, machineID, Unix(t.Add(-within)), Unix(t.Add(within)), Unix(t)).Scan(&on, &bu)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	return intPtr(on), intPtr(bu), nil
}
