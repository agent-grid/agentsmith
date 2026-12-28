package web

import (
	"strings"
	"testing"
)

// Jobs waiting: the warning row says why in one sentence, with the rest behind
// Why, and under a project filter the Live now heading names the two cards its
// scope chip is about. The cards are in live_cards_ui_test.go and
// window_cards_ui_test.go.
func TestWaitingRowSaysItPlainly(t *testing.T) {
	t.Parallel()
	got := runJS(t, cardHarness+`
const { openTotals } = await import("./js/mock_waiting.js");
const part = (t, cls) => { let f = null; walk(t, n => { if (!f && n.classList && n.classList.contains(cls)) f = n; }); return f; };
const txt = n => (n ? n.textContent.replace(/\s+/g, " ").replace(/ ([.,):])/g, "$1").replace(/\( /g, "(").trim() : "none");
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
  console.log(txt(part(row, "att-plain")) + " | " + txt(part(row, "fold-toggle")).replace(/^\S+ /, "") + " " + part(row, "fold-body").hidden
    + " | " + txt(head));
}
process.exit(0);`)
	want := strings.TrimSuffix(strings.Repeat("Both runners that can take them are busy. | Why true | Machines and runners: fleet-wide · live from agents\n", 3), "\n")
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
Both runners that can take them are busy, on mac-1, which is 94% disk-full and short of memory.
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
