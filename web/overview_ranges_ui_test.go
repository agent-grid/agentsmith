package web

import (
	"os"
	"strings"
	"testing"
)

// Missing values break each series independently. A measured zero
// stays visible and waits longer than a day keep their distinct heights.
func TestQueueTimeLane(t *testing.T) {
	t.Parallel()
	runJS(t, fakeDOM+`
import assert from 'node:assert/strict';
const { runnerStates } = await import('./js/charts.js');
const { queueTimeTip } = await import('./js/queuetrend.js');
const start = Date.parse('2026-11-17T08:00:00Z'), hour = 3600e3;
const at = i => new Date(start + i * hour).toISOString();
const q = (i, n, p50_s = null, p95_s = null) => ({ t: at(i), n, p50_s, p95_s });
const rows = [q(0, 2), q(1, 20, 0, 86400), q(2, 3, 30), q(3, 0), q(4, 40, 90, 172800), q(5, 5, 10)];
const end = start + 6 * hour;
const plot = queueTimes => runnerStates({ clientWidth: 640 }, rows.map(({t}) => ({t})), {
  height: 218, stepMs: hour, endMs: end, waiting: true, queueTimes,
});
const svg = plot(rows);
const lane = svg.kids.find(n => n.classList.contains('queue-time-lane'));
assert.match(lane.textContent, /Queue time.*Median.*2d/);
assert.doesNotMatch(lane.textContent, /UTC/);
const median = lane.kids.find(n => n.tag === 'path' && n.classList.contains('p50'));
assert.equal(median.attrs.d.match(/M/g).length, 2);
assert.equal(median.attrs.d.match(/L/g).length, 2);
const dots = lane.kids.filter(n => n.tag === 'circle' && n.classList.contains('p95'));
assert.deepEqual(dots.map(n => +n.attrs.cx), [184, 484]);
assert.ok(+dots[0].attrs.cy > +dots[1].attrs.cy);
const tip = i => queueTimeTip(rows, start + i * hour, end).join(' ');
assert.match(tip(0), /Too few jobs/);
assert.match(tip(1), /17 Nov(?: 2026)? 01:00 to 02:00 PT.*Median 0s.*p95 1d/);
assert.doesNotMatch(tip(2), /p95/);
assert.match(tip(3), /No recorded waits/);
assert.match(tip(5), /05:00 to 06:00 PT/);
assert.match(plot([q(0, 1)]).textContent, /Too few jobs/);
assert.match(plot([]).textContent, /No recorded waits/);
// A two-day zoom can fit several ticks per date. Keep the times distinct.
const zoom = runnerStates({ clientWidth: 1200 }, rows.map(({t}) => ({t})), { stepMs: hour, endMs: start + 48 * hour });
const labels = zoom.kids.filter(n => n.tag === 'text' && n.attrs.y === '165').map(n => n.textContent);
assert.equal(labels.length, 8);
assert.ok(labels.every(t => t.includes(':')));
process.exit(0);`)
}

// The mock answers longer windows like the server (SPEC.md §5.2): jobs over
// the whole window, only utilization and coverage limited to the raw week, a
// daily trend over every day of the window, where job history starts, and
// Capacity answering 30d for 7 days and saying so.
func TestMockOverviewLongWindows(t *testing.T) {
	t.Parallel()
	got := runJS(t, `
const store = new Map();
globalThis.window = globalThis;
globalThis.localStorage = { getItem: k => store.get(k) ?? null, setItem: (k, v) => store.set(k, String(v)), removeItem: k => store.delete(k) };
globalThis.sessionStorage = globalThis.localStorage;
Object.defineProperty(globalThis, "location", { value: { search: "?mock=1", hash: "#/overview" } });
const t0 = Date.now();
Date.now = () => t0; // every answer for the same instant
const { handle } = await import("./js/mock.js");
const ov = w => handle("GET", "/api/ui/overview?window=" + w, undefined, "1");
const week = await ov("7d"), month = await ov("30d"), quarter = await ov("90d");
const same = k => JSON.stringify(week[k]) === JSON.stringify(month[k]);
console.log("30d window " + month.window + " sample_window " + month.sample_window + " (7d: " + week.sample_window + ")");
console.log("samples are the 7-day answer: " + ["utilization_pct", "coverage_pct"].every(same));
console.log("full axis: " + [week,month,quarter].every(o => {
  const first = Date.parse(o.timeseries[0].t);
  return first === Date.parse(o.queue_times[0].t) && Date.parse(o.chart_end) - first === parseInt(o.window) * 86400e3 &&
    o.queue_times.reduce((n,q) => n + q.n, 0) === o.jobs.queue_jobs;
}));
console.log("jobs cover more: " + (month.jobs.count >= week.jobs.count));
console.log("trend days 7d " + week.queue_trend.length + ", 30d " + month.queue_trend.length + ", 90d " + quarter.queue_trend.length);
const hs = Date.parse(month.history_start);
console.log("history starts inside 30d, before 7d: " + (hs > t0 - 30 * 86400e3 && hs < t0 - 7 * 86400e3));
const startDay = month.history_start.slice(0, 10);
console.log("gaps before history: " + month.queue_trend.filter(d => d.day < startDay).every(d => d.n === 0 && d.p50_s === null && d.p99_s === null));
console.log("days with data: " + (month.queue_trend.filter(d => d.n > 0).length >= 9));
console.log("windows " + month.windows.join(","));
const cap = await handle("GET", "/api/ui/capacity?window=30d", undefined, "1");
const cap7 = await handle("GET", "/api/ui/capacity?window=7d", undefined, "1");
console.log("capacity 30d: window " + cap.window + ", effective_window " + cap.effective_window + ", the 7-day numbers " + (JSON.stringify(cap.fleet) === JSON.stringify(cap7.fleet)));
process.exit(0);`)
	want := strings.Join([]string{
		"30d window 30d sample_window 7d (7d: 7d)",
		"samples are the 7-day answer: true",
		"full axis: true",
		"jobs cover more: true",
		"trend days 7d 0, 30d 31, 90d 91",
		"history starts inside 30d, before 7d: true",
		"gaps before history: true",
		"days with data: true",
		"windows 1h,24h,7d,14d,30d",
		"capacity 30d: window 30d, effective_window 7d, the 7-day numbers true",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The Overview reads its own windows, not the 7-day sample list, and says
// so when its sample-based parts cover less than the window.
func TestOverviewLongWindowWords(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("static/js/pages/overview.js")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	for _, want := range []string{"ui.windowOf(ctx, '24h', OVERVIEW_WINDOWS)", "machine samples kept 7 days", "Job history starts", "d.queue_times",
		"queueTimes: waits"} {
		if !strings.Contains(s, want) {
			t.Errorf("overview.js: no %q", want)
		}
	}
	if strings.Contains(s, "ui.windowPicker(ctx, win, ui.SAMPLE_WINDOWS)") {
		t.Error("the Overview window picker still offers only the sample windows")
	}
}

// ?mock=waiting shows the trend and the history note at 14d and 30d, as
// ?mock=1 does (slot 2 review of #214).
func TestMockWaitingLongWindows(t *testing.T) {
	t.Parallel()
	got := runJS(t, `
const store = new Map();
globalThis.window = globalThis;
globalThis.localStorage = { getItem: k => store.get(k) ?? null, setItem: (k, v) => store.set(k, String(v)), removeItem: k => store.delete(k) };
globalThis.sessionStorage = globalThis.localStorage;
Object.defineProperty(globalThis, "location", { value: { search: "?mock=waiting", hash: "#/overview" } });
const { handle } = await import("./js/mock.js");
for (const w of ["7d", "14d", "30d"]) {
  const ov = await handle("GET", "/api/ui/overview?window=" + w, undefined, "waiting");
  const hs = Date.parse(ov.history_start);
  const before = ov.queue_trend.filter(d => d.day < ov.history_start.slice(0, 10));
  const n = ov.queue_trend.reduce((a, d) => a + d.n, 0);
  console.log(w + ": trend " + ov.queue_trend.length + ", history inside " + (hs > Date.now() - (parseInt(w) * 86400e3)) +
    ", gaps before it " + before.every(d => d.n === 0 && d.p50_s === null) + ", data after " + ov.queue_trend.some(d => d.n > 0) +
    ", tiles follow the trend " + (!n || ov.jobs.count === n));
}
process.exit(0);`)
	want := strings.Join([]string{
		"7d: trend 0, history inside false, gaps before it true, data after false, tiles follow the trend true",
		"14d: trend 15, history inside true, gaps before it true, data after true, tiles follow the trend true",
		"30d: trend 31, history inside true, gaps before it true, data after true, tiles follow the trend true",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// Past 30 days the Overview's drill-downs open Jobs for its last 30 days
// and say so; up to 30 days they carry the window (Codex review of #214).
func TestOverviewJobsLinksCarryTheWindow(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("static/js/pages/overview.js")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	for _, want := range []string{
		"function jobsLink(win)",
		"`#/jobs?window=${encodeURIComponent(jobsLink(win).win)}&provider=fleet`, hrefNote: jobsLink(win).note",
		"`#/jobs?window=${encodeURIComponent(jl.win)}&provider=${encodeURIComponent(p.provider)}`",
		"jl.note ? 'View jobs, last 30 days' : 'View all jobs'",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("overview.js: no %q", want)
		}
	}
	if strings.Contains(s, "`#/jobs?window=${encodeURIComponent(win)}") {
		t.Error("overview.js still links to Jobs with the raw Overview window")
	}
}
