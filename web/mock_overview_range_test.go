package web

import "testing"

const mockOverviewClock = `
import assert from "node:assert/strict";
const store = new Map();
globalThis.window = globalThis;
globalThis.localStorage = globalThis.sessionStorage = {
  getItem: k => store.get(k) ?? null, setItem: (k, v) => store.set(k, String(v)), removeItem: k => store.delete(k),
};
globalThis.location = { search: "?mock=1", hash: "#/overview" };
const end = Date.parse("2026-11-24T17:43:19Z"), day = 86400e3, hour = 3600e3, minute = 60e3;
let clock = end + 999;
Date.now = () => clock;
const { handle } = await import("./js/mock.js");
globalThis.setTimeout = f => queueMicrotask(f); // skip simulated network latency
const iso = t => new Date(t).toISOString().replace(".000Z", "Z");
const get = (mode, q) => handle("GET", "/api/ui/overview?" + q, undefined, mode);
const bounds = (a, b) => "from=" + iso(a) + "&to=" + iso(b);
const zoom = (mode, a, b, filters = "") => get(mode, bounds(a, b) + filters);
const sum = (points, field) => points.reduce((n, p) => n + p[field], 0);
function checkGrid(d, from, to, step, queueStep, aligned) {
  assert.equal(d.chart_end, iso(to));
  assert.equal(d.chart_step_s, step);
  if (d.range) assert.equal(d.range.step_s, step);
  for (const [points, width] of [[d.timeseries, step * 1000], [d.queue_times, queueStep * 1000]]) {
    const expected = [iso(from)];
    const next = aligned ? from + width - from % width : from + width;
    for (let t = next; t < to; t += width) expected.push(iso(t));
    assert.deepEqual(points.map(p => p.t), expected);
  }
  d.timeseries.forEach((p, i) => {
    const until = d.timeseries[i + 1]?.t || d.chart_end;
    const known = d.github.configured && d.history_start !== null && until > d.history_start;
    assert.equal(p.outside_busy_runners === null, !known, p.t);
  });
  assert.equal(sum(d.queue_times, "n"), d.jobs.queue_jobs);
  if (to - from >= 14 * day) {
    assert.equal(sum(d.queue_trend, "n"), d.jobs.queue_jobs);
    assert.equal(sum(d.queue_trend, "jobs_started"), sum(d.queue_times, "jobs_started"));
  } else assert.deepEqual(d.queue_trend, []);
}
const missing = p => ["busy_runners", "online_runners", "cpu_pct", "waiting_jobs", "waiting_oldest_s", "idle_cant_take"]
  .every(k => p[k] === null);
`

func TestMockOverviewQueueZoom(t *testing.T) {
	t.Parallel()
	runJS(t, mockOverviewClock+`
for (const scope of ["", "&repos=acme/web", "&runner_labels=linux"]) {
  const preset = await get("1", "window=1h" + scope);
  const zoomed = await zoom("1", end - hour, end, scope);
  // Only the preset includes the live read at the right endpoint.
  for (const key of ["waiting_jobs", "waiting_oldest_s", "idle_cant_take"]) {
    for (const [i, p] of preset.timeseries.slice(0, -1).entries()) {
      assert.equal(p[key], zoomed.timeseries[i][key], [scope, p.t, key].join(" "));
    }
  }
  const start = end - 4 * minute;
  const fine = await zoom("1", start, start + minute, scope);
  assert.equal(preset.timeseries.at(-4).waiting_jobs, Math.max(...fine.timeseries.map(p => p.waiting_jobs)));
  assert.ok(preset.timeseries.at(-1).waiting_jobs >= preset.live.waiting);
  const wide = await get("1", "window=24h" + scope);
  for (const p of wide.timeseries.slice(-12, -1)) {
    const start = Date.parse(p.t);
    const reads = zoomed.timeseries.filter(q => Date.parse(q.t) >= start && Date.parse(q.t) < start + 5 * minute);
    for (const key of ["waiting_jobs", "waiting_oldest_s"]) {
      assert.equal(p[key], Math.max(...reads.map(q => q[key])), [scope, p.t, key].join(" "));
    }
  }
  // The first hour with readings on the 14d chart starts before
  // recording began. Empty minutes cannot add to its peak.
  const fortnight = await get("1", "window=14d" + scope);
  const first = fortnight.timeseries.find(p => p.waiting_jobs !== null);
  const at = Date.parse(first.t);
  const detail = await zoom("1", at, at + hour, scope);
  const counts = detail.timeseries.map(p => p.waiting_jobs);
  assert.ok(counts.includes(null));
  assert.equal(first.waiting_jobs, Math.max(...counts.filter(Number.isFinite)));
}`)
}

// Exercise the mock endpoint directly, including the selections made from
// the outermost preset buckets with a clock close to the next second.
func TestMockOverviewZoom(t *testing.T) {
	t.Parallel()
	runJS(t, mockOverviewClock+`
const reject = { status: 400, code: "bad_request" };
for (const mode of ["1", "waiting"]) {
  const raw = await get(mode, "window=7d");
  for (const [win, span, step, queue] of [["1h", hour, 60, 300], ["24h", day, 300, 3600], ["7d", 7*day, 3600, 21600],
    ["14d", 14*day, 3600, 21600], ["30d", 30*day, 10800, 43200], ["90d", 90*day, 21600, 86400]]) {
    const d = await get(mode, "window=" + win);
    assert.equal(d.window, win);
    assert.equal(d.sample_window, span > 7 * day ? "7d" : win);
    assert.equal(d.range, undefined);
    checkGrid(d, end - span, end, step, queue, span > 7 * day);
    if (span > 7 * day) {
      assert.equal(d.utilization_pct, raw.utilization_pct);
      assert.equal(d.coverage_pct, raw.coverage_pct);
      assert.ok(d.timeseries.filter((p, i) => Date.parse(d.timeseries[i + 1]?.t) <= end - 7 * day).every(missing));
      assert.ok(d.queue_times.some(p => Date.parse(p.t) < end - 8 * day && p.n));
      assert.ok(d.queue_times.some(p => !p.n && p.p50_s === null));
      if (mode === "waiting" && win === "14d") {
        assert.ok(d.queue_times.some(p => p.n === 2 && p.p50_s === null && Date.parse(p.t) < end - 7 * day));
      }
    }
    for (const [a, b] of [[end - span, Date.parse(d.timeseries[1].t)], [Date.parse(d.timeseries.at(-1).t), end]]) {
      const selected = await zoom(mode, a, b);
      assert.equal(selected.timeseries[0].t, iso(a));
      assert.equal(selected.range.to, iso(b));
      assert.equal(selected.chart_end, iso(b));
      assert.ok(Date.parse(selected.range.to) <= clock);
    }
  }
  for (const [span, step, queue] of [[10,10,60], [1800,10,60], [1801,60,300], [3600,60,300], [3601,60,600],
    [14400,60,600], [14401,300,3600], [86400,300,3600], [86401,900,10800], [259200,900,10800],
    [259201,1800,21600], [604800,1800,21600], [604801,3600,21600], [14*86400,3600,21600],
    [14*86400+1,10800,43200], [30*86400,10800,43200], [30*86400+1,21600,86400], [90*86400,21600,86400]]) {
    const a = end - span * 1000, d = await zoom(mode, a, end);
    assert.equal(d.window, "custom");
    assert.equal(d.sample_window, "custom");
    assert.deepEqual(d.range, { from: iso(a), to: iso(end), sample_from: iso(Math.max(a, end - 7 * day)), step_s: step });
    checkGrid(d, a, end, step, queue, span >= 14 * 86400);
  }
  const week = await get(mode, "window=7d&runner_labels=linux");
  const same = await zoom(mode, end - 7 * day, end, "&runner_labels=linux");
  for (const k of ["machines", "runners", "runner_scope", "jobs", "runner_minutes", "providers"]) {
    assert.deepEqual(week[k], same[k], mode + " preset vs custom " + k);
  }
  assert.ok((await zoom(mode, end - 140 * 3600000, end)).jobs.count <= week.jobs.count);
  assert.ok(week.timeseries.every(p => p.idle_cant_take === null));
  const cutoff = end - 7 * day;
  const old = await zoom(mode, cutoff - day, cutoff);
  assert.equal(old.range.sample_from, null);
  checkGrid(old, cutoff - day, cutoff, 3600, 3600, true);
  assert.ok(old.timeseries.every(missing));
  assert.ok(sum(old.timeseries, "jobs_started") > 0 && old.jobs.queue_jobs > 0);
  assert.equal(old.utilization_pct, null);
  assert.equal(old.coverage_pct, 0);
  assert.ok(old.jobs.count > 0 && old.runner_minutes.total > 0 && old.recent.length);
  assert.ok(old.recent.every(j => j.created_at >= old.range.from && j.created_at < old.range.to));
  const partial = await zoom(mode, cutoff - day, cutoff + 11000);
  assert.equal(partial.range.sample_from, iso(cutoff));
  checkGrid(partial, cutoff - day, cutoff + 11000, 3600, 10800, true);
  assert.ok(partial.timeseries.slice(0, -1).every(missing));
  assert.ok(partial.timeseries.at(-1).online_runners > 0 && partial.coverage_pct > 0);
  assert.equal(partial.timeseries.at(-1).waiting_jobs, null);
  assert.ok(partial.jobs.count >= old.jobs.count);
  clock += minute;
  const expired = await zoom(mode, cutoff - day, cutoff + 11000);
  assert.equal(expired.range.sample_from, null);
  assert.ok(expired.timeseries.every(missing));
  assert.deepEqual(expired.queue_times, partial.queue_times);
  assert.deepEqual(expired.recent, partial.recent);
  clock -= minute;
  // An expired link can cross an hour boundary without containing a full hour.
  const utc = Math.floor(cutoff / hour) * hour, lo = utc - hour - 37000;
  checkGrid(await zoom(mode, lo, utc - 1000), lo, utc - 1000, 60, 600, false);
  checkGrid(await zoom(mode, lo, utc), lo, utc, 3600, 600, true);
  checkGrid(await zoom(mode, utc - hour + 1000, cutoff + hour), utc - hour + 1000, cutoff + hour, 3600, 600, true);
  checkGrid(await zoom(mode, utc, utc + hour), utc, utc + hour, 3600, 300, true);
  checkGrid(await zoom(mode, utc + 1000, utc + hour), utc + 1000, utc + hour, 60, 300, false);
  const valid = bounds(end - minute, end);
  for (const q of ["from=" + iso(end), "to=" + iso(end), valid + "&window=1h", valid + "&" + valid,
    valid.replace("Z", ".000Z"), valid.replace("Z", "%2B01:00"), valid.replace("11-24", "02-30"),
    bounds(end - 9000, end), bounds(end - 90 * day - 1000, end), bounds(end - minute, end + 1000)]) {
    await assert.rejects(get(mode, q), reject);
  }
  const a = end - 2 * day, b = end - day, mid = a + day / 2;
  const filtered = (lo, hi) => zoom(mode, lo, hi, "&repos=acme/web");
  const whole = await filtered(a, b), left = await filtered(a, mid), right = await filtered(mid, b);
  assert.ok(whole.recent.length && whole.recent.every(j => j.repo === "acme/web"));
  assert.equal(whole.jobs.count, left.jobs.count + right.jobs.count);
  assert.equal(whole.jobs.queue_jobs, left.jobs.queue_jobs + right.jobs.queue_jobs);
  assert.equal(whole.jobs.count, whole.capability.reduce((n, c) => n + c.jobs, 0));
  assert.equal(whole.jobs.minutes, whole.runner_minutes.fleet);
  assert.deepEqual(whole.timeseries, [...left.timeseries, ...right.timeseries]);
  assert.deepEqual(whole.live, right.live);
  assert.deepEqual(whole.running, right.running);
  assert.ok(whole.timeseries.every(p => p.waiting_jobs === null && p.idle_cant_take === null));
  const repeated = await filtered(a, b);
  for (const k of ["jobs", "timeseries", "queue_times", "capability", "providers", "runner_minutes", "recent"]) {
    assert.deepEqual(repeated[k], whole[k], mode + " repeated " + k);
  }
  const target = whole.recent.find(j => j.ran_on === "fleet");
  const t = Date.parse(target.created_at);
  const before = await filtered(t - minute, t), after = await filtered(t, t + minute);
  assert.ok(!before.recent.some(j => j.id === target.id) && after.recent.some(j => j.id === target.id));
  const group = mode === "1" ? "&runner_groups=acme:11" : "&runner_labels=macos";
  const selected = await zoom(mode, a, b, "&repos=acme/web" + group);
  assert.ok(selected.runner_scope.scoped && selected.runners.total > 0 && selected.runners.total < whole.runners.total);
  const scopedPreset = await get(mode, "window=24h&repos=acme/web" + group);
  assert.deepEqual(scopedPreset.runners, selected.runners);
  assert.deepEqual(selected.jobs, whole.jobs);
  assert.deepEqual(selected.queue_times, whole.queue_times);
  assert.deepEqual(selected.machine_alerts, whole.machine_alerts);
  assert.ok(selected.timeseries.every(p => p.online_runners <= selected.runners.total && p.idle_cant_take === null));
  const none = await zoom(mode, a, b, "&runner_labels=absent");
  assert.equal(none.utilization_pct, null);
  assert.ok(none.timeseries.every(p => p.busy_runners === null && p.online_runners === null));
}
const period = (mode, filter = "") => zoom(mode, end - 155 * minute, end - 150 * minute, filter);
const earlier = await period("waiting");
assert.ok(earlier.timeseries.some(p => p.waiting_jobs > 0));
assert.equal(earlier.timeseries[0].waiting_oldest_s, earlier.timeseries[1].waiting_oldest_s);
const quiet = await zoom("waiting", end - 100 * minute, end - 90 * minute);
assert.ok(quiet.live.waiting > 0 && quiet.timeseries.every(p => p.waiting_jobs === 0));
const scoped = await period("waiting", "&runner_labels=linux&repos=acme/api");
assert.ok(scoped.runner_scope.scoped && scoped.timeseries.every(p => p.idle_cant_take === null && p.waiting_jobs === 0));
const paused = await zoom("paused", end - minute, end);
assert.ok(paused.timeseries.every(p => p.waiting_jobs === null));
const stale = await zoom("queuestale", end - minute, end);
assert.ok(stale.timeseries.every(p => p.waiting_jobs === null));
const empty = await zoom("empty", end - minute, end);
assert.ok(empty.timeseries.every(p => p.waiting_jobs === null && p.busy_runners === null));
const outage = await zoom("1", end - 470 * minute, end - 460 * minute);
assert.ok(outage.timeseries.every(p => p.busy_runners === null && p.online_runners === null));
assert.equal(outage.utilization_pct, null);
clock += 30 * minute;
assert.deepEqual((await period("waiting")).timeseries, earlier.timeseries);
const shifted = await get("waiting", "window=24h");
const bucket = shifted.timeseries.find(p => p.t === earlier.range.from);
assert.equal(bucket.waiting_jobs, Math.max(...earlier.timeseries.map(p => p.waiting_jobs)));
// Drain changes near the end of a second take effect in that same
// second, including when the interval is later read from history.
clock = end + 999;
const machines = await handle("GET", "/api/ui/machines", null, "1");
const drain = method => Promise.all(machines.items.map(m =>
  handle(method, "/api/ui/machines/" + m.id + "/drain", { until: "undrain" }, "1")));
await drain("PUT");
clock += minute;
const drained = await get("1", "window=1h");
assert.equal(drained.timeseries.at(-1).online_runners, null);
await drain("DELETE");
clock += minute;
const restored = await zoom("1", end, end + 2 * minute);
assert.ok(restored.timeseries.slice(0, 6).every(p => p.online_runners === null));
assert.ok(restored.timeseries.slice(6).every(p => p.online_runners !== null));
process.exit(0);`)
}

func TestMockOverviewOutsideHistory(t *testing.T) {
	t.Parallel()
	runJS(t, mockOverviewClock+`
for (const mode of ["1", "waiting"]) {
  const d = await get(mode, "window=14d&repos=acme/api");
  const first = Date.parse(d.history_start);
  assert.ok(first > end - 14 * day && first < end - 7 * day);
  assert.equal(d.timeseries[0].outside_busy_runners, null);
  const read = (a, b) => zoom(mode, first + a, first + b, "&repos=acme/api");
  const before = await read(-20000, 0);
  assert.ok(before.timeseries.every(p => p.outside_busy_runners === null));
  const edge = await read(-10000, 10000);
  assert.equal(edge.timeseries[0].outside_busy_runners, null);
  assert.equal(typeof edge.timeseries[1].outside_busy_runners, "number");
  const across = await read(-5000, 5000);
  assert.equal(typeof across.timeseries[0].outside_busy_runners, "number");
  if (mode === "waiting") assert.equal(across.timeseries[0].outside_busy_runners, 0);
  const none = await get(mode, "window=14d&repo=acme/idle");
  assert.ok(none.github.configured && none.history_start === null);
  assert.ok(none.timeseries.every(p => p.outside_busy_runners === null && !p.jobs_started));
  assert.ok(none.queue_times.every(p => !p.n && !p.jobs_started));
}
// Retained job records can outlive the GitHub connection.
location.search = "?mock=1&gh=not_configured";
const disconnected = await import("./js/mock.js?disconnected");
const d = await disconnected.handle("GET", "/api/ui/overview?window=14d", null, "1");
assert.ok(!d.github.configured && d.history_start && sum(d.timeseries, "jobs_started") > 0);
assert.ok(d.timeseries.every(p => p.outside_busy_runners === null));
process.exit(0);`)
}

// Put exact counts in the waiting fixture's own job list, away from its
// generated nine days. No special chart data or production test hooks.
func TestMockOverviewQueueBuckets(t *testing.T) {
	t.Parallel()
	runJS(t, mockOverviewClock+`
const { useFixture, waitingJobs } = await import("./js/mock_waiting.js");
useFixture("waiting");
const rows = waitingJobs(clock).jobs;
const job = (at, wait, provider = "fleet", extra = {}) => rows.push({
  id: rows.length, repo: "acme/web", provider, ran_on: provider, runner_name: "build-1", status: "completed", conclusion: "success",
  created_at: iso(at - wait * 1000), started_at: iso(at), completed_at: iso(at + 30000),
  queue_s: wait, duration_s: 30, ...extra,
});
const h = Math.floor(end / hour) * hour - 12 * day;
const counts = [2, 3, 0, 19, 20, 99, 100];
counts.forEach((n, i) => {
  for (let j = 0; j < n; j++) job(h + i * minute, n === 100 ? j * 100 : i === 1 ? 0 : 10);
});
const stop = h + counts.length * minute;
job(stop, 25); // excluded even though created in the selection
job(h, 0, "fleet", { copied: true, run_attempt: 2 });
job(h, 0, "fleet", { conclusion: "skipped" });
job(h, 0, "fleet", { repo: "acme/api" });
const d = await zoom("waiting", h, stop, "&repos=acme/web");
checkGrid(d, h, stop, 10, 60, false);
assert.ok(d.timeseries.every(missing));
assert.equal(sum(d.timeseries, "jobs_started"), d.jobs.queue_jobs);
assert.deepEqual(d.queue_times, counts.map((n, i) => ({
  t: iso(h + i * minute), n, jobs_started: n,
  p50_s: n < 3 ? null : n === 100 ? 4950 : i === 1 ? 0 : 10,
  p95_s: n < 20 ? null : n === 100 ? 9405 : 10, p99_s: n < 100 ? null : 9801,
})));

const a = h - 2 * day, lo = a - 30000, hi = a + hour + 10000;
job(lo, 70, "fleet", { run_attempt: 2 });
job(a, 0, "own-no-agent");
job(lo - 15000, 3, "github");
job(hi - 5000, 3, "github");
job(hi, 3);
const clipped = await zoom("waiting", lo, hi);
checkGrid(clipped, lo, hi, 3600, 600, true);
assert.deepEqual(clipped.timeseries.map(p => p.jobs_started), [1, 1, 1]);
assert.deepEqual(clipped.timeseries.map(p => p.outside_busy_runners), [0.5, 0.01, 0.5]);
assert.equal(clipped.queue_times[0].jobs_started, 1);
assert.equal(clipped.queue_times[1].jobs_started, 0);
assert.equal(clipped.queue_times[1].n, 1);
assert.equal(clipped.jobs.queue_jobs, 2);
const midnight = Math.floor(end / day) * day;
const long = await zoom("waiting", midnight - 14 * day, midnight);
assert.equal(long.queue_trend.length, 14);
assert.ok(long.queue_trend.every(d => !d.partial));
const clippedDays = await zoom("waiting", midnight - 14 * day + 1000, midnight + 1000);
assert.deepEqual(clippedDays.queue_trend.filter(d => d.partial).map(d => d.day), ["2026-11-10", "2026-11-24"]);
checkGrid(long, midnight - 14 * day, midnight, 3600, 21600, true);

const before = await get("waiting", "window=1h");
job(end, 5, "fleet", { status: "in_progress", completed_at: null, duration_s: null });
const after = await get("waiting", "window=1h");
checkGrid(after, end - hour, end, 60, 300, false);
assert.equal(after.timeseries.at(-1).jobs_started, before.timeseries.at(-1).jobs_started + 1);
assert.equal(after.queue_times.at(-1).n, before.queue_times.at(-1).n + 1);
assert.deepEqual((await zoom("waiting", end - hour, end)).queue_times, before.queue_times);
const cancelled = await handle("GET", "/api/ui/jobs?window=1h&conclusion=cancelled", null, "1");
const at = Date.parse(cancelled.items.find(j => !j.started_at).completed_at);
const main = await zoom("1", at, at + 10000);
assert.ok(main.jobs.cancelled_waiting.count > 0);
assert.ok(main.queue_times[0].n >= main.queue_times[0].jobs_started + main.jobs.cancelled_waiting.count);

// Move the clock beyond the generated starts. Preset counts require
// creation in the window, custom counts reach back 35 days, and the
// fleet starts on the queue lane have no creation cutoff.
clock += 2 * hour;
const first = end + hour, filters = "&repos=acme/web&runner_labels=absent";
job(first, 36 * 86400);
job(first, 35 * 86400);
job(first, 50, "github");
job(first, 0, "own-no-agent");
job(first, 0);
job(first, 0, "fleet", { repo: "acme/api" });
const preset = await get("waiting", "window=1h" + filters);
const custom = await zoom("waiting", first, first + hour, filters);
assert.equal(sum(preset.timeseries, "jobs_started"), 2);
assert.equal(sum(custom.timeseries, "jobs_started"), 4);
for (const view of [preset, custom]) {
  assert.equal(view.runners.total, 0);
  assert.equal(view.queue_times[0].jobs_started, 3);
  assert.equal(view.jobs.queue_jobs, 3);
}
process.exit(0);`)
}

func TestMockWaitingRefresh(t *testing.T) {
	t.Parallel()
	runJS(t, mockOverviewClock+`
const { WAITING_MODES } = await import("./js/mock_waiting.js");
for (const mode of WAITING_MODES) {
  clock = end + 999;
  const paused = ["paused", "finished", "queuestale"].includes(mode);
  const initial = await get(mode, "window=1h");
  assert.equal(initial.timeseries.at(-1).waiting_jobs, paused ? null : initial.live.waiting, mode);
  const before = await zoom(mode, end - 3 * 3600000, end);
  clock += 121000;
  const repeated = await zoom(mode, end - 3 * 3600000, end);
  for (const key of ["timeseries", "queue_times", "recent"]) assert.deepEqual(repeated[key], before[key], mode);
  if (mode === "queuestale") {
    const after = await get(mode, "window=1h");
    assert.equal(after.github.queue.read_at, before.github.queue.read_at);
  }
  // A wide bucket and its six smaller parts see the same peak, even
  // across the load time and the end of a previous episode.
  for (const offset of [0, 120 * minute]) {
    const mid = end - offset;
    const wide = await zoom(mode, mid - 31 * minute - 30000, mid + 30000);
    const parts = await zoom(mode, mid - 30000, mid + 30000);
    for (const field of ["waiting_jobs", "waiting_oldest_s", "idle_cant_take"]) {
      const values = parts.timeseries.map(p => p[field]).filter(v => v !== null);
      assert.equal(wide.timeseries.at(-1)[field], values.length ? Math.max(...values) : null, mode + " " + field);
    }
  }
  for (const scope of ["", "&repos=acme/web", "&repos=acme/api"]) {
    const preset = await get(mode, "window=1h" + scope);
    const latest = await zoom(mode, end + 61000, end + 121000, scope);
    const expected = paused ? null : preset.live.waiting;
    assert.equal(preset.timeseries.at(-1).waiting_jobs, expected, mode + scope);
    assert.equal(latest.timeseries.length, 6);
    for (const p of latest.timeseries) assert.equal(p.waiting_jobs, expected, mode + scope);
    if (expected) {
      const oldest = Date.parse(preset.live.oldest_created_at);
      assert.equal(latest.timeseries.at(-1).waiting_oldest_s, (end + 120000 - oldest) / 1000, mode);
    }
    if (!scope && mode === "queuepending") assert.equal(expected, 206);
  }
}
process.exit(0);`)
}

func TestMockWaitingJobLinks(t *testing.T) {
	t.Parallel()
	runJS(t, mockOverviewClock+`
const { WAITING_MODES } = await import("./js/mock_waiting.js");
for (const mode of WAITING_MODES) {
  const jobs = path => handle("GET", "/api/ui/jobs" + path, null, mode);
  const preset = await get(mode, "window=24h");
  const earlier = await zoom(mode, end - 9 * day, end - 8 * day, "&repos=acme/api");
  const rows = new Map();
  let cursor = "";
  do {
    const page = await jobs("?window=30d&limit=200&cursor=" + encodeURIComponent(cursor));
    assert.equal(page.jobs_frozen_since, preset.jobs_frozen_since);
    assert.ok(page.items.length && page.items.length <= 200);
    for (const job of page.items) {
      assert.ok(!rows.has(job.id), mode + " duplicate");
      rows.set(job.id, job);
    }
    cursor = page.next_cursor;
  } while (cursor);
  for (const view of [preset, earlier]) {
    const matching = [...rows.values()].filter(j => !view.repos || view.repos.includes(j.repo));
    assert.equal(view.history_start, matching.at(-1).created_at);
    const starts = matching.filter(j => j.started_at);
    view.queue_times.forEach((p, i) => {
      const next = view.queue_times[i + 1]?.t;
      const n = starts.filter(j => p.t <= j.started_at && (next ? j.started_at < next :
        view.range ? j.started_at < view.chart_end : j.started_at <= view.chart_end)).length;
      assert.equal(p.n, n, mode);
      assert.equal(p.jobs_started, n, mode);
    });
    assert.equal(view.recent.length, 20);
    for (const j of view.recent) {
      assert.deepEqual(rows.get(j.id), j, mode + " recent completion in Jobs");
      const detail = await jobs("/" + j.id);
      for (const k of Object.keys(j)) assert.deepEqual(detail[k], j[k], mode + " detail " + k);
      assert.ok(j.runner_id || j.runner_name);
      assert.ok(j.duration_s > 0 && j.queue_s > 0);
    }
  }
  const all = [...rows.values()];
  assert.equal(all.filter(j => j.status !== "completed").length, preset.live.total);
  const filtered = await jobs("?window=1h&repos=acme/web&provider=fleet&status=completed&limit=200");
  const expected = all.filter(j => Date.parse(j.created_at) >= clock - 60 * minute
    && j.repo === "acme/web" && j.provider === "fleet" && j.status === "completed");
  assert.deepEqual(filtered.items, expected, mode + " Jobs filters");
  assert.ok(all.every((j, i) => !i || all[i - 1].created_at >= j.created_at), mode + " newest first");
}
process.exit(0);`)
}
