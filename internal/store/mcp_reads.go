package store

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// SeriesPoint is one bucket of a machine's series for the MCP get_machine
// tool (SPEC.md §5.5): SeriesBuckets plus disk use.
type SeriesPoint struct {
	T         time.Time
	CPUPct    float64
	CPUMaxPct float64 // highest second in the bucket, or 10 s average from an older agent
	// CPUSaturatedPct is nil when no sample in the bucket has CPUStats.
	CPUSaturatedPct *float64
	MemPct          *float64 // nil when the machine's memory total is unknown
	DiskPct         *float64 // nil when no sample in the bucket has a disk total
	Load1           *float64 // nil when no sample in the bucket has a load (Windows)
	BusyRunners     *float64 // nil when runner discovery failed throughout
	// Pressure as api.SamplePt has it, nil without a value in the bucket.
	PSICPUPct, PSIMemPct, PSIIOPct, SwapInBps, SwapOutBps *float64
	MemLevel, Thermal                                     *int
}

// MachineSeries averages a machine's samples since `since` per bucket,
// oldest first; buckets without samples are left out.
func (s *Store) MachineSeries(ctx context.Context, machineID string, since time.Time, bucket time.Duration, memTotal uint64) ([]SeriesPoint, error) {
	b := max(int64(bucket/time.Second), 1)
	rows, err := s.DB.QueryContext(ctx,
		`SELECT (t / ?) * ? AS bt, AVG(cpu_pct), `+cpuBucketSQL+`, AVG(mem_used), AVG(load1), AVG(runners_busy),
		        AVG(CASE WHEN disk_total > 0 THEN MIN(100.0, disk_used * 100.0 / disk_total) END), `+pressureBucketSQL+`
		 FROM samples WHERE machine_id = ? AND t >= ? GROUP BY bt ORDER BY bt`,
		b, b, machineID, Unix(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SeriesPoint{}
	for rows.Next() {
		var p SeriesPoint
		var bt int64
		var mem float64
		var busy, disk sql.NullFloat64
		if err := rows.Scan(&bt, &p.CPUPct, &p.CPUMaxPct, &p.CPUSaturatedPct, &mem, &p.Load1, &busy, &disk,
			&p.PSICPUPct, &p.PSIMemPct, &p.PSIIOPct, &p.SwapInBps, &p.SwapOutBps, &p.MemLevel, &p.Thermal); err != nil {
			return nil, err
		}
		p.T = Time(bt)
		if memTotal > 0 {
			v := min(100, mem/float64(memTotal)*100)
			p.MemPct = &v
		}
		if busy.Valid {
			p.BusyRunners = &busy.Float64
		}
		if disk.Valid {
			p.DiskPct = &disk.Float64
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// QueuedNow is QueuedSummary's answer.
type QueuedNow struct {
	Jobs     int
	Oldest   time.Time // when the longest-waiting one was created
	OldestID int64
	// EarlierRead: those of Jobs a sync before the last one read.
	EarlierRead *api.EarlierRead
}

// QueuedSummary counts the jobs queued now (created since from) and finds
// the one waiting longest, over every queued job, not a page of them. repo
// and workflow filter when set.
// repos, when set, is the project filter (canonical names): only their
// queued jobs count, like the rows (SPEC §7.1).
func (s *Store) QueuedSummary(ctx context.Context, from time.Time, repo, workflow string, repos ...string) (out QueuedNow, err error) {
	// Queued at the last successful sync: now, or last known while the sync
	// is stale (SPEC.md §3.1); the caller says which.
	fresh, err := s.jobFreshness(ctx)
	if err != nil || fresh.lastSuccess.IsZero() {
		return out, err
	}
	where := `status='queued' AND conclusion<>'skipped' AND created_at>=? AND ` + fresh.known("jobs")
	args := []any{Unix(from)}
	if repo != "" {
		where += ` AND repo=?`
		args = append(args, strings.ToLower(repo))
	}
	if len(repos) > 0 {
		where += ` AND repo IN (` + strings.TrimSuffix(strings.Repeat("?,", len(repos)), ",") + `)`
		for _, r := range repos {
			args = append(args, strings.ToLower(r))
		}
	}
	if workflow != "" {
		where += ` AND workflow_name=?`
		args = append(args, workflow)
	}
	var earlier int
	var readAt sql.NullInt64
	if err = s.DB.QueryRowContext(ctx, `SELECT COUNT(*),COUNT(CASE WHEN earlier THEN 1 END),MIN(CASE WHEN earlier THEN synced_at END)
		FROM (SELECT synced_at,`+fresh.earlier("jobs")+` AS earlier FROM jobs WHERE `+where+`)`, args...).Scan(&out.Jobs, &earlier, &readAt); err != nil || out.Jobs == 0 {
		return out, err
	}
	out.EarlierRead = earlierRead(earlier, readAt)
	var created int64
	err = s.DB.QueryRowContext(ctx, `SELECT id, created_at FROM jobs WHERE `+where+` ORDER BY created_at, id LIMIT 1`, args...).Scan(&out.OldestID, &created)
	out.Oldest = Time(created)
	return out, err
}
