package store

import (
	"context"
	"database/sql"

	"github.com/agent-grid/agentsmith/internal/api"
)

// cpuColumns are the columns of a sample's CPUStats, in the order of cpuArgs
// and cpuRow.
const cpuColumns = `cpu_seconds, cpu_max_pct, cpu_saturated_pct, cpu_user_pct, cpu_system_pct, cpu_iowait_pct, cpu_steal_pct, run_queue_max`

// cpuBucketSQL aggregates a bucket's highest CPU and its saturated share. A
// sample without CPUStats has only its 10 s average, and no share.
const cpuBucketSQL = `MAX(MAX(cpu_pct, COALESCE(cpu_max_pct, 0))), SUM(cpu_saturated_pct * cpu_seconds) / SUM(cpu_seconds)`

// cpuArgs are the values of cpuColumns, all NULL without stats.
func cpuArgs(c *api.CPUStats) []any {
	if c == nil {
		return make([]any, 8)
	}
	return []any{c.Seconds, c.MaxPct, c.SaturatedPct, c.UserPct, c.SystemPct, c.IOWaitPct, c.StealPct, nullInt(c.RunQueueMax)}
}

// storeCores keeps the cores of a machine's sample at t, unless it has those of
// a newer one.
func storeCores(ctx context.Context, tx *sql.Tx, machineID string, t int64, c *api.CPUStats) error {
	if c == nil || len(c.CoresAvg) == 0 {
		return nil
	}
	var cores []byte
	for _, list := range [][]int{c.CoresAvg, c.CoresMax} {
		for _, v := range list {
			cores = append(cores, byte(v))
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE machines SET cpu_cores = ?, cpu_cores_t = ? WHERE id = ? AND (cpu_cores_t IS NULL OR cpu_cores_t < ?)`,
		cores, t, machineID, t)
	return err
}

// cpuRow scans cpuColumns.
type cpuRow struct {
	seconds, max, saturated, user, system sql.NullFloat64
	iowait, steal                         *float64
	queue                                 sql.NullInt64
}

func (r *cpuRow) dest() []any {
	return []any{&r.seconds, &r.max, &r.saturated, &r.user, &r.system, &r.iowait, &r.steal, &r.queue}
}

// stats are the row's, with cores as storeCores wrote them.
func (r *cpuRow) stats(cores []byte) *api.CPUStats {
	if !r.seconds.Valid {
		return nil
	}
	c := &api.CPUStats{Seconds: r.seconds.Float64, MaxPct: r.max.Float64, SaturatedPct: r.saturated.Float64,
		UserPct: r.user.Float64, SystemPct: r.system.Float64, IOWaitPct: r.iowait, StealPct: r.steal, RunQueueMax: intPtr(r.queue)}
	n := len(cores) / 2
	for i := range n {
		c.CoresAvg, c.CoresMax = append(c.CoresAvg, int(cores[i])), append(c.CoresMax, int(cores[n+i]))
	}
	return c
}
