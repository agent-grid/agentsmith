package web

import (
	"strings"
	"testing"
)

// The Overview reads at a glance: each card has one plain sentence under its
// number, and the detail (percentiles, coverage, runner and label names)
// sits behind a Details toggle that starts closed and stays open once the
// reader opened it, across a re-render.
func TestOverviewCardsSayItPlainly(t *testing.T) {
	got := runJS(t, cardHarness+`
const tile = (main, id) => { let f = null; walk(main, n => { if (!f && n.attrs && n.attrs["data-scope"] === "tile:" + id) f = n; }); return f; };
const part = (t, cls) => { let f = null; walk(t, n => { if (!f && n.classList && n.classList.contains(cls)) f = n; }); return f; };
const txt = n => (n ? n.textContent.replace(/\s+/g, " ").replace(/ ([.,)])/g, "$1").replace(/\( /g, "(").trim() : "none");
async function page(edit) {
  const main = new Node("main");
  const ctx = { main, query: new URLSearchParams("window=24h"), reload() {} };
  const d = await ov.load(ctx);
  d.ov.waiting = null; d.ov.running = [];
  d.ov.machines = { total: 3, online: 3, busy: 1, offline: 0, draining: 0 };
  d.ov.runners = { total: 10, online: 10, busy: 4, offline: 0, draining: 0, reserved: 0 };
  d.ov.jobs = { ...d.ov.jobs, count: 120, success_pct: 95, duration_p50_s: 143, queue_p50_s: 3, queue_p95_s: 462, queue_p99_s: 879 };
  d.ov.utilization_pct = 30; d.ov.coverage_pct = 100;
  d.ov.providers = [{ provider: "github", name: "GitHub-hosted", jobs: 2, minutes: 3 }];
  d.ov.runner_minutes = { fleet: 97, outside: 3, total: 100 };
  if (edit) edit(d.ov);
  ov.view(ctx, d);
  return main;
}
const ids = ["Machines online", "Busy runners", "Waiting for a runner", "Running", "Fleet jobs", "Median queue time", "Fleet utilization", "Fleet minutes"];
const a = await page();
for (const id of ids) console.log(id + ": " + txt(part(tile(a, id), "stat-say")));
// The detail is there, closed, and none of it is in the sentence.
const q = tile(a, "Median queue time");
const btn = part(q, "fold-toggle"), body = part(q, "fold-body");
console.log("fold:", btn.attrs["aria-expanded"], body.hidden, txt(body));
btn.listeners.click[0]();
console.log("opened:", btn.attrs["aria-expanded"], body.hidden);
const again = tile(await page(), "Median queue time");
console.log("after re-render:", part(again, "fold-toggle").attrs["aria-expanded"], part(again, "fold-body").hidden);
console.log("no fold without detail:", part(tile(a, "Machines online"), "fold-toggle") === null);
// Problems are said in the sentence, with a tone.
const b = await page(o => { o.utilization_pct = 85; o.coverage_pct = 60; o.jobs.queue_p95_s = 1200;
  o.runner_minutes = { fleet: 10, outside: 12, total: 22 }; o.providers = [{ provider: "blacksmith", name: "Blacksmith", jobs: 9, minutes: 12 }];
  o.runners = { total: 10, online: 10, busy: 10, offline: 0, draining: 0 }; });
for (const id of ["Busy runners", "Median queue time", "Fleet utilization", "Fleet minutes"]) {
  const s = part(tile(b, id), "stat-say");
  console.log(id + ": " + txt(s) + " [" + (s.classList.contains("warn") ? "warn" : "plain") + "]");
}
process.exit(0);`)
	want := `Machines online: All machines are up.
Busy runners: 6 runners are idle.
Waiting for a runner: No job is waiting.
Running: Nothing is running.
Fleet jobs: 95.0% succeeded. A typical job takes 2m 23s.
Median queue time: Half of the jobs get a runner within 3s. 1 in 20 waits longer than 7m 42s.
Fleet utilization: Runners have spare capacity.
Fleet minutes: 97% of CI time ran on your own runners.
fold: false true 95th percentile 7m 42s 99th percentile 14m 39s
opened: true false
after re-render: true false
no fold without detail: true
Busy runners: Every runner is busy. [plain]
Median queue time: Half of the jobs get a runner within 3s. 1 in 20 waits longer than 20m 00s. [warn]
Fleet utilization: Runners are close to full: above 70%, jobs start to queue. Based on partial data: machines reported 60% of the time. [warn]
Fleet minutes: Most CI time (55%) ran outside your runners, mostly on Blacksmith. [warn]`
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// A waiting group's one plain sentence names no runner, machine or label;
// those stay in the lines behind the row's Why toggle.
func TestWaitingPlainWhy(t *testing.T) {
	got := runJS(t, `const w = await import("./js/waiting.js");
const m = (runners, busy, pressure) => ({ machine: "mac-1", runners, busy, pressure: pressure || [], disk_pct: 94 });
for (const g of [
  { jobs: 7, matching: [m(2, 2)] },
  { jobs: 1, matching: [m(1, 1)] },
  { jobs: 3, matching: [m(3, 1)] },
  { jobs: 2, matching: [] },
  { jobs: 2, matching: [], possible: 1 },
  { jobs: 7, cause: "saturated", matching: [m(2, 2, ["disk_full", "memory_swap"])] },
  { jobs: 2, cause: "idle_match", matching: [m(2, 1)] },
]) console.log(w.plainWhy(g));`)
	want := `Every runner that can take them is busy (2 of 2).
The one runner that can take it is busy.
2 runners that can take them are free: GitHub should start one soon.
No online runner can take them.
No runner is sure to take them: 1 shared runner might.
The machine that can take them is 94% disk-full and swapping.
A runner that can take them is free: GitHub should start one soon.`
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	if strings.Contains(got, "mac-1") {
		t.Fatalf("the plain sentence names a machine:\n%s", got)
	}
}

// Benchmarks cells show the median duration and how it compares; queue time
// is not on the cell (it stays in the cell's details).
func TestBenchmarksCellsHideQueueTime(t *testing.T) {
	got := runJS(t, cardHarness+`
const bm = await import("./js/pages/benchmarks.js");
const main = new Node("main");
const ctx = { main, query: new URLSearchParams("window=7d"), reload() {}, setQuery() {}, nav: 0 };
const b = await bm.load(ctx);
bm.view(ctx, b);
let cells = 0, queue = 0, badges = 0, head = "";
walk(main, n => {
  if (n.classList && n.classList.contains("bench-cell")) cells++;
  if (n.classList && n.classList.contains("bench-queue")) queue++;
  if (n.classList && n.classList.contains("bench-badge")) badges++;
  if (n.tag === "h2") head = n.textContent;
});
console.log(cells > 0, queue, badges > 0, head);
process.exit(0);`)
	if got != "true 0 true Median duration by runner" {
		t.Fatalf("got %s", got)
	}
}
