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
process.exit(0);`)
	want := strings.Join([]string{
		"plain area,line",
		"peak peak-band,peak-line,line",
		"header avg 30% · max 100%",
		"legend average,max | 0",
		"info Max of 10 s averages: shorter spikes are smoothed.",
		"Time,CPU %,Max",
		"Time,Memory %",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
