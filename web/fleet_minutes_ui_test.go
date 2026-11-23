package web

import (
	"strings"
	"testing"
)

// ?mock=1 serves Overview.runner_minutes like the server: fleet is the
// fleet jobs' minutes, outside is the provider rows' sum, and total is
// fleet + outside, in every Overview window (SPEC §3.1.1).
func TestMockRunnerMinutesAddUp(t *testing.T) {
	got := runJS(t, `
const store = new Map();
globalThis.sessionStorage = { getItem: k => (store.has(k) ? store.get(k) : null), setItem: (k, v) => store.set(k, String(v)) };
globalThis.location = { search: "" };
const { handle } = await import("./js/mock.js");
await handle("POST", "/api/ui/login", { password: "x" }, "");
for (const w of ["1h", "24h", "7d"]) {
  const d = await handle("GET", "/api/ui/overview?window=" + w, null, "");
  const m = d.runner_minutes;
  const providers = d.providers.reduce((a, p) => a + p.minutes, 0);
  const close = (a, b) => Math.abs(a - b) < 0.11;
  console.log(w, close(m.total, m.fleet + m.outside), close(m.fleet, d.jobs.minutes), close(m.outside, providers), m.fleet > 0);
}`)
	want := "1h true true true true\n24h true true true true\n7d true true true true"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The Overview row's last card is the split: Fleet minutes, then the
// minutes outside the fleet and what their share is of. Minutes are rounded
// once per provider, so the bar's per-provider minutes sum to the line's
// number; a majority outside the fleet is flagged (#169 review).
// cardHarness renders the Overview under Node with a fake DOM and defines
// render(providers, runner_minutes) → the Fleet minutes card's line, title,
// flag and bar (hover minutes per segment).
var cardHarness = `
` + fakeDOM + `Node.prototype.replaceChildren = function (...xs) { this.kids = []; this.append(...xs); };
globalThis.HTMLTableCellElement = class extends Node {};
globalThis.HTMLElement = Node;
globalThis.matchMedia = () => ({ matches: false, addEventListener() {}, removeEventListener() {} });
globalThis.ResizeObserver = class { observe() {} disconnect() {} };
// The project filter (projects.js) reads the history entry and remembers
// the last filter; no filter here.
globalThis.history = { state: null, replaceState() {}, pushState() {} };
globalThis.localStorage = { getItem: () => null, setItem() {}, removeItem() {} };
const ov = await import("./js/pages/overview.js");
const walk = (n, f) => { f(n); for (const k of n.kids || []) walk(k, f); };
const card = main => {
  let found = null;
  walk(main, n => { if (!found && n.attrs && n.attrs["data-scope"] === "tile:Fleet minutes") found = n; });
  return found;
};
async function render(providers, rm, repos) {
  const main = new Node("main");
  const ctx = { main, query: new URLSearchParams("window=24h"), reload() {} };
  const d = await ov.load(ctx);
  d.ov.providers = providers;
  d.ov.runner_minutes = rm;
  if (repos) d.ov.repos = repos;
  ov.view(ctx, d);
  const c = card(main);
  let line = null, flag = false, segs = [];
  walk(c, n => {
    if (n.classList && n.classList.contains("fm-line")) line = n;
    if (n.classList && n.classList.contains("flag")) flag = true;
    if (n.classList && n.classList.contains("stack-seg")) segs.push(n.attrs.title || "");
  });
  const mins = s => Number((s.match(/([0-9,]+) min/) || [0, "0"])[1].replace(/,/g, ""));
  const outsideSegs = segs.filter(s => !s.startsWith("Fleet:")).reduce((a, s) => a + mins(s), 0);
  return { line: line.textContent.replace(/\s+/g, " ").replace(/ ,/g, ",").trim(), title: line.attrs.title, flag, segLabels: segs.map(x => x.split(":")[0]).join("|"), outsideSegs, fleetSeg: mins(segs.find(s => s.startsWith("Fleet:")) || "") };
}
`

func TestOverviewFleetMinutesCard(t *testing.T) {
	got := runJS(t, cardHarness+`
// Fractions: three providers at 10.4 min round to 10 each, 30 outside
// (rounding the 31.2 sum would say 31).
const a = await render([
  { provider: "github", name: "GitHub-hosted", jobs: 2, minutes: 10.4 },
  { provider: "blacksmith", name: "Blacksmith", jobs: 2, minutes: 10.4 },
  { provider: "other", name: "Other", jobs: 1, minutes: 10.4 },
], { fleet: 89.6, outside: 31.2, total: 120.8 });
console.log(JSON.stringify(a));
const b = await render([{ provider: "blacksmith", name: "Blacksmith", jobs: 9, minutes: 12 }], { fleet: 10, outside: 12, total: 22 });
console.log(JSON.stringify(b));
process.exit(0); // the page starts refresh timers`)
	lines := strings.Split(got, "\n")
	if len(lines) != 2 {
		t.Fatalf("output:\n%s", got)
	}
	// Mostly fleet: no flag; the line names what the share is of.
	a := lines[0]
	for _, want := range []string{`"line":"30 min outside · 26% of all, mostly GitHub-hosted"`, `"flag":false`, `"outsideSegs":30`, `"fleetSeg":90`,
		`"title":"30 min outside the fleet: 26% of all runner minutes, mostly GitHub-hosted"`} {
		if !strings.Contains(a, want) {
			t.Errorf("mostly fleet: lacks %s in %s", want, a)
		}
	}
	// Mostly outside (55%): flagged.
	b := lines[1]
	for _, want := range []string{`"line":"12 min outside · 55% of all, mostly Blacksmith"`, `"flag":true`, `"outsideSegs":12`} {
		if !strings.Contains(b, want) {
			t.Errorf("mostly outside: lacks %s in %s", want, b)
		}
	}
}

// Codex's repro on #169 (a76c5aa): 84 s on the fleet and two providers at
// 31 s each is 62 of 146 s outside, 42.5%. Rounding each provider to 1 min
// first made the card say 67% and raise the majority warning. The share and
// the warning come from the unrounded minutes; the shown minutes are each
// rounded once, and the bar's hover minutes still sum to the line's number.
func TestOverviewFleetMinutesShareUnrounded(t *testing.T) {
	got := runJS(t, cardHarness+`
const r = await render([
  { provider: "github", name: "GitHub-hosted", jobs: 1, minutes: 31 / 60 },
  { provider: "blacksmith", name: "Blacksmith", jobs: 1, minutes: 31 / 60 },
], { fleet: 84 / 60, outside: 62 / 60, total: 146 / 60 });
console.log(JSON.stringify(r));
process.exit(0);`)
	for _, want := range []string{`"line":"2 min outside · 42% of all,`, `"flag":false`, `"outsideSegs":2`, `"fleetSeg":1`} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %s in %s", want, got)
		}
	}
	if strings.Contains(got, "67%") {
		t.Errorf("share from rounded minutes: %s", got)
	}
}

// Slot 2 on #169: under a project filter the hover names the scope, and a
// provider that rounds to 0 min gets no bar segment (its 0 adds nothing to
// the shown sum, so the line and bar still agree).
func TestOverviewFleetMinutesScopeAndZeroProviders(t *testing.T) {
	got := runJS(t, cardHarness+`
const providers = [
  { provider: "github", name: "GitHub-hosted", jobs: 3, minutes: 6.6 },
  { provider: "blacksmith", name: "Blacksmith", jobs: 1, minutes: 0.2 },
];
const rm = { fleet: 20, outside: 6.8, total: 26.8 };
console.log(JSON.stringify(await render(providers, rm, ["acme/web"])));
console.log(JSON.stringify(await render(providers, rm, ["acme/web", "acme/api"])));
console.log(JSON.stringify(await render([{ provider: "other", name: "Other", jobs: 1, minutes: 0.3 }], { fleet: 9, outside: 0.3, total: 9.3 })));
process.exit(0);`)
	lines := strings.Split(got, "\n")
	if len(lines) != 3 {
		t.Fatalf("output:\n%s", got)
	}
	// One repo: named. 7 of 26.8 is 25.4%; Blacksmith (0 min shown) has no segment.
	for _, want := range []string{`of acme/web's runner minutes`, `"line":"7 min outside · 25% of all, mostly GitHub-hosted"`, `"outsideSegs":7`, `"fleetSeg":20`} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("one repo: lacks %s in %s", want, lines[0])
		}
	}
	if !strings.Contains(lines[0], `"segLabels":"Fleet|GitHub-hosted"`) {
		t.Errorf("a 0 min provider is drawn: %s", lines[0])
	}
	if !strings.Contains(lines[1], "of the selected projects' runner minutes") {
		t.Errorf("several repos: %s", lines[1])
	}
	// Everything outside rounds to 0: "<1", no segment.
	if !strings.Contains(lines[2], `"line":"<1 min outside · 3% of all"`) || !strings.Contains(lines[2], `"outsideSegs":0`) {
		t.Errorf("all below a minute: %s", lines[2])
	}
}
