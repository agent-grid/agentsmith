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
// minutes outside the fleet and what their share is of; a majority outside
// the fleet is flagged (#169 review).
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
    if (n.classList && n.classList.contains("stack-seg")) segs.push({ title: n.attrs.title || "", width: parseFloat((n.style && n.style.width) || "0") });
  });
  const mins = s => Number((s.match(/([0-9,]+) min/) || [0, "0"])[1].replace(/,/g, ""));
  const outsideSegs = segs.filter(s => !s.title.startsWith("Fleet:")).reduce((a, s) => a + mins(s.title), 0);
  const fleetSegment = segs.find(s => s.title.startsWith("Fleet:")) || { title: "", width: 0 };
  return { line: line.textContent.replace(/\s+/g, " ").replace(/ ,/g, ",").trim(), title: line.attrs.title, flag,
    segLabels: segs.map(x => x.title.split(":")[0]).join("|"), segTitles: segs.map(x => x.title).join("|"),
    outsideWidth: Math.round(segs.filter(s => !s.title.startsWith("Fleet:")).reduce((a, s) => a + s.width, 0) * 100) / 100,
    minOutsideWidth: Math.min(...segs.filter(s => !s.title.startsWith("Fleet:")).map(s => s.width), 100),
    outsideSegs, fleetSeg: mins(fleetSegment.title), fleetWidth: fleetSegment.width };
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
	// The line is the rounded exact outside total (31.2 → 31); each hover is
	// its provider's own rounded minutes (10.4 → 10), so they need not sum to
	// the line (the info tip says so).
	for _, want := range []string{`"line":"31 min outside · 26% of all, mostly GitHub-hosted"`, `"flag":false`, `"outsideSegs":30`, `"fleetSeg":90`,
		`"title":"31 min outside the fleet: 26% of all runner minutes, mostly GitHub-hosted"`} {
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
// the warning come from the unrounded minutes; the line's figure is the
// rounded exact outside total (62 s → 1 min).
func TestOverviewFleetMinutesShareUnrounded(t *testing.T) {
	got := runJS(t, cardHarness+`
const r = await render([
  { provider: "github", name: "GitHub-hosted", jobs: 1, minutes: 31 / 60 },
  { provider: "blacksmith", name: "Blacksmith", jobs: 1, minutes: 31 / 60 },
], { fleet: 84 / 60, outside: 62 / 60, total: 146 / 60 });
console.log(JSON.stringify(r));
process.exit(0);`)
	for _, want := range []string{`"line":"1 min outside · 42% of all,`, `"flag":false`, `"fleetSeg":1`, `GitHub-hosted: 1 min`, `Blacksmith: 1 min`} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %s in %s", want, got)
		}
	}
	if strings.Contains(got, "67%") {
		t.Errorf("share from rounded minutes: %s", got)
	}
}

// Slot 2 on #169: under a project filter the hover names the scope. A
// provider under 30 s keeps its bar segment and reads "<1 min" (#169, slot 1
// at 2c1a185: never hide outside use).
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
	// One repo: named. 6.8 of 26.8 is 25.4%; Blacksmith (12 s) reads "<1 min".
	for _, want := range []string{`of acme/web's runner minutes`, `"line":"7 min outside · 25% of all, mostly GitHub-hosted"`, `GitHub-hosted: 7 min`, `Blacksmith: <1 min`, `"fleetSeg":20`} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("one repo: lacks %s in %s", want, lines[0])
		}
	}
	if !strings.Contains(lines[0], `"segLabels":"Fleet|GitHub-hosted|Blacksmith"`) {
		t.Errorf("a 0 min provider is drawn: %s", lines[0])
	}
	if !strings.Contains(lines[1], "of the selected projects' runner minutes") {
		t.Errorf("several repos: %s", lines[1])
	}
	// Everything outside under 30 s: "<1", and still a segment.
	if !strings.Contains(lines[2], `"line":"<1 min outside · 3% of all, mostly Other"`) || !strings.Contains(lines[2], `Other: <1 min`) {
		t.Errorf("all below a minute: %s", lines[2])
	}
}

// Codex (slot 1) on #169 at 2c1a185: 87 s outside, split so every provider
// rounds to 0 min, showed "<1 min outside" and a 100% fleet bar. The line's
// figure is the rounded total of the exact outside seconds (87 s → 1 min),
// every provider keeps a bar segment (a tiny one at least a sliver), and a
// provider under 30 s reads "<1 min". With 20 s outside the line says "<1".
func TestOverviewFleetMinutesSmallOutside(t *testing.T) {
	got := runJS(t, cardHarness+`
const s = x => x / 60;
console.log(JSON.stringify(await render([
  { provider: "github", name: "GitHub-hosted", jobs: 1, minutes: s(29) },
  { provider: "blacksmith", name: "Blacksmith", jobs: 1, minutes: s(29) },
  { provider: "other", name: "Other", jobs: 1, minutes: s(29) },
], { fleet: s(1800), outside: s(87), total: s(1887) })));
console.log(JSON.stringify(await render([
  { provider: "github", name: "GitHub-hosted", jobs: 1, minutes: s(10) },
  { provider: "other", name: "Other", jobs: 1, minutes: s(10) },
], { fleet: s(1800), outside: s(20), total: s(1820) })));
process.exit(0);`)
	lines := strings.Split(got, "\n")
	if len(lines) != 2 {
		t.Fatalf("output:\n%s", got)
	}
	for i, want := range [][]string{
		{`"line":"1 min outside · 5% of all,`, `"segLabels":"Fleet|GitHub-hosted|Blacksmith|Other"`, `GitHub-hosted: <1 min`, `"fleetSeg":30`},
		{`"line":"<1 min outside · 1% of all,`, `"segLabels":"Fleet|GitHub-hosted|Other"`, `Other: <1 min`},
	} {
		for _, w := range want {
			if !strings.Contains(lines[i], w) {
				t.Errorf("case %d: lacks %s in %s", i, w, lines[i])
			}
		}
	}
	// The fleet never fills the bar while minutes ran outside, and every
	// provider is a visible sliver.
	for i, l := range lines {
		if strings.Contains(l, `"fleetWidth":100,`) || strings.Contains(l, `"outsideWidth":0,`) {
			t.Errorf("case %d: fleet fills the bar: %s", i, l)
		}
		if strings.Contains(l, `"minOutsideWidth":0,`) || strings.Contains(l, `"minOutsideWidth":0.`) || strings.Contains(l, `"minOutsideWidth":1,`) {
			t.Errorf("case %d: a provider segment is below the sliver: %s", i, l)
		}
	}
}

// segWidths: a nonzero segment below minPct is drawn at minPct, the room
// comes from the larger ones, and the widths still sum to 100.
func TestSegWidthsMinSliver(t *testing.T) {
	got := runJS(t, `
const { segWidths } = await import("./js/kit/gauge.js");
const w = segWidths([1800, 29, 29, 29, 0], 2);
console.log(w.map(x => x.toFixed(2)).join(","), w.reduce((a, x) => a + x, 0).toFixed(6));
console.log(segWidths([3, 1], 0).join(","));`)
	if got != "94.00,2.00,2.00,2.00,0.00 100.000000\n75,25" {
		t.Fatalf("got %q", got)
	}
}
