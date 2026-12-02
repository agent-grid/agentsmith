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
process.exit(0);`)
	want := strings.Join([]string{
		"classes are space-separated: true",
		"p50 segments 2, p95 2, p99 2",
		"dots 12",
		"no history 1 true",
		"bars 4",
		"21 Nov · no jobs",
		"20 Nov · 52 jobs · median 10s · 95th 1m 30s · 99th 5m 00s",
		"before history 2",
		"Median 11s · 95th 1m 35s · 99th 4m 50s · over 158 started fleet jobs · slowest day 23 Nov (95th 3m 20s)",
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
	src, err := os.ReadFile("static/js/pages/overview.js")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	for _, want := range []string{"ui.windowOf(ctx, '24h', OVERVIEW_WINDOWS)", "machine samples kept 7 days", "Job history starts", "queueTrendPanel(d, win)"} {
		if !strings.Contains(s, want) {
			t.Errorf("overview.js: no %q", want)
		}
	}
	if strings.Contains(s, "ui.windowPicker(ctx, win, ui.SAMPLE_WINDOWS)") {
		t.Error("the Overview window picker still offers only the sample windows")
	}
}
