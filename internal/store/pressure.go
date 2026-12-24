package store

import "github.com/agent-grid/agentsmith/internal/api"

// pressureColumns are the columns of a sample's Pressure, in the order of
// pressureArgs and pressureDest.
const pressureColumns = `psi_cpu_some, psi_mem_some, psi_mem_full, psi_io_some, psi_io_full, swap_in_bps, swap_out_bps, mem_level, thermal_level`

// pressureBucketSQL aggregates a bucket: averages, and the highest of the two
// levels. Samples without a value do not count, and none at all gives NULL.
const pressureBucketSQL = `AVG(psi_cpu_some), AVG(psi_mem_some), AVG(psi_io_some), AVG(swap_in_bps), AVG(swap_out_bps), MAX(mem_level), MAX(thermal_level)`

// pressureArgs are the values of pressureColumns, all NULL without any.
func pressureArgs(p *api.Pressure) []any {
	if p == nil {
		p = &api.Pressure{}
	}
	return []any{p.CPUSomePct, p.MemSomePct, p.MemFullPct, p.IOSomePct, p.IOFullPct, nullU64(p.SwapInBps), nullU64(p.SwapOutBps), nullInt(p.MemLevel), nullInt(p.Thermal)}
}

// pressureDest scans pressureColumns into p.
func pressureDest(p *api.Pressure) []any {
	return []any{&p.CPUSomePct, &p.MemSomePct, &p.MemFullPct, &p.IOSomePct, &p.IOFullPct, &p.SwapInBps, &p.SwapOutBps, &p.MemLevel, &p.Thermal}
}
