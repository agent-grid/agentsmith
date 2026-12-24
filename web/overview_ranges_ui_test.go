package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The daily queue time chart (SPEC.md §7): a day without jobs breaks every
// line (a gap, never 0), days before job history are shaded, and each day's
// tooltip carries its numbers.
func TestQueueTrendChart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dom := filepath.Join(dir, "dom.mjs")
	if err := os.WriteFile(dom, []byte(fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
const qt = await import("./js/queuetrend.js");
const day = (d, n, p50, p95, p99, extra = {}) => ({ day: "2026-11-" + d, jobs_started: n, n, p50_s: p50, p95_s: p95, p99_s: p99, ...extra });
const days = [
  day("17", 0, null, null, null, { partial: true }), day("18", 0, null, null, null),
  day("19", 40, 8, 60, 120), day("20", 52, 10, 90, 300), day("21", 0, null, null, null),
  day("22", 61, 12, 100, 240), day("23", 5, 30, 200, 260, { partial: true }),
];
const svg = qt.trendChart(document.createElement("div"), days, { historyStart: "2026-11-19T09:30:00Z" });
const all = []; const walk = n => { all.push(n); (n.kids || []).forEach(walk); }; walk(svg);
const cls = n => (n.attrs && n.attrs.class) || "";
const lines = k => all.filter(n => n.tag === "path" && cls(n).includes("trend-line") && cls(n).includes(k)).length;
console.log("classes are space-separated: " + all.every(n => !cls(n).includes(",")));
console.log("p50 segments " + lines("p50") + ", p95 " + lines("p95") + ", p99 " + lines("p99"));
console.log("dots " + all.filter(n => n.tag === "circle").length);
console.log("no history " + all.filter(n => cls(n) === "nohist").length + " " + all.some(n => n.tag === "text" && n.textContent === "no job history"));
console.log("bars " + all.filter(n => n.tag === "rect" && cls(n).includes("trend-n")).length);
console.log(qt.dayText(days[4]));
console.log(qt.dayText(days[3]));
console.log("before history " + qt.daysBeforeHistory(days, "2026-11-19T09:30:00Z"));
console.log(qt.trendSummary(days, { queue_p50_s: 11, queue_p95_s: 95, queue_p99_s: 290 }).textContent.replace(/\s+/g, " ").replace(/ \)/g, ")").trim());
console.log("utc on chart " + all.some(n => n.tag === "text" && /UTC/.test(n.textContent)));
process.exit(0);`)
	want := strings.Join([]string{
		"classes are space-separated: true",
		"p50 segments 2, p95 2, p99 2",
		"dots 12",
		"no history 1 true",
		"bars 4",
		"21 Nov (UTC) · no jobs",
		"20 Nov (UTC) · 52 jobs · median 10s · p95 1m 30s · p99 5m 00s",
		"before history 2",
		"Median 11s · p95 1m 35s · p99 4m 50s · over 158 jobs · slowest day 22 Nov (p95 1m 40s)",
		"utc on chart true",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The mock answers longer windows like the server (SPEC.md §5.2): jobs over
// the whole window, the sample-based fields exactly the 7-day answer, a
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
console.log("samples are the 7-day answer: " + ["timeseries", "utilization_pct", "coverage_pct"].every(same));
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
	for _, want := range []string{"ui.windowOf(ctx, '24h', OVERVIEW_WINDOWS)", "machine samples kept 7 days", "Job history starts", "queueTrendPanel(d, win)",
		"[keptNote, runnersSummary("} {
		if !strings.Contains(s, want) {
			t.Errorf("overview.js: no %q", want)
		}
	}
	if strings.Contains(s, "ui.windowPicker(ctx, win, ui.SAMPLE_WINDOWS)") {
		t.Error("the Overview window picker still offers only the sample windows")
	}
}

// The trend's scale reaches the data (Codex review of #214): waits of 24 h
// and 48 h sit at different heights, and the top tick names the top.
// Slowest day (slot 2): whole days with at least 20 jobs only.
func TestQueueTrendScaleAndSlowestDay(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dom := filepath.Join(dir, "dom.mjs")
	if err := os.WriteFile(dom, []byte(fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
const qt = await import("./js/queuetrend.js");
const day = (d, n, p50, p95, p99, extra = {}) => ({ day: "2026-11-" + d, jobs_started: n, n, p50_s: p50, p95_s: p95, p99_s: p99, ...extra });
const days = [day("20", 30, 60, 3600, 86400), day("21", 30, 120, 7200, 172800)];
const svg = qt.trendChart(document.createElement("div"), days, {});
const all = []; const walk = n => { all.push(n); (n.kids || []).forEach(walk); }; walk(svg);
const p99 = all.filter(n => n.tag === "circle" && n.attrs.class === "trend-dot p99").map(n => n.attrs.cy);
console.log("24h and 48h at different heights " + (p99.length === 2 && p99[0] !== p99[1]));
const labels = all.filter(n => n.tag === "text").map(n => n.textContent);
console.log("top tick " + qt.logTop(172800) + " labelled " + labels.includes("2d") + ", 1d too " + labels.includes("1d"));
console.log("logTop 5 days " + qt.logTop(5 * 86400) + ", 100 days " + qt.logTop(100 * 86400));
const slow = d => (qt.slowestDay(d) || { day: "none" }).day;
console.log("slowest " + slow([
  day("20", 25, 5, 100, 200), day("21", 19, 5, 900, 900),   // too few jobs
  day("22", 40, 5, 300, 600), day("23", 50, 5, 999, 999, { partial: true }), // today
]));
console.log("none qualify " + slow([day("21", 3, 5, 900, 900), day("22", 50, 5, 100, 100, { partial: true })]));
process.exit(0);`)
	want := strings.Join([]string{
		"24h and 48h at different heights true",
		"top tick 172800 labelled true, 1d too true",
		"logTop 5 days 604800, 100 days 8640000",
		"slowest 2026-11-22",
		"none qualify none",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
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
