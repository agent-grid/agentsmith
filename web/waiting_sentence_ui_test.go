package web

import (
	"strings"
	"testing"
)

// The panel's row under a filter: each claim about runners names it, also
// beside the clause for the jobs that have none.
func TestCapabilityRowNamesTheFilter(t *testing.T) {
	got := runJS(t, `const w = await import("./js/waiting.js");
const now = Date.parse("2026-01-02T12:00:00Z"), labels = ["self-hosted", "gpu"], at = new Date(now - 60e3).toISOString();
const row = more => ({ labels, runners: 0, busy: 0, possible: 2, waiting: 3, waiting_runners: 0, waiting_possible: 2, waiting_possible_busy: 2, waiting_unmatched: 3, idle_can_take: 0, oldest_created_at: at, ...more });
const groups = [{ repo: "acme/web", labels, jobs: 2, eligible: 0, possible: 2, oldest_created_at: at }, { repo: "acme/api", labels, jobs: 1, eligible: 0, possible: 0, oldest_created_at: at }];
for (const more of [{}, { waiting_possible_busy: 1 }, { waiting_labels_unknown: 2, waiting_labels_unknown_busy: 2 }]) for (const scoped of [true, false]) console.log(w.capabilityState(row(more), { scoped, groups }, now)[1]);`)
	want := strings.Join([]string{
		"Both org runners in this filter that match are busy; group access not verified · no runner in this filter for 1 of the 3",
		"Both org runners that match are busy; group access not verified · no runner for 1 of the 3",
		"An org runner in this filter that matches is idle; group access not verified · no runner in this filter for 1 of the 3",
		"An org runner that matches is idle; group access not verified · no runner for 1 of the 3",
		"Both runners in this filter that might match are busy; labels not known · no runner in this filter for 1 of the 3",
		"Both runners that might match are busy; labels not known · no runner for 1 of the 3",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The row's sentence keeps "in this filter" for one runner and for many, on one
// machine and on several; only the tip says how much a machine is overloaded.
func TestRowWordsUnderPressure(t *testing.T) {
	got := runJS(t, `const w = await import("./js/waiting.js");
const m = (machine, runners, load, more = []) => ({ machine, runners, busy: runners, pressure: [...more, ...(load > 100 ? ["load_high"] : [])], disk_pct: 94, load_pct: load });
const show = (...matching) => { const g = { jobs: 2, cause: "saturated", matching }; for (const f of [false, true]) console.log(w.plainWhy(g, f) + " | " + w.causeText(g, f)); };
show(m("mac-1", 1, 101));
show(m("mac-1", 3, 150, ["disk_full", "memory_swap"]));
show(m("mac-1", 2, 327), m("mac-2", 1, 400));
show(m("mac-1", 2, 327), m("mac-2", 1, 40), m("mac-3", 1, 40));
console.log(w.causeText({ jobs: 1, cause: "saturated", matching: [{ ...m("mac-1", 1, 200), load_pct: null }] }));`)
	want := strings.Join([]string{
		"The one runner that can take them is busy, on mac-1, which is overloaded. | 1 matches, busy, on mac-1, which is overloaded: just over the work its processors can do",
		"The one runner in this filter that can take them is busy, on mac-1, which is overloaded. | 1 runner in this filter matches, busy, on mac-1, which is overloaded: just over the work its processors can do",
		"All 3 runners that can take them are busy, on mac-1, which is 94% disk-full, short of memory and overloaded. | 3 match, all busy, on mac-1, which is 94% disk-full, short of memory and overloaded: about 1.5 times the work its processors can do",
		"All 3 runners in this filter that can take them are busy, on mac-1, which is 94% disk-full, short of memory and overloaded. | 3 runners in this filter match, all busy, on mac-1, which is 94% disk-full, short of memory and overloaded: about 1.5 times the work its processors can do",
		"All 3 runners that can take them are busy, on mac-1 and mac-2, which are short of disk or memory, or overloaded. | 3 match, all busy, on mac-1 and mac-2; mac-1 is overloaded: about 3 times the work its processors can do; mac-2 is overloaded: about 4 times the work its processors can do",
		"All 3 runners in this filter that can take them are busy, on mac-1 and mac-2, which are short of disk or memory, or overloaded. | 3 runners in this filter match, all busy, on mac-1 and mac-2; mac-1 is overloaded: about 3 times the work its processors can do; mac-2 is overloaded: about 4 times the work its processors can do",
		"All 4 runners that can take them are busy, on mac-1, mac-2 and 1 more; some of these machines are short of disk or memory, or overloaded. | 4 match, all busy, on mac-1, mac-2 and 1 more; mac-1 is overloaded: about 3 times the work its processors can do",
		"All 4 runners in this filter that can take them are busy, on mac-1, mac-2 and 1 more; some of these machines are short of disk or memory, or overloaded. | 4 runners in this filter match, all busy, on mac-1, mac-2 and 1 more; mac-1 is overloaded: about 3 times the work its processors can do",
		"1 matches, busy, on mac-1, which is overloaded",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// A scenario the mock server reads once, when it loads, needs a page of its own:
// this sets it before the modules load.
func mockScenario(scenario string) string {
	return `globalThis.sessionStorage = { v: { "agentsmith.mock": "` + scenario + `" }, getItem(k) { return this.v[k] ?? null; }, setItem(k, v) { this.v[k] = v; }, removeItem(k) { delete this.v[k]; } };
const modes = all => ("` + scenario + `" !== "1" ? ["` + scenario + `"] : ["", "healthy", ...all]);
`
}

// Nothing on the Overview calls runners "selected" or a machine "the machine
// with …", in any mock state, without and with each runner filter: the rows
// above the card, their Why lines and tips, the panel and the chart's notes.
func TestOverviewNeverSaysSelectedRunner(t *testing.T) {
	for _, scenario := range []string{"1", "slowed", "windows"} {
		t.Run("scenario "+scenario, func(t *testing.T) { testOverviewNeverSaysSelectedRunner(t, scenario) })
	}
}

func testOverviewNeverSaysSelectedRunner(t *testing.T, scenario string) {
	got := runJS(t, `globalThis.GH_STATE = "connected";`+strings.Replace(cardHarness, `const ov = await import`, mockScenario(scenario)+`const ov = await import`, 1)+`
const { handle } = await import("./js/mock.js");
const { WAITING_MODES } = await import("./js/mock_waiting.js");
const w = await import("./js/waiting.js");
const words = /selected (online |org )?runner|(outside|of) the selection|[Tt]he machines? (with|that can)|undefined|\bNaN\b|\.\.(?!\.)|\.,/;
let pages = 0, rows = 0, filtered = 0;
const bad = new Set();
const check = (at, t) => { const m = words.exec(t); if (m) bad.add(at + "…" + t.slice(Math.max(0, m.index - 80), m.index + 80) + "…"); };
const ctx = { main: null, query: new URLSearchParams("window=24h"), reload() {}, repaint() {} };
ctx.main = new Node("main");
const loaded = await ov.load(ctx);
for (const mode of modes(WAITING_MODES)) {
  const inv = await handle("GET", "/api/ui/runner-labels", null, mode);
  const filters = ["", ...(inv.group_options || []).map(g => "runner_groups=" + g.key), ...(inv.options || []).map(o => "runner_labels=" + encodeURIComponent(o))];
  const got = await Promise.all(filters.map(f => handle("GET", "/api/ui/overview?window=24h&" + f, null, mode)));
  for (const [i, f] of filters.entries()) {
    const at = mode + " " + f + ": ", o = got[i];
    ctx.main = new Node("main");
    ov.view(ctx, { ...loaded, ov: o, machines: null, details: [] });
    pages++;
    check(at, ctx.main.textContent);
    walk(ctx.main, n => {
      for (const v of Object.values(n.attrs || {})) if (typeof v === "string") check(at, v);
      if (n.attrs && n.attrs["data-scope"] === "waiting-plain") { rows++; if (o.waiting.scoped) filtered++; }
    });
    // The rows stop at three groups: the words of all of them.
    for (const g of (o.waiting && o.waiting.groups) || []) {
      const sel = !!o.waiting.scoped, s = w.plainWhy(g, sel);
      for (const t of [s, w.causeText(g, sel), ...w.whyLines(g, sel)]) check(at, t);
      if (!/[^.]\.$/.test(s) || (!sel && /this filter/.test(s)) || s.split("in this filter").length > 2) bad.add(at + s);
    }
  }
}
console.log([...bad].join("\n") || "ok", (modes([]).length === 1 ? pages : pages > 60 && rows > 60 && filtered > 40) ? "enough" : [pages, rows, filtered].join());
process.exit(0);`)
	if got != "ok enough" {
		t.Fatal(got)
	}
}
