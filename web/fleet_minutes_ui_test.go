package web

import (
	"strings"
	"testing"
)

// ?mock=1 serves Overview.runner_minutes like the server: fleet is the
// fleet jobs' minutes, outside is the provider rows' sum, and total is
// fleet + outside, in every Overview window (SPEC §3.1.1). The clock is
// pinned to a time of day at which the generated history has no finished
// fleet job in the last hour.
func TestMockRunnerMinutesAddUp(t *testing.T) {
	t.Parallel()
	got := runJS(t, `
const RealDate = Date, NOW = RealDate.parse("2026-12-22T06:40:00Z");
globalThis.Date = class extends RealDate {
  constructor(...a) { super(...(a.length ? a : [NOW])); }
  static now() { return NOW; }
};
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

// The Overview row's last card is the split: Minutes, then the
// minutes outside the fleet and what their share is of; a majority outside
// the fleet is flagged (#169 review).
// cardHarness renders the Overview under Node with a fake DOM and defines
// render(providers, runner_minutes) → the Minutes card's line, title,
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
  walk(main, n => { if (!found && n.attrs && n.attrs["data-scope"] === "tile:Minutes") found = n; });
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
  const tableRows = [];
  walk(main, n => { if (n.attrs && /^provider:/.test(n.attrs["data-scope"] || "")) tableRows.push(n.textContent.replace(/\s+/g, " ").trim()); });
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
    outsideSegs, fleetSeg: mins(fleetSegment.title), fleetWidth: fleetSegment.width, tableRows: tableRows.join("|") };
}
`

func TestOverviewFleetMinutesCard(t *testing.T) {
	t.Parallel()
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
	for _, want := range []string{`"line":"31 min on other runners · 26% of all, mostly GitHub-hosted"`, `"flag":false`, `"outsideSegs":30`, `"fleetSeg":90`,
		`"title":"31 min on other runners: 26% of all runner minutes, mostly GitHub-hosted"`} {
		if !strings.Contains(a, want) {
			t.Errorf("mostly fleet: lacks %s in %s", want, a)
		}
	}
	// Mostly outside (55%): flagged.
	b := lines[1]
	for _, want := range []string{`"line":"12 min on other runners · 55% of all, mostly Blacksmith"`, `"flag":true`, `"outsideSegs":12`} {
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
	t.Parallel()
	got := runJS(t, cardHarness+`
const r = await render([
  { provider: "github", name: "GitHub-hosted", jobs: 1, minutes: 31 / 60 },
  { provider: "blacksmith", name: "Blacksmith", jobs: 1, minutes: 31 / 60 },
], { fleet: 84 / 60, outside: 62 / 60, total: 146 / 60 });
console.log(JSON.stringify(r));
process.exit(0);`)
	for _, want := range []string{`"line":"1 min on other runners · 42% of all,`, `"flag":false`, `"fleetSeg":1`, `GitHub-hosted: 1 min`, `Blacksmith: 1 min`} {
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
	t.Parallel()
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
	for _, want := range []string{`of acme/web's runner minutes`, `"line":"7 min on other runners · 25% of all, mostly GitHub-hosted"`, `GitHub-hosted: 7 min`, `Blacksmith: <1 min`, `"fleetSeg":20`} {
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
	if !strings.Contains(lines[2], `"line":"<1 min on other runners · 3% of all, mostly Other"`) || !strings.Contains(lines[2], `Other: <1 min`) {
		t.Errorf("all below a minute: %s", lines[2])
	}
}

// Codex (slot 1) on #169 at 2c1a185: 87 s outside, split so every provider
// rounds to 0 min, showed "<1 min outside" and a 100% fleet bar. The line's
// figure is the rounded total of the exact outside seconds (87 s → 1 min),
// every provider keeps a bar segment (a tiny one at least a sliver), and a
// provider under 30 s reads "<1 min". With 20 s outside the line says "<1".
func TestOverviewFleetMinutesSmallOutside(t *testing.T) {
	t.Parallel()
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
		{`"line":"1 min on other runners · 5% of all,`, `"segLabels":"Fleet|3 providers, <1 min each"`, `3 providers, <1 min each`, `"fleetSeg":30`},
		{`"line":"<1 min on other runners · 1% of all,`, `"segLabels":"Fleet|2 providers, <1 min each"`, `2 providers, <1 min each`},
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
	t.Parallel()
	got := runJS(t, `
const { segWidths } = await import("./js/kit/gauge.js");
const w = segWidths([1800, 29, 29, 29, 0], 2);
console.log(w.map(x => x.toFixed(2)).join(","), w.reduce((a, x) => a + x, 0).toFixed(6));
console.log(segWidths([3, 1], 0).join(","));`)
	if got != "94.00,2.00,2.00,2.00,0.00 100.000000\n75,25" {
		t.Fatalf("got %q", got)
	}
}

// Codex (slot 1) on #169 at a7237ef: the boundaries, exact. Whole seconds and
// integer math, as fleet_summary does: 30 s shows as 1 min ("<1" only under
// 30 s), and the warning is outside × 2 > total, so 50/50 is not a
// majority. The inputs are what the API sends: minutes summed from short
// jobs (six 5 s jobs are 0.49999999999999994 min; three 23 s jobs against
// 69 s on the fleet is a 50.000000000000014% float share).
func TestOverviewFleetMinutesBoundaries(t *testing.T) {
	t.Parallel()
	got := runJS(t, cardHarness+`
const sumOf = (n, s) => { let m = 0; for (let i = 0; i < n; i++) m += s / 60; return m; };
const one = (minutes, fleet) => render([{ provider: "github", name: "GitHub-hosted", jobs: 1, minutes }], { fleet, outside: minutes, total: fleet + minutes });
console.log(JSON.stringify(await one(sumOf(6, 5), 30)));       // 30 s outside
console.log(JSON.stringify(await one(29 / 60, 30)));           // 29 s
console.log(JSON.stringify(await one(sumOf(3, 23), 69 / 60))); // 50/50
console.log(JSON.stringify(await one(70 / 60, 69 / 60)));      // 70 s vs 69 s
process.exit(0);`)
	lines := strings.Split(got, "\n")
	if len(lines) != 4 {
		t.Fatalf("output:\n%s", got)
	}
	for i, want := range [][]string{
		{`"line":"1 min on other runners`, `GitHub-hosted: 1 min`},
		{`"line":"<1 min on other runners`, `GitHub-hosted: <1 min`},
		{`"flag":false`, `50% of all`},
		{`"flag":true`},
	} {
		for _, w := range want {
			if !strings.Contains(lines[i], w) {
				t.Errorf("case %d: lacks %s in %s", i, w, lines[i])
			}
		}
	}
}

// Slot 2 on #169: every provider under 30 s is one merged sliver, so ten
// tiny providers don't each take the bar's 2% minimum; a provider with 30 s
// or more keeps its own segment. The table shows "<1%" for a share above 0
// that rounds to 0.
func TestOverviewFleetMinutesTinyProviders(t *testing.T) {
	t.Parallel()
	got := runJS(t, cardHarness+`
const providers = [{ provider: "github", name: "GitHub-hosted", jobs: 4, minutes: 2 }];
for (let i = 1; i <= 10; i++) providers.push({ provider: "custom:p" + i, name: "p" + i, jobs: 1, minutes: 5 / 60 });
const outside = providers.reduce((a, p) => a + p.minutes, 0);
console.log(JSON.stringify(await render(providers, { fleet: 100, outside, total: 100 + outside })));
process.exit(0);`)
	for _, want := range []string{`"segLabels":"Fleet|GitHub-hosted|10 providers, <1 min each"`, `10 providers, <1 min each`, `GitHub-hosted: 2 min`} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %s in %s", want, got)
		}
	}
	// 170 of 6170 s is 2.8%; GitHub-hosted (1.9%) and the merged sliver
	// (0.8%) are each drawn at the 2% minimum: 4%, not 11 slivers at 22%.
	if !strings.Contains(got, `"outsideWidth":4,`) {
		t.Errorf("outside width: %s", got)
	}
	if !strings.Contains(got, `p1 1 <1 <1%`) {
		t.Errorf("table row for a 5 s provider: %s", got)
	}
}

// Only the operator's own runners without an agent (#546): they are theirs,
// so no warning, no "other runners" line and no third-party wording; the row
// names the runners and links to Add machine. Beside others, each is apart.
func TestOverviewOwnRunnersWithoutAgent(t *testing.T) {
	t.Parallel()
	got := runJS(t, cardHarness+`
const own = { provider: "own-no-agent", name: "Your runners without an agent", jobs: 9, minutes: 30, runners: ["ci-a", "ci-b"], runners_more: 3 };
async function page(providers, rm) {
  const main = new Node("main");
  const ctx = { main, query: new URLSearchParams("window=24h"), reload() {} };
  const d = await ov.load(ctx);
  Object.assign(d.ov, { providers, runner_minutes: rm, attention: [] });
  ov.view(ctx, d);
  const text = n => n.textContent.replace(/\s+/g, " ").replace(/ ,/g, ",").trim();
  let flag = false, row = "", head = "", addLink = false;
  walk(card(main), n => { if (n.classList && n.classList.contains("flag")) flag = true; });
  walk(main, n => {
    if (n.attrs && n.attrs["data-scope"] === "own-no-agent") { row = text(n); walk(n, k => { if (k.attrs && k.attrs.href === "#/machines?add=1") addLink = true; }); }
    if (n.tag === "h2" && /^(Your runners|Runners without|Other runners).* · /.test(text(n))) head = text(n);
  });
  return { card: text(card(main)), flag, row, head, addLink, whole: text(main) };
}
const a = await page([own], { fleet: 10, outside: 30, own_no_agent: 30, total: 40 });
console.log(JSON.stringify({ ...a, whole: undefined, third: /Outside fleet|outside the fleet|other runners ·|Blacksmith|mostly/i.test(a.card + a.row + a.head) }));
const b = await page([own, { provider: "blacksmith", name: "Blacksmith", jobs: 1, minutes: 10 }], { fleet: 10, outside: 40, own_no_agent: 30, total: 50 });
console.log(JSON.stringify({ ...b, whole: undefined }));
const c = await page([own, { provider: "other", name: "Other", jobs: 1, minutes: 10 }], { fleet: 10, outside: 40, own_no_agent: 30, total: 50 });
const n = (s, w) => s.split(w).length - 1;
console.log(n(c.card, 'named "GitHub larger runners"'), n(c.row, 'named "GitHub larger runners"'), n(c.whole, 'named "Your runners without an agent"') - n(c.card, 'named "Your runners without an agent"'));
process.exit(0);`)
	lines := strings.Split(got, "\n")
	if len(lines) != 3 {
		t.Fatalf("output:\n%s", got)
	}
	// The Minutes tip, the row's tip, and the Other row's tip.
	if lines[2] != "1 1 1" {
		t.Errorf("tips that name the rules = %s", lines[2])
	}
	for i, want := range [][]string{
		{`All CI time ran on your own runners. 75% ran on ones without an agent.`, `30 min on your runners without an agent · 75% of all`, `"flag":false`, `"third":false`,
			`"addLink":true`, `ci-a, ci-b and 3 more`, `AgentSmith can't see a machine for`, `"head":"Your runners without an agent · `},
		{`80% of CI time ran on your own runners. 60% ran on ones without an agent.`, `10 min on other runners · 20% of all, mostly Blacksmith`, `"flag":false`,
			`"head":"Runners without an agent · `},
	} {
		for _, w := range want {
			if !strings.Contains(lines[i], w) {
				t.Errorf("case %d: lacks %s in %s", i, w, lines[i])
			}
		}
	}
}

// The mocks: ?mock=1 has all four kinds, ?mock=ownrunners only own runners
// without an agent.
func TestMockOwnRunnersWithoutAgent(t *testing.T) {
	t.Parallel()
	const script = `
globalThis.sessionStorage = { getItem: k => (k === "agentsmith.mock" ? MODE : null), setItem() {} };
globalThis.location = { search: "" };
const { handle } = await import("./js/mock.js");
await handle("POST", "/api/ui/login", { password: "x" }, MODE);
const d = await handle("GET", "/api/ui/overview?window=7d", null, MODE);
const own = d.providers.find(p => p.provider === "own-no-agent");
const jobs = await handle("GET", "/api/ui/jobs?window=7d&ran_on=own-no-agent", null, MODE);
console.log(d.providers.map(p => p.provider).join(","), own.runners.length, own.runners_more || 0, d.runner_minutes.own_no_agent > 0,
  jobs.items.length > 0 && jobs.items.every(j => j.provider === "own-no-agent" && /^staging-runner-/.test(j.runner_name)));`
	if got, want := runJS(t, `const MODE = "";`+script), "own-no-agent,github,github-larger,blacksmith,depot,other 2 0 true true"; got != want {
		t.Errorf("mock=1: got %q, want %q", got, want)
	}
	if got, want := runJS(t, `const MODE = "ownrunners";`+script), "own-no-agent 5 3 true true"; got != want {
		t.Errorf("mock=ownrunners: got %q, want %q", got, want)
	}
}

// The Overview as ?mock=ownrunners in the address bar gives it: the scenario
// comes through api.js, and nothing on the page names anyone else's runners.
func TestOverviewOwnRunnersScenario(t *testing.T) {
	t.Parallel()
	harness := strings.Replace(cardHarness, `const ov = await import`, `globalThis.sessionStorage.removeItem("agentsmith.mock");
Object.assign(location, { search: "?mock=ownrunners", hash: "#/overview?window=7d" });
const ov = await import`, 1)
	got := runJS(t, harness+`
const text = n => (n ? n.textContent.replace(/\s+/g, " ").replace(/ ([,.])/g, "$1").trim() : "");
const main = new Node("main");
const ctx = { main, query: new URLSearchParams("window=7d"), reload() {} };
const say = m => { let s = null; walk(m, n => { if (n.attrs && n.attrs["data-scope"] === "tile:Running") walk(n, k => { if (k.classList && k.classList.contains("stat-say")) s = k; }); }); return text(s); };
const d = await ov.load(ctx);
ov.view(ctx, d);
const rows = [], heads = [], legends = [], cells = [];
let minutes = "";
walk(card(main), n => { if (n.classList && n.classList.contains("stat-say")) minutes = text(n); });
walk(main, n => {
  if (n.attrs && /^provider:/.test(n.attrs["data-scope"] || "")) rows.push(n.attrs["data-scope"]);
  if (n.tag === "h2" && /^(Your runners|Runners without|Other runners)/.test(text(n))) heads.push(text(n));
  if (n.classList && n.classList.contains("legend")) legends.push(text(n));
  if (n.tag === "td") cells.push(text(n));
});
console.log(rows.join(","));
console.log(heads.join(","));
console.log(minutes.replace(/\S+% ran/, "N% ran"));
console.log(legends.some(l => l.includes("Your runners without an agent")), legends.some(l => /Other runners|GitHub-hosted|Blacksmith|Depot|yours/.test(l)));
const live = d.ov.live, running = d.ov.running.filter(j => j.status === "in_progress");
// Cancelled while it waited: it ran nowhere, and says so.
const neverStarted = j => j.conclusion === "cancelled" && !j.started_at && !j.runner_name && j.duration_s == null;
console.log(live.running_fleet + live.running_own_no_agent === live.running, [...running, ...d.ov.recent].every(j => j.ran_on || neverStarted(j)), cells.includes("not started") && !d.ov.live.waiting, cells.includes("Unknown runner"));
for (const l of [[7, 3, 4], [4, 0, 4], [1, 0, 1], [8, 3, 4], [5, 0, 4], [7, 3, 0], [3, 3, 0]]) {
  Object.assign(d.ov.live, { running: l[0], running_fleet: l[1], running_own_no_agent: l[2] });
  const m = new Node("main");
  ov.view({ ...ctx, main: m }, d);
  console.log(say(m));
}
process.exit(0);`)
	want := `provider:own-no-agent
Your runners without an agent · last 7 days
All CI time ran on your own runners. N% ran on ones without an agent.
true false
true true false false
3 on machines with an agent, 4 on your runners without one.
All on your runners without an agent.
It runs on your runner without an agent.
3 on machines with an agent, 4 on your runners without one, 1 elsewhere.
4 on your runners without an agent, 1 elsewhere.
3 on your own runners, 4 elsewhere.
All on your own runners.`
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// "not started" is only a job that never started: one that runs or ran
// without a runner name is on an unknown runner.
func TestRanOnWithoutRunnerName(t *testing.T) {
	t.Parallel()
	got := runJS(t, cardHarness+`
const ui = await import("./js/ui.js");
const at = "2026-01-02T15:04:05Z";
for (const j of [{ status: "queued" }, { status: "in_progress", started_at: at }, { status: "completed", conclusion: "success", started_at: at },
  { status: "completed", conclusion: "cancelled", started_at: at }]) console.log(ui.ranOnCell(j).textContent);
process.exit(0);`)
	if want := "not started\nUnknown runner\nUnknown runner\nnot started"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
