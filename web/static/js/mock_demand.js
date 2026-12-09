// Capacity.demand for ?mock=1, by the server's rules (SPEC §6 job demand):
// fleet jobs a runner picked up, not skipped, started in [from, now]; size
// is runner time; running jobs count toward concurrency, not duration.
// online(t0, t1) is the average runners online in [t0, t1).
const MIN = 60000, HOUR = 60 * MIN, DAY = 24 * HOUR;
const EDGES = [60, 300, 600, 900, 1200, 1800, 3600];
const CAP = 64;

function pct(sorted, q) {
  if (!sorted.length) return null;
  const r = (sorted.length - 1) * q, lo = Math.floor(r), hi = Math.ceil(r);
  return sorted[lo] + (sorted[hi] - sorted[lo]) * (r - lo);
}
const pcts = (values, ...qs) => { const v = [...values].sort((a, b) => a - b); return qs.map(q => pct(v, q)); };
const dateOf = t => new Date(t).toISOString().slice(0, 10);

export function mockDemand(jobs, from, now, online) {
  const runs = jobs.filter(j => j.ran_on === 'fleet' && j.conclusion !== 'skipped' && !j.copied && j.started_at)
    .map(j => ({ j, start: Date.parse(j.started_at), stop: j.completed_at ? Date.parse(j.completed_at) : now + 1 }))
    .filter(r => r.start >= from && r.start <= now);
  if (!runs.length) return undefined;

  const perHour = new Map();
  for (const r of runs) { const h = Math.floor(r.start / HOUR) * HOUR; perHour.set(h, (perHour.get(h) || 0) + 1); }
  const grid = Array.from({ length: 7 }, () => new Array(24).fill(0));
  const seen = Array.from({ length: 7 }, () => new Array(24).fill(0));
  const hourly = [];
  let max = 0, maxAt = null;
  for (let h = Math.ceil(from / HOUR) * HOUR; h + HOUR <= now; h += HOUR) {
    const n = perHour.get(h) || 0, d = new Date(h), wd = (d.getUTCDay() + 6) % 7;
    hourly.push(n);
    grid[wd][d.getUTCHours()] += n;
    seen[wd][d.getUTCHours()]++;
    if (n > max) { max = n; maxAt = d.toISOString(); }
  }
  grid.forEach((row, d) => row.forEach((v, h) => { if (seen[d][h]) row[h] = v / seen[d][h]; }));
  const [hp50, hp90] = pcts(hourly, 0.5, 0.9);

  const start = Math.ceil(from / MIN) * MIN, minutes = Math.floor((now - start) / MIN) + 1;
  const diff = new Array(minutes + 1).fill(0);
  const idx = t => Math.max(0, Math.min(minutes, Math.ceil((t - start) / MIN)));
  for (const r of runs) { const lo = idx(r.start), hi = idx(r.stop); if (lo < hi) { diff[lo]++; diff[hi]--; } }
  const levels = [], hist = new Array(CAP + 1).fill(0);
  let n = 0, cmax = 0;
  for (let i = 0; i < minutes; i++) { n += diff[i]; levels.push(n); cmax = Math.max(cmax, n); hist[Math.min(n, CAP)]++; }
  const [c50, c90, c99] = pcts(levels, 0.5, 0.9, 0.99);

  const buckets = [...EDGES, null].map(le => ({ le_s: le, jobs: 0, runner_s: 0 }));
  const days = new Map();
  for (let d = Math.floor(from / DAY) * DAY; d <= now; d += DAY) days.set(dateOf(d), { date: dateOf(d), jobs: 0, runner_hours: 0, slot_hours: null });
  const groups = new Map(), durations = [];
  for (const r of runs) {
    const day = days.get(dateOf(r.start));
    day.jobs++;
    const s = r.j.status === 'completed' ? r.j.duration_s : null;
    if (typeof s !== 'number') continue;
    durations.push(s);
    day.runner_hours += s / 3600;
    const i = EDGES.findIndex(e => s <= e);
    const b = buckets[i < 0 ? EDGES.length : i];
    b.jobs++; b.runner_s += s;
    const key = `${r.j.repo}\u0000${r.j.workflow}`;
    if (!groups.has(key)) groups.set(key, { repo: r.j.repo, workflow: r.j.workflow, values: [], seconds: 0 });
    const g = groups.get(key);
    g.values.push(s); g.seconds += s;
  }
  for (const day of days.values()) {
    const d0 = Date.parse(`${day.date}T00:00:00Z`);
    let slot = 0;
    for (let h = d0; h < d0 + DAY; h += HOUR) {
      const t0 = Math.max(from, h), t1 = Math.min(now, h + HOUR);
      if (t1 > t0) slot += (online(t0, t1) * (t1 - t0)) / HOUR;
    }
    day.slot_hours = slot > 0 ? slot : null;
  }
  const spanDays = Math.max((now - from) / DAY, 1 / 24);
  const [d50, d90, d99] = pcts(durations, 0.5, 0.9, 0.99);
  return {
    jobs: runs.length,
    per_hour: { p50: hp50, p90: hp90, max, max_at: maxAt },
    hour_of_week: grid,
    concurrency: { p50: c50, p90: c90, p99: c99, max: cmax, minutes_at: hist.slice(0, Math.min(cmax, CAP) + 1) },
    duration: { p50_s: d50, p90_s: d90, p99_s: d99, buckets },
    workflows: [...groups.values()].sort((a, b) => b.seconds - a.seconds || a.repo.localeCompare(b.repo) || a.workflow.localeCompare(b.workflow)).slice(0, 8)
      .map(g => { const [p50, p90, p99] = pcts(g.values, 0.5, 0.9, 0.99); return { repo: g.repo, workflow: g.workflow, jobs: g.values.length, runner_hours_per_day: g.seconds / 3600 / spanDays, p50_s: p50, p90_s: p90, p99_s: p99 }; }),
    days: [...days.values()],
  };
}
