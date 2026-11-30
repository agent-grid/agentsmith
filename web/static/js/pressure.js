// Machine pressure (SPEC.md §6 "Machine pressure", #188): the words for
// MachineAlert. The server decides (the same rules as MCP); this words it.
import { fmtDur, fmtBytes } from './dom.js';

// Disk thresholds, the same as MCP disk_full (warn ≥ 90%, critical ≥ 95%).
export const DISK_WARN = 90, DISK_CRIT = 95;

export const AGENT_REPORTED = 'Disk, memory and swap are agent-reported: the machine sends them.';
export const JOB_DATA = 'From GitHub’s job records for this machine, not from the machine itself.';

// The attention-row kind for a severity.
export const alertKind = a => (a.severity === 'critical' ? 'fail' : 'warn');

const fmtX = f => `${f >= 10 ? Math.round(f) : f.toFixed(1)}×`;

// { what, meta, tip } for one alert's row; machine names are text.
export function alertWords(a, now = Date.now()) {
  const since = a.since ? fmtDur(Math.max(0, (now - Date.parse(a.since)) / 1000)) : null;
  switch (a.kind) {
    case 'disk_full':
      return { what: `disk ${Math.round(a.disk_pct)}% full`, meta: since ? `for ${since}` : null, tip: AGENT_REPORTED };
    case 'memory_pressure':
      return { what: `memory ${Math.round(a.mem_pct)}% full and swapping${a.swap_used ? ` ${fmtBytes(a.swap_used)}` : ''}`,
        meta: since ? `for ${since}` : null, tip: AGENT_REPORTED };
    case 'jobs_slow':
      return { what: `jobs take ${fmtX(a.factor)} their usual time`,
        meta: `p50 ${fmtDur(a.p50_s)} vs ${fmtDur(a.baseline_p50_s)}`,
        tip: `p50 job duration over the last 6 h (${a.jobs} jobs) against the 7 days before (${a.baseline_jobs} jobs). ${JOB_DATA}` };
    default:
      return { what: a.kind, meta: null, tip: null };
  }
}

// The worst alert of a kind on a machine, or null.
export const alertOf = (m, kind) => (m.alerts || []).find(a => a.kind === kind) || null;

// The flag level for a disk percentage, by the disk_full thresholds.
export function diskLevel(pct) {
  if (pct == null) return null;
  return pct >= DISK_CRIT ? 'fail' : pct >= DISK_WARN ? 'warn' : null;
}
