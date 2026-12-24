package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Load averages are null on Windows (SPEC.md §3.3): the UI says "No load on
// Windows", never 0. load.js words it; the machine page's CPU tile and load
// panel and the Machines list's CPU hover use it; ?mock=windows serves a
// Windows machine with null loads beside Unix machines with numbers.
func TestLoadWords(t *testing.T) {
	t.Parallel()
	got := runJS(t, `const l = await import("./js/load.js");
const win = { os: "windows" }, lin = { os: "linux" };
console.log([
  l.loadLine({ load1: null, load5: null, load15: null }, win),
  l.loadLine({ load1: null, load5: null, load15: null }, lin),
  l.loadLine({ load1: 1.24, load5: 0.96, load15: 0.5 }, lin),
  l.loadLine({ load1: 0, load5: 0, load15: 0 }, lin),
  l.hasLoad(null), l.hasLoad({ load1: null }), l.hasLoad({ load5: 0 }),
].join("|"));
process.exit(0);`)
	want := "No load on Windows|No load average|load 1.2 1.0 0.5|load 0.0 0.0 0.0|false|false|true"
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestWindowsMachineNoLoad(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dom := filepath.Join(dir, "dom.mjs")
	if err := os.WriteFile(dom, []byte(fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
sessionStorage.setItem("agentsmith.mock", "windows");
sessionStorage.setItem("agentsmith.mock.authed", "1");
Node.prototype.replaceChildren = function (...xs) { this.kids = []; this.append(...xs.filter(x => x !== null && x !== undefined)); };
globalThis.HTMLTableCellElement = class extends Node {};
globalThis.HTMLElement = Node;
globalThis.matchMedia = () => ({ matches: false, addEventListener() {}, removeEventListener() {} });
globalThis.ResizeObserver = class { observe() {} disconnect() {} };
globalThis.history = { state: null, replaceState() {}, pushState() {} };
globalThis.localStorage = { getItem: () => null, setItem() {}, removeItem() {} };
globalThis.addEventListener = () => {}; globalThis.removeEventListener = () => {};
const { api } = await import("./js/api.js");
const walk = (n, f) => { f(n); for (const k of n.kids || []) walk(k, f); };
const scoped = (root, s) => { let f = null; walk(root, n => { if (!f && n.attrs && n.attrs["data-scope"] === s) f = n; }); return f; };
const text = n => n ? n.textContent.replace(/\s+/g, " ").trim() : null;

// The mock: the Windows machine's latest sample and series carry null.
const list = await api.machines();
const win = list.items.find(m => m.host.os === "windows");
const box = list.items.find(m => m.display_name === "box-1");
console.log("mock", win.display_name, win.latest.load1, win.latest.load5, win.latest.load15, typeof box.latest.load5);

// The machine page: the CPU tile says so, and the load chart is one line.
const page = await import("./js/pages/machine.js");
async function render(id) {
  const main = new Node("main");
  const ctx = { main, params: { id }, query: new URLSearchParams("window=1h"), setQuery() {}, reload() {} };
  const m = await page.load(ctx);
  page.view(ctx, m);
  let loadChart = false;
  walk(main, n => { if (n.attrs && /^panel:Load \(1 min\)/.test(n.attrs["data-scope"] || "")) loadChart = true; });
  return { cpu: text(scoped(main, "cpu-load")), noLoad: text(scoped(main, "no-load")), loadChart, zero: /load 0\.0 0\.0 0\.0/.test(main.textContent), series: m.series.filter(p => p.load1 !== null).length };
}
const w = await render(win.id);
console.log("win", JSON.stringify(w));
const b = await render(box.id);
console.log("box", JSON.stringify({ cpu: /^load [0-9.]+ [0-9.]+ [0-9.]+ · 8 cores$/.test(b.cpu), noLoad: b.noLoad, loadChart: b.loadChart }));
process.exit(0);`)
	lines := strings.Split(got, "\n")
	if len(lines) != 3 {
		t.Fatalf("output:\n%s", got)
	}
	if lines[0] != "mock win-1 null null null number" {
		t.Errorf("mock: %s", lines[0])
	}
	for _, want := range []string{`"cpu":"No load on Windows · 16 cores"`, `"noLoad":"No load on Windows. Windows has no load average`, `"loadChart":false`, `"zero":false`, `"series":0`} {
		if !strings.Contains(lines[1], want) {
			t.Errorf("windows page lacks %s: %s", want, lines[1])
		}
	}
	if lines[2] != `box {"cpu":true,"noLoad":null,"loadChart":true}` {
		t.Errorf("linux page: %s", lines[2])
	}
}
