package web

import "testing"

// Counts from job records are drawn and worded apart from readings, and
// never enter the busy share or the peak.
func TestRunnersChartRebuiltFromJobs(t *testing.T) {
	t.Parallel()
	runJS(t, cardHarness+`
import assert from 'node:assert/strict';
const ch = await import('./js/charts.js');
const start = Date.parse('2026-11-01T00:00:00Z'), H = 3600e3;
const at = (i, p) => ({ t: new Date(start + i * H).toISOString(), busy_runners: null, online_runners: null, waiting_jobs: null, ...p });
const jobs = (busy, waiting, oldest = null) => ({ from_jobs: { busy_runners: busy, waiting_jobs: waiting, waiting_oldest_s: oldest } });
const pts = [at(0), at(1, jobs(3, 2, 90)), at(2, jobs(5, 0)), at(3, { busy_runners: 1, online_runners: 2, waiting_jobs: 1 }), at(4)];
const end = start + 5 * H, sum = ch.runnerSummary(pts, 3600, end), ws = ch.waitingSummary(pts, 3600, end);
assert.deepEqual([sum.buckets, sum.busyPct, sum.peak, sum.noDataS, sum.rebuiltS], [1, 100, 1, 7200, 7200]);
assert.deepEqual([ws.buckets, ws.peak, ws.noDataS, ws.rebuiltS], [1, 1, 7200, 7200]);
assert.ok(ch.runnerChartHasData([pts[2]]));
const svg = ch.runnerStates({ clientWidth: 800 }, pts, { stepMs: H, endMs: end, max: 5, waiting: true, height: 218, label: 'Runners' });
const all = []; (function walk(n) { if (n.attrs) all.push(n); for (const k of n.kids || []) walk(k); })(svg);
const count = c => all.filter(n => n.attrs.class === c).length;
// One pale run without an online area; the measured one keeps both.
assert.deepEqual(['busy rebuilt', 'busy', 'online', 'waiting rebuilt', 'waiting', 'nodata'].map(count), [1, 1, 1, 1, 1, 2]);
assert.match(svg.textContent, /From job records/);
assert.match(svg.textContent, /≈ 2/); // the top of the waiting lane is an estimate
process.exit(0);`)
}

// The demo beyond its raw week: the summary, legend, table and info text.
func TestOverviewRebuiltWords(t *testing.T) {
	t.Parallel()
	runJS(t, cardHarness+`
import assert from 'node:assert/strict';
const view = async (win, more = '') => {
  const main = new Node('main'), ctx = { main, query: new URLSearchParams('window=' + win + more), params: {}, reload() {}, repaint() {}, setQuery() {} };
  const d = await ov.load(ctx);
  ov.view(ctx, d);
  const all = []; (function walk(n) { all.push(n); for (const k of n.kids || []) walk(k); })(main);
  const button = all.find(n => n.attrs?.['data-key'] === 'runners-chart:toggle');
  all.find(n => n.attrs?.['aria-label'] === 'Runners chart data').hidden = true; // the fake DOM doesn't reflect the attribute
  for (const f of button.listeners.click) f({});
  return [d.ov.timeseries, main.textContent, all.find(n => n.attrs?.['aria-label'] === 'Runners chart data').textContent];
};
const [long, text, table] = await view('14d');
const old = long.filter(p => p.from_jobs);
assert.ok(old.length > 24 && old.every(p => p.busy_runners === null && p.online_runners === null && p.waiting_jobs === null));
assert.ok(old.some(p => p.from_jobs.busy_runners > 0));
for (const want of [/from job records for/, /From job records/, /were online is not known/, /These hours can read lower than recorded ones/]) assert.match(text, want);
assert.match(table, /From job records.*≈ /);
// Under a runner filter only the waits are rebuilt, and said so.
const [some, filtered, rows] = await view('14d', '&runner_labels=macos');
assert.ok(some.some(p => p.from_jobs?.waiting_jobs > 0) && some.every(p => !p.from_jobs || p.from_jobs.busy_runners === null));
assert.match(filtered, /waiting jobs from job records for/);
assert.match(rows, /From job records/);
const [day, now] = await view('24h');
assert.ok(day.every(p => !p.from_jobs));
assert.doesNotMatch(now, /From job records|Pale with a dashed edge/);
process.exit(0);`)
}
