package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The CPU chart draws each bucket's max above the average: a shaded gap and a
// max line under the average line, a legend, the window's average and max in
// the header and a Max column in View data. Other charts are unchanged.
func TestCPUChartDrawsMax(t *testing.T) {
	t.Parallel()
	dom := filepath.Join(t.TempDir(), "dom.mjs")
	if err := os.WriteFile(dom, []byte(fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
sessionStorage.setItem("agentsmith.mock.authed", "1");
sessionStorage.setItem("agentsmith.mock", "1");
Node.prototype.replaceChildren = function (...xs) { this.kids = []; this.append(...xs.filter(x => x !== null && x !== undefined)); };
globalThis.HTMLTableCellElement = class extends Node {};
globalThis.HTMLElement = Node;
globalThis.matchMedia = () => ({ matches: false, addEventListener() {}, removeEventListener() {} });
globalThis.ResizeObserver = class { observe() {} disconnect() {} };
globalThis.history = { state: null, replaceState() {}, pushState() {} };
globalThis.localStorage = { getItem: () => null, setItem() {}, removeItem() {} };
globalThis.addEventListener = () => {}; globalThis.removeEventListener = () => {};
const all = n => [n, ...(n.kids || []).flatMap(all)];
const text = n => n.textContent.replace(/\s+/g, " ").trim();
const cls = n => (n.attrs && n.attrs.class) || "";
const ch = await import("./js/charts.js");
const t = i => new Date(Date.UTC(2026, 0, 1, 0, i)).toISOString();
const pts = [{ t: t(0), v: 20, max: 90 }, { t: t(1), v: 40, max: 100 }];
const marks = opts => all(ch.lineChart(new Node("div"), pts, { max: 100, ...opts })).map(cls).filter(c => /^(area|line|peak-)/.test(c)).join(",");
console.log("plain " + marks({}));
console.log("peak " + marks({ peak: true }));
const draw = pts => { const svg = ch.lineChart(new Node("div"), pts, { max: 100, peak: true }); return all(svg).filter(n => /^(line|dot|peak-)/.test(cls(n))); };
const at = (i, v, max) => ({ t: t(i), v, max });
// Minutes 3 to 8 are missing, then one lone point after another gap.
const gap = draw([at(0, 1, 50), at(1, 2, 60), at(2, 3, 70), at(9, 4, 80), at(10, 5, 90), at(20, 6, 100)]);
console.log("gap " + gap.map(cls).join(","));
console.log("gap points " + gap.filter(n => cls(n) === "peak-line").map(n => (n.attrs.d.match(/[ML]/g) || []).join("")).join("|"));
console.log("null " + draw([at(0, 1, 50), at(1, null, null), at(2, 3, 70)]).map(cls).join(","));
console.log("single " + draw([at(0, 20, 90)]).map(cls).join(","));
console.log("empty " + draw([]).length);
const page = await import("./js/pages/machine.js");
const machines = await import("./js/pages/machines.js");
const mk = (main, id) => ({ main, params: { id }, query: new URLSearchParams(""), setQuery() {}, reload() {} });
const list = await machines.load(mk(new Node("main")));
const main = new Node("main"), ctx = mk(main, list.items.find(m => m.display_name === "box-1").id);
const m = await page.load(ctx);
m.series = [{ t: t(0), cpu_pct: 20, cpu_max_pct: 90, mem_pct: 1, load1: 1, busy_runners: 0 },
  { t: t(5), cpu_pct: 40, cpu_max_pct: 100, mem_pct: 1, load1: 1, busy_runners: 0 }];
page.view(ctx, m);
const panel = s => all(main).find(n => n.attrs && n.attrs["data-scope"] === "panel:" + s);
const cpu = panel("CPU %"), mem = panel("Memory %");
const find = (p, c) => all(p).filter(n => n.classList && n.classList.contains(c));
console.log("header " + text(find(cpu, "chart-latest")[0]));
console.log("legend " + find(cpu, "legend")[0].kids.map(text).join(",") + " | " + find(mem, "legend").length);
console.log("info " + text(find(cpu, "infotip-pop")[0]));
for (const p of [cpu, mem]) {
  find(p, "chart-data")[0].hidden = true; // the fake DOM does not reflect the attribute
  all(p).find(n => n.attrs && /:toggle$/.test(n.attrs["data-key"] || "")).listeners.click[0]();
  console.log(all(p).filter(n => n.tag === "th" || n.tagName === "TH").map(text).join(","));
}
const show = series => {
  const main = new Node("main");
  page.view(mk(main, m.id), { ...m, series });
  const p = all(main).find(n => n.attrs && n.attrs["data-scope"] === "panel:CPU %");
  return p ? text(find(p, "chart-latest")[0]) + " | " + text(find(p, "infotip-pop").at(-1)) : "no chart";
};
const pt = (i, cpu, max, sat, samples) => ({ t: t(i), cpu_pct: cpu, cpu_max_pct: max, cpu_saturated_pct: sat, samples, mem_pct: 1, load1: 1, busy_runners: 0 });
// Two samples at 90% weigh a third of the six at 10%, not half.
console.log("weighted " + show([pt(0, 10, 50, 0, 6), pt(1, 90, 100, 40, 2)]));
console.log("mixed " + show([pt(0, 10, 50, null, 6), pt(1, 90, 100, 40, 2)]));
console.log("one " + show([pt(0, 10, 50, 0, 1)]));
console.log("none " + show([]));
// The cores of the last report, and none from an older agent.
const cores = cpu => {
  const main = new Node("main");
  page.view(mk(main, m.id), { ...m, latest: { ...m.latest, cpu } });
  const p = all(main).find(n => n.attrs && n.attrs["data-scope"] === "panel:Cores");
  if (!p) return "no panel";
  return all(p).find(n => cls(n) === "core-strip").attrs["aria-label"] + " " + text(all(p).find(n => n.attrs && n.attrs["data-scope"] === "cpu-states"));
};
console.log("cores " + cores({ seconds: 10, user_pct: 40, system_pct: 8, cores_avg: [5, 91], cores_max: [20, 100] }).replace(/ ?Bar:.*/, ""));
console.log("old " + cores(undefined));
process.exit(0);`)
	want := strings.Join([]string{
		"plain area,line",
		"peak peak-band,peak-line,line",
		"gap peak-band,peak-line,line,peak-band,peak-line,line,peak-dot,dot",
		"gap points MLL|ML",
		"null peak-dot,dot,peak-dot,dot",
		"single peak-dot,dot",
		"empty 0",
		"header avg 30% · max 100%",
		"legend average,max | 0",
		"info Max of 10 s averages: shorter spikes are smoothed.",
		"Time,CPU %,Max",
		"Time,Memory %",
		"weighted avg 30% · max 100% · saturated 10% Share of seconds the CPU was at least 95% busy. | Max: the busiest second.",
		"mixed avg 30% · max 100% · saturated 40% Share of seconds the CPU was at least 95% busy. | Max: the busiest second; a 10 s average before the agent was updated.",
		"one avg 10% · max 50% · saturated 0% Share of seconds the CPU was at least 95% busy. | Max: the busiest second.",
		"none no chart",
		"cores 2 cores. Busiest: core 1, average 91%, max 100%. user 40% · system 8%",
		"old no panel",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
