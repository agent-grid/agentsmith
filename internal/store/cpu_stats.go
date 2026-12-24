package store

import (
	"database/sql"

	"github.com/agent-grid/agentsmith/internal/api"
)

// cpuColumns are the columns of a sample's CPUStats, in the order of cpuArgs
// and cpuRow.
const cpuColumns = `cpu_seconds, cpu_max_pct, cpu_saturated_pct, cpu_user_pct, cpu_system_pct, cpu_iowait_pct, cpu_steal_pct, run_queue_max, cpu_cores`

// cpuBucketSQL aggregates a bucket's highest CPU and its saturated share. A
// sample without CPUStats has only its 10 s average, and no share.
const cpuBucketSQL = `MAX(MAX(cpu_pct, COALESCE(cpu_max_pct, 0))), SUM(cpu_saturated_pct * cpu_seconds) / SUM(cpu_seconds)`

// cpuArgs are the values of cpuColumns, all NULL without stats.
func cpuArgs(c *api.CPUStats) []any {
	if c == nil {
		return make([]any, 9)
	}
	var cores []byte
	for _, list := range [][]int{c.CoresAvg, c.CoresMax} {
		for _, v := range list {
			cores = append(cores, byte(v))
		}
	}
	return []any{c.Seconds, c.MaxPct, c.SaturatedPct, c.UserPct, c.SystemPct, c.IOWaitPct, c.StealPct, nullInt(c.RunQueueMax), cores}
}

// cpuRow scans cpuColumns.
type cpuRow struct {
	seconds, max, saturated, user, system sql.NullFloat64
	iowait, steal                         *float64
	queue                                 sql.NullInt64
	cores                                 []byte
}

func (r *cpuRow) dest() []any {
	return []any{&r.seconds, &r.max, &r.saturated, &r.user, &r.system, &r.iowait, &r.steal, &r.queue, &r.cores}
}

func (r *cpuRow) stats() *api.CPUStats {
	if !r.seconds.Valid {
		return nil
	}
	c := &api.CPUStats{Seconds: r.seconds.Float64, MaxPct: r.max.Float64, SaturatedPct: r.saturated.Float64,
		UserPct: r.user.Float64, SystemPct: r.system.Float64, IOWaitPct: r.iowait, StealPct: r.steal, RunQueueMax: intPtr(r.queue)}
	n := len(r.cores) / 2
	for i := range n {
		c.CoresAvg, c.CoresMax = append(c.CoresAvg, int(r.cores[i])), append(c.CoresMax, int(r.cores[n+i]))
	}
	return c
}
