package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The Pressure chart draws a line each for CPU, memory and disk, broken where
// a value is missing. macOS has a panel of its levels instead; an older agent
// and a Linux kernel without PSI, which gives only swap rates, have neither.
func TestPressurePanel(t *testing.T) {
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
const t = i => new Date(Date.UTC(2026, 0, 1, 0, i)).toISOString();
const page = await import("./js/pages/machine.js");
const machines = await import("./js/pages/machines.js");
const mk = (main, id) => ({ main, params: { id }, query: new URLSearchParams(""), setQuery() {}, reload() {} });
const list = await machines.load(mk(new Node("main")));
const id = list.items.find(m => m.display_name === "box-1").id;
const m = await page.load(mk(new Node("main"), id));
console.log("mock " + [m.latest.pressure.cpu_some_pct, m.series.at(-1).psi_io_pct].every(Number.isFinite));
const base = { cpu_pct: 1, cpu_max_pct: 1, mem_pct: 1, load1: 1, busy_runners: 0, samples: 6 };
const none = { psi_cpu_pct: null, psi_mem_pct: null, psi_io_pct: null, swap_in_bps: null, swap_out_bps: null, mem_level: null, thermal: null };
const show = (name, points, pressure) => {
  const main = new Node("main");
  page.view(mk(main, id), { ...m, latest: { ...m.latest, pressure }, series: points.map((p, i) => ({ ...base, t: t(i), ...none, ...p })) });
  const p = all(main).find(n => n.attrs && /^panel:Pressure/.test(n.attrs["data-scope"] || ""));
  if (!p) { console.log(name + " no panel"); return; }
  console.log(name + " " + p.attrs["data-scope"] + " " + all(p).map(cls).filter(c => /^(line|dot|area)/.test(c)).join(","));
  const now = all(p).find(n => n.attrs && n.attrs["data-scope"] === "pressure-now");
  if (now) console.log(all(now).filter(n => /^d[td]$/i.test(n.tag || n.tagName || "")).map(text).join("|"));
  all(p).find(n => cls(n) === "chart-data").hidden = true;
  all(p).find(n => n.attrs && /:toggle$/.test(n.attrs["data-key"] || "")).listeners.click[0]();
  const cells = tag => all(p).filter(n => new RegExp("^" + tag + "$", "i").test(n.tag || n.tagName || "")).map(text);
  const heads = cells("th"), row = cells("td").slice(0, heads.length);
  console.log(heads.join("|") + " : " + row.slice(1).join("|"));
};
const linux = (c, mem, io) => ({ psi_cpu_pct: c, psi_mem_pct: mem, psi_io_pct: io, swap_in_bps: 0, swap_out_bps: 2048 });
show("linux", [linux(1, 0, 3), linux(2, 0.4, 4), linux(3, null, 5), linux(4, 0.5, 6)]);
show("updated", [{}, {}, linux(1, 2, 3), linux(1, 2, 3)]);
show("mac", [{ swap_in_bps: 4096, swap_out_bps: 0, mem_level: 2, thermal: 0 }], { swap_in_bps: 0, swap_out_bps: 1024, mem_level: 4, thermal: 1 });
show("old", [{}, {}]);
show("no psi", [{ swap_in_bps: 4096, swap_out_bps: 0 }], { swap_in_bps: 4096, swap_out_bps: 0 });
process.exit(0);`)
	want := strings.Join([]string{
		"mock true",
		"linux panel:Pressure % line,line-mem,line-mem lone,line-io",
		"Time|CPU|Memory|Disk|Swap in|Swap out : 1.0%|0.0%|3.0%|0 B/s|2.0 KiB/s",
		"updated panel:Pressure % line,line-mem,line-io",
		"Time|CPU|Memory|Disk|Swap in|Swap out : – not available|– not available|– not available|– not available|– not available",
		"mac panel:Pressure ",
		"Memory pressure|critical|Thermal pressure|moderate|Swap in|0 B/s|Swap out|1.0 KiB/s",
		"Time|Swap in|Swap out|Memory pressure|Thermal pressure : 4.0 KiB/s|0 B/s|high|none",
		"old no panel",
		"no psi no panel",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
