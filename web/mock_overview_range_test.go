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
const end = Date.parse("2026-11-24T17:43:19Z"), day = 86400e3, minute = 60e3;
let clock = end + 999;
Date.now = () => clock;
const { handle } = await import("./js/mock.js");
globalThis.setTimeout = f => queueMicrotask(f); // skip simulated network latency
const iso = t => new Date(t).toISOString().replace(".000Z", "Z");
const get = (mode, q) => handle("GET", "/api/ui/overview?" + q, undefined, mode);
const bounds = (a, b) => "from=" + iso(a) + "&to=" + iso(b);
const zoom = (mode, a, b, filters = "") => get(mode, bounds(a, b) + filters);
`

// Exercise the mock endpoint directly, including the selections made from
// the outermost preset buckets with a clock close to the next second.
func TestMockOverviewZoom(t *testing.T) {
	t.Parallel()
	runJS(t, mockOverviewClock+`
const reject = { status: 400, code: "bad_request" };
for (const mode of ["1", "waiting"]) {
  for (const [win, step, count] of [["1h", 60, 60], ["24h", 300, 288], ["7d", 3600, 168], ["14d", 3600, 168]]) {
    const d = await get(mode, "window=" + win);
    assert.equal(d.window, win);
    assert.equal(d.sample_window, win === "14d" ? "7d" : win);
    assert.equal(d.range, undefined);
    assert.equal(d.queue_trend.length > 0, win === "14d");
    const width = step * 1000, first = end - count * width;
    assert.equal(d.timeseries.length, count);
    assert.ok(d.timeseries.every((p, i) => p.t === iso(first + i * width)));
    const right = Date.parse(d.timeseries.at(-1).t) + width;
    assert.equal(right, end);
    for (const a of [Date.parse(d.timeseries[0].t), right - width]) {
      const selected = await zoom(mode, a, a + width);
      assert.equal(selected.timeseries[0].t, iso(a));
      assert.equal(selected.range.to, iso(a + width));
      assert.ok(Date.parse(selected.range.to) <= clock);
    }
  }
  for (const [span, step] of [[10,10], [1800,10], [1801,60], [14400,60], [14401,300], [86400,300],
    [86401,900], [259200,900], [259201,1800], [604800,1800]]) {
    const a = end - span * 1000, d = await zoom(mode, a, end);
    assert.equal(d.window, "custom");
    assert.equal(d.sample_window, "custom");
    assert.deepEqual(d.range, { from: iso(a), to: iso(end), sample_from: iso(a), step_s: step });
    assert.equal(d.timeseries.length, Math.ceil(span / step));
    assert.ok(d.timeseries.every((p, i) => p.t === iso(a + i * step * 1000)));
    assert.deepEqual(d.queue_trend, []);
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
  assert.deepEqual(old.timeseries, []);
  assert.equal(old.utilization_pct, null);
  assert.equal(old.coverage_pct, 0);
  assert.ok(old.jobs.count > 0 && old.runner_minutes.total > 0 && old.recent.length);
  assert.ok(old.recent.every(j => j.created_at >= old.range.from && j.created_at < old.range.to));
  const partial = await zoom(mode, cutoff - day, cutoff + 11000);
  assert.equal(partial.range.sample_from, iso(cutoff));
  assert.equal(partial.range.step_s, 900);
  assert.equal(partial.timeseries.length, 1);
  assert.equal(partial.timeseries[0].t, iso(cutoff));
  assert.equal(partial.timeseries[0].waiting_jobs, null);
  assert.ok(partial.jobs.count >= old.jobs.count);
  const valid = bounds(end - minute, end);
  for (const q of ["from=" + iso(end), "to=" + iso(end), valid + "&window=1h", valid + "&" + valid,
    valid.replace("Z", ".000Z"), valid.replace("Z", "%2B01:00"), valid.replace("11-24", "02-30"),
    bounds(end - 9000, end), bounds(cutoff - 1000, end), bounds(end - minute, end + 1000)]) {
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
  for (const k of ["jobs", "timeseries", "capability", "providers", "runner_minutes", "recent"]) {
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

func TestMockWaitingRefresh(t *testing.T) {
	t.Parallel()
	runJS(t, mockOverviewClock+`
const { WAITING_MODES } = await import("./js/mock_waiting.js");
for (const mode of WAITING_MODES) {
  clock = end + 999;
  const before = await zoom(mode, end - 3 * 3600000, end);
  clock += 121000;
  assert.deepEqual((await zoom(mode, end - 3 * 3600000, end)).timeseries, before.timeseries, mode);
  if (mode === "queuestale") {
    const after = await get(mode, "window=1h");
    assert.equal(after.github.queue.read_at, before.github.queue.read_at);
  }
  const paused = ["paused", "finished", "queuestale"].includes(mode);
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
  const earlier = await zoom(mode, end - 3 * day, end - 2 * day, "&repos=acme/api");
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
