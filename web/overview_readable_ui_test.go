package web

import "testing"

// The Live now cards read at a glance: each has one plain sentence under its
// number. Its detail sits behind a Details toggle that starts closed and
// stays open once the reader opened it, across a re-render. The cards of the
// picked window are in window_cards_ui_test.go.
func TestOverviewCardsSayItPlainly(t *testing.T) {
	t.Parallel()
	got := runJS(t, cardHarness+`
const { openTotals } = await import("./js/mock_waiting.js");
const tile = (main, id) => { let f = null; walk(main, n => { if (!f && n.attrs && n.attrs["data-scope"] === "tile:" + id) f = n; }); return f; };
const part = (t, cls) => { let f = null; walk(t, n => { if (!f && n.classList && n.classList.contains(cls)) f = n; }); return f; };
const txt = n => (n ? n.textContent.replace(/\s+/g, " ").replace(/ ([.,):])/g, "$1").replace(/\( /g, "(").trim() : "none");
async function page(edit) {
  const main = new Node("main");
  const ctx = { main, query: new URLSearchParams("window=24h"), reload() {} };
  const d = await ov.load(ctx);
  d.ov.waiting = null; d.ov.running = []; d.ov.live = openTotals([]);
  d.ov.machines = { total: 3, online: 3, busy: 1, offline: 0, draining: 0 };
  d.ov.runners = { total: 10, online: 10, busy: 4, offline: 0, draining: 0, reserved: 1 };
  d.ov.jobs = { ...d.ov.jobs, count: 120, success_pct: 95, duration_p50_s: 143, queue_mean_s: 83, queue_p5_s: 2, queue_p10_s: 3, queue_p50_s: 3, queue_p95_s: 462, queue_p99_s: 879,
    queue_jobs: 120, queue_over_5m: 12, queue_over_5m_pct: 10 };
  d.ov.utilization_pct = 30; d.ov.coverage_pct = 100;
  d.ov.providers = [{ provider: "github", name: "GitHub-hosted", jobs: 2, minutes: 3 }];
  d.ov.runner_minutes = { fleet: 97, outside: 3, total: 100 };
  if (edit) edit(d.ov);
  ov.view(ctx, d);
  return main;
}
const ids = ["Machines online", "Busy runners", "Waiting for a runner", "Running"];
const a = await page();
for (const id of ids) console.log(id + ": " + txt(part(tile(a, id), "stat-say")));
// The detail is there, closed, and none of it is in the sentence.
const q = tile(a, "Busy runners");
const btn = part(q, "fold-toggle"), body = part(q, "fold-body");
console.log("fold:", btn.attrs["aria-expanded"], btn.attrs["aria-label"], body.hidden);
btn.listeners.click[0]();
console.log("opened:", btn.attrs["aria-expanded"], body.hidden);
const again = tile(await page(), "Busy runners");
console.log("after re-render:", part(again, "fold-toggle").attrs["aria-expanded"], part(again, "fold-body").hidden);
console.log("no fold without detail:", part(tile(a, "Machines online"), "fold-toggle") === null);
// Problems are said in the sentence, with a tone.
const b = await page(o => {
  o.runners = { total: 10, online: 10, busy: 10, offline: 0, draining: 0 };
  o.machines = { total: 3, online: 1, busy: 1, offline: 2, draining: 0 }; });
const tone = s => (s.classList.contains("fail") ? "fail" : s.classList.contains("warn") ? "warn" : "plain");
for (const id of ["Machines online", "Busy runners"]) {
  const s = part(tile(b, id), "stat-say");
  console.log(id + ": " + txt(s) + " [" + tone(s) + "]");
}
// Jobs waiting: the warning row says why in one sentence with the rest
// behind Why, and the cards say a long wait in words. Under a project
// filter the row heading names the two cards its scope chip is about.
const group = (min) => ({ repo: "acme/web", labels: ["self-hosted", "macos", "mac-ci"], jobs: 2, oldest_created_at: new Date(Date.now() - min * 60e3).toISOString(),
  matching: [{ machine: "mac-1", runners: 2, busy: 2 }], idle: [] });
const job = (id, min) => ({ id, repo: "acme/web", name: "unit", workflow: "CI", status: "queued", created_at: new Date(Date.now() - min * 60e3).toISOString() });
for (const min of [5, 15, 45]) {
  const main = new Node("main");
  const ctx = { main, query: new URLSearchParams("window=24h"), reload() {}, repaint() {} };
  const d = await ov.load(ctx);
  d.ov.waiting = { jobs: 2, groups: [group(min)] }; d.ov.running = [job(1, min), job(2, 1)]; d.ov.live = openTotals(d.ov.running);
  d.sel.repos = ["acme/web"]; d.ov.repos = ["acme/web"];
  ov.view(ctx, d);
  let row = null, head = null;
  walk(main, n => { const sc = n.attrs && n.attrs["data-scope"] || ""; if (/^queue:.*:why$/.test(sc)) row = n; if (sc === "live-scope") head = n; });
  const w = part(tile(main, "Waiting for a runner"), "stat-say"), r = part(tile(main, "Busy runners"), "stat-say");
  console.log(min + "m: " + txt(part(row, "att-plain")) + " | " + txt(part(row, "fold-toggle")).replace(/^\S+ /, "") + " " + part(row, "fold-body").hidden
    + " | " + txt(w).replace(/\d+m \d+s/, "T") + " [" + tone(w) + "] | " + txt(r) + " [" + tone(r) + "]" + (part(tile(main, "Busy runners"), "stat-sub-line") ? " " + txt(part(tile(main, "Busy runners"), "stat-sub-line")).replace(/\d+m \d+s/, "T") : "") + " | " + txt(head));
}
process.exit(0);`)
	want := `Machines online: All machines are up.
Busy runners: 6 runners are idle.
Waiting for a runner: No job is waiting.
Running: Nothing is running.
fold: false Details: Busy runners true
opened: true false
after re-render: true false
no fold without detail: true
Machines online: 2 machines are offline. [warn]
Busy runners: Every runner is busy. [plain]
5m: Both runners that can take them are busy. | Why true | The oldest has waited T. [plain] | 2 jobs are waiting for a runner. The 2 runners that can take them are both busy, on mac-1. [plain] | Machines and runners: fleet-wide
15m: Both runners that can take them are busy. | Why true | The oldest has waited T: a long wait. [warn] | 2 jobs are waiting for a runner. The 2 runners that can take them are both busy, on mac-1. [warn] The oldest job has waited T: a long wait. | Machines and runners: fleet-wide
45m: Both runners that can take them are busy. | Why true | The oldest has waited T: far too long. [fail] | 2 jobs are waiting for a runner. The 2 runners that can take them are both busy, on mac-1. [fail] The oldest job has waited T: far too long. | Machines and runners: fleet-wide`
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// A waiting group's one plain sentence names no runner or label, and a machine
// only when something is wrong there; the rest stays in the lines behind the
// row's Why toggle.
func TestWaitingPlainWhy(t *testing.T) {
	t.Parallel()
	got := runJS(t, `const w = await import("./js/waiting.js");
const m = (runners, busy, pressure) => ({ machine: "mac-1", runners, busy, pressure: pressure || [], disk_pct: 94 });
for (const g of [
  { jobs: 7, matching: [m(2, 2)] },
  { jobs: 1, matching: [m(1, 1)] },
  { jobs: 3, matching: [m(3, 1)] },
  { jobs: 2, matching: [] },
  { jobs: 2, matching: [], possible: 1, possible_busy: 1 },
  { jobs: 7, cause: "saturated", matching: [m(2, 2, ["disk_full", "memory_swap"])] },
  { jobs: 2, cause: "idle_match", matching: [m(2, 1)] },
  { jobs: 7, cause: "saturated", matching: [m(2, 2, ["disk_full"]), m(1, 1)] },
  { jobs: 1, cause: "hosted" }, { jobs: 3, cause: "hosted" },
  { jobs: 1, cause: "labels_unknown" }, { jobs: 3, cause: "labels_unknown" },
]) console.log(w.plainWhy(g));`)
	want := `Both runners that can take them are busy.
The one runner that can take it is busy.
2 runners that can take them are free: GitHub should start one soon.
No online runner can take them.
No runner is sure to take them: 1 org runner might, but it is busy (group access not verified).
Both runners that can take them are busy, on mac-1, which is 94% disk-full and swapping.
A runner that can take them is free: GitHub should start one soon.
All 3 runners that can take them are busy, on mac-1 and mac-1; some of these machines are short of disk or memory, or overloaded.
It asks for GitHub-hosted runners: none of your runners takes it.
They ask for GitHub-hosted runners: none of your runners takes them.
What it asks for is not known from its labels: it names none, and may ask for a runner group.
What they ask for is not known from their labels: they name none, and may ask for a runner group.`
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// Benchmarks cells show the median duration and how it compares; queue time
// is not on the cell (it stays in the cell's details).
func TestBenchmarksCellsHideQueueTime(t *testing.T) {
	t.Parallel()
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
