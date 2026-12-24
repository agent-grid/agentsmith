// Machine pressure (SPEC.md §6 "Machine pressure", #188): the words for
// MachineAlert. The server decides (the same rules as MCP); this words it.
import { fmtDur, fmtBytes, isNum } from './dom.js';

// Disk thresholds, the same as MCP disk_full (warn ≥ 90%, critical ≥ 95%).
export const DISK_WARN = 90, DISK_CRIT = 95;

export const AGENT_REPORTED = 'Disk, memory and swap are agent-reported: the machine sends them.';
export const JOB_DATA = 'From GitHub’s job records for this machine, not from the machine itself.';

// The attention-row kind for a severity.
export const alertKind = a => (a.severity === 'critical' ? 'fail' : 'warn');

const fmtX = f => `${f >= 10 ? Math.round(f) : f.toFixed(1)}×`;

// "jobs take 3.2× their usual time": the one wording, Overview and Machines.
export const slowWords = a => `jobs take ${fmtX(a.factor)} their usual time`;

// { what, meta, tip, hint } for one alert's row; machine names are text.
// A duration runs from since to the last sample (last_at), never to now.
export function alertWords(a, now = Date.now()) {
  const end = a.last_at ? Date.parse(a.last_at) : now;
  const since = a.since ? fmtDur(Math.max(0, (end - Date.parse(a.since)) / 1000)) : null;
  const hint = a.hint || null;
  switch (a.kind) {
    case 'disk_full':
      return { what: `disk ${a.disk_mount ? `${a.disk_mount} ` : ''}${Math.round(a.disk_pct)}% full${a.disk_free != null ? ` (${fmtBytes(a.disk_free)} free)` : ''}`,
        meta: since ? `for ${since}` : null, tip: AGENT_REPORTED, hint };
    case 'memory_pressure':
      if (isNum(a.mem_stall_pct)) return { what: `short of memory: tasks waited for it ${Math.round(a.mem_stall_pct)}% of the last minute`, meta: since ? `for ${since}` : null, tip: AGENT_REPORTED, hint };
      if (isNum(a.mem_level)) return { what: `short of memory: macOS reports ${a.mem_level >= 4 ? 'critical' : 'high'} pressure`, meta: since ? `for ${since}` : null, tip: AGENT_REPORTED, hint };
      return { what: `memory ${Math.round(a.mem_pct)}% full and swapping${a.swap_used ? ` ${fmtBytes(a.swap_used)}` : ''}`,
        meta: since ? `for ${since}` : null, tip: AGENT_REPORTED, hint };
    case 'jobs_slow':
      return { what: slowWords(a), hint,
        meta: `median ${fmtDur(a.p50_s)} vs ${fmtDur(a.baseline_p50_s)}`,
        tip: `Median job duration over the last 6 h (${a.jobs} jobs) against the 7 days before (${a.baseline_jobs} jobs). ${JOB_DATA}` };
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

// The fullest disk of a sample, as the server picks it (fullestDisk):
// { mount, pct, used, total, home }, or null. mount is '' when an older agent
// named none; home: it is the volume disk_total and disk_used describe.
export function fullestDisk(l) {
  if (!l) return null;
  const disks = (l.disks || []).filter(d => d.total > 0);
  const gap = d => Math.abs(d.used - l.disk_used);
  const home = disks.filter(d => d.total === l.disk_total).sort((a, b) => gap(a) - gap(b))[0];
  const all = disks.map(d => ({ ...d, home: d === home }));
  if (!home && l.disk_total > 0) all.push({ mount: '', total: l.disk_total, used: l.disk_used, home: true });
  return all.map(d => ({ ...d, pct: Math.min(100, (d.used / d.total) * 100) })).reduce((a, d) => (a && a.pct >= d.pct ? a : d), null);
}

// Swap as "swap 1.2 / 4.0 GiB" or "swap 0 B / 6.0 GiB", or "no swap". An
// older agent does not report the total: "swap 2.0 GiB" from 1 GiB in use,
// else null, since its 0 can't be told from no swap.
export function swapWords(host, l) {
  const total = host && host.swap_total;
  if (!isNum(total)) return l && l.swap_used >= 1024 ** 3 ? `swap ${fmtBytes(l.swap_used)}` : null;
  if (total === 0) return 'no swap';
  if (!l || !isNum(l.swap_used)) return null;
  const used = fmtBytes(l.swap_used), all = fmtBytes(total);
  const unit = all.slice(all.indexOf(' '));
  return `swap ${used.endsWith(unit) ? used.slice(0, -unit.length) : used} / ${all}`;
}
