// Capacity.demand for ?mock=1, by the server's rules (SPEC §6 job demand):
// counted fleet jobs a runner picked up; size is runner time. Jobs/hour,
// duration and days read jobs that started in [from, now]; concurrency reads
// every job running in it, so jobs may include earlier ones. A job runs over
// [started_at, stop): completed_at; for an unconfirmed open job confirmed_at
// (none: never running); a gone job (completed, no completed_at) never runs;
// else it runs to now, inclusive. online(t0, t1) is the average runners
// online in [t0, t1), null where no sample covers it.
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

function stopOf(j, start, now) {
  if (j.completed_at) return Date.parse(j.completed_at);
  if (j.status === 'completed') return null; // gone
  if (j.unconfirmed) {
    const c = j.confirmed_at ? Date.parse(j.confirmed_at) : null;
    return c !== null && c > start ? c : null;
  }
  return now + 1;
}

export function mockDemand(jobs, from, now, online) {
  const runs = [];
  for (const j of jobs) {
    if (j.ran_on !== 'fleet' || j.conclusion === 'skipped' || j.copied || !j.started_at) continue;
    const start = Date.parse(j.started_at);
    if (start > now) continue;
    const r = { j, start, stop: stopOf(j, start, now), started: start >= from };
    if (!r.started && (r.stop === null || r.stop <= from)) continue;
    runs.push(r);
  }
  if (!runs.length) return undefined;
  const begun = runs.filter(r => r.started);

  const perHour = new Map();
  for (const r of begun) { const h = Math.floor(r.start / HOUR) * HOUR; perHour.set(h, (perHour.get(h) || 0) + 1); }
  const sums = Array.from({ length: 7 }, () => new Array(24).fill(0));
  const seen = Array.from({ length: 7 }, () => new Array(24).fill(0));
  const hourly = [];
  let max = null, maxAt = null;
  for (let h = Math.ceil(from / HOUR) * HOUR; h + HOUR <= now; h += HOUR) {
    const n = perHour.get(h) || 0, d = new Date(h), wd = (d.getUTCDay() + 6) % 7;
    hourly.push(n);
    sums[wd][d.getUTCHours()] += n;
    seen[wd][d.getUTCHours()]++;
    if (max === null || n > max) { max = n; maxAt = n > 0 ? d.toISOString() : null; }
  }
  // One hour's count per slot (the window is at most 7 days); averaged
  // only if a window ever spans a slot twice, as on the server.
  const grid = sums.map((row, d) => row.map((v, h) => (seen[d][h] ? v / seen[d][h] : null)));
  const [hp50, hp90] = pcts(hourly, 0.5, 0.9);

  const start = Math.ceil(from / MIN) * MIN, minutes = Math.floor((now - start) / MIN) + 1;
  const diff = new Array(Math.max(0, minutes) + 1).fill(0);
  const idx = t => Math.max(0, Math.min(minutes, Math.ceil((t - start) / MIN)));
  for (const r of runs) {
    if (r.stop === null) continue;
    const lo = idx(r.start), hi = idx(r.stop);
    if (lo < hi) { diff[lo]++; diff[hi]--; }
  }
  const levels = [], hist = new Array(CAP + 1).fill(0);
  let n = 0, cmax = 0;
  for (let i = 0; i < minutes; i++) { n += diff[i]; levels.push(n); cmax = Math.max(cmax, n); hist[Math.min(n, CAP)]++; }
  const [c50, c90, c99] = pcts(levels, 0.5, 0.9, 0.99);

  const buckets = [...EDGES, null].map(le => ({ le_s: le, jobs: 0, runner_s: 0 }));
  const days = new Map();
  for (let d = Math.floor(from / DAY) * DAY; d < now; d += DAY) { // no date for a midnight end
    const day = { date: dateOf(d), jobs: 0, runner_hours: 0, slot_hours: null };
    if (d < from || d + DAY > now) day.partial = true;
    days.set(day.date, day);
  }
  const groups = new Map(), durations = [];
  // Runner-hours used per date: each run's time inside the window, by the
  // running rule, so running jobs and jobs from before the window count.
  for (const r of runs) {
    if (r.stop === null) continue;
    let lo = Math.max(r.start, from);
    const hi = Math.min(r.stop, now);
    while (lo < hi) {
      const cut = Math.min(hi, Math.floor(lo / DAY) * DAY + DAY);
      const day = days.get(dateOf(lo));
      if (day) day.runner_hours += (cut - lo) / HOUR;
      lo = cut;
    }
  }
  for (const r of begun) {
    const day = days.get(dateOf(r.start));
    if (day) day.jobs++;
    const s = r.j.completed_at ? r.j.duration_s : null;
    if (typeof s !== 'number') continue;
    durations.push(s);
    const i = EDGES.findIndex(e => s <= e);
    const b = buckets[i < 0 ? EDGES.length : i];
    b.jobs++; b.runner_s += s;
    const key = `${r.j.repo}\u0000${r.j.workflow}`;
    if (!groups.has(key)) groups.set(key, { repo: r.j.repo, workflow: r.j.workflow, values: [], seconds: 0 });
    const g = groups.get(key);
    g.values.push(s); g.seconds += s;
  }
  // Online runner-hours per date, hour by hour: null where no sample
  // covers any of it (as on the server), 0 where samples saw none online.
  for (const day of days.values()) {
    const d0 = Date.parse(`${day.date}T00:00:00Z`);
    for (let h = d0; h < d0 + DAY; h += HOUR) {
      const t0 = Math.max(from, h), t1 = Math.min(now, h + HOUR);
      const avg = t1 > t0 ? online(t0, t1) : null;
      if (avg !== null) day.slot_hours = (day.slot_hours || 0) + (avg * (t1 - t0)) / HOUR;
    }
  }
  const spanDays = Math.max((now - from) / DAY, 1 / 24);
  const [d50, d90, d99] = pcts(durations, 0.5, 0.9, 0.99);
  return {
    jobs: begun.length,
    per_hour: { p50: hp50, p90: hp90, max, max_at: maxAt },
    hour_of_week: grid,
    concurrency: { p50: c50, p90: c90, p99: c99, max: cmax, minutes_at: hist.slice(0, Math.min(cmax, CAP) + 1) },
    duration: { p50_s: d50, p90_s: d90, p99_s: d99, buckets },
    workflows: [...groups.values()].sort((a, b) => b.seconds - a.seconds || a.repo.localeCompare(b.repo) || a.workflow.localeCompare(b.workflow)).slice(0, 8)
      .map(g => { const [p50, p90, p99] = pcts(g.values, 0.5, 0.9, 0.99); return { repo: g.repo, workflow: g.workflow, jobs: g.values.length, runner_hours_per_day: g.seconds / 3600 / spanDays, p50_s: p50, p90_s: p90, p99_s: p99 }; }),
    days: [...days.values()],
  };
}
