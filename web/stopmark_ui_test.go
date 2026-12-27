package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A machine marked as stopped on purpose reads "stopped" with who and when,
// is no Overview warning, and can be marked and cleared from Manage.
func TestMachineStopMarkUI(t *testing.T) {
	t.Parallel()
	dom := filepath.Join(t.TempDir(), "dom.mjs")
	if err := os.WriteFile(dom, []byte(fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
sessionStorage.setItem("agentsmith.mock.authed", "1");
sessionStorage.setItem("agentsmith.mock", "offline");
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
const { api } = await import("./js/api.js");
const machines = await import("./js/pages/machines.js");
const page = await import("./js/pages/machine.js");
const overview = await import("./js/pages/overview.js");
const mk = id => ({ main: new Node("main"), params: { id }, query: new URLSearchParams("window=24h"), setQuery() {}, setFilter() {}, reload() {}, repaint() {} });
const off = (await api.machines()).items.find(m => m.status === "offline" && !m.drain && !(m.agent && m.agent.rejected));
async function show(when) {
  const list = mk();
  machines.view(list, await machines.load(list));
  const row = all(list.main).find(n => n.tag === "tr" && text(n).includes(off.display_name));
  const pill = all(row).find(n => n.classList.contains("pill"));
  const one = mk(off.id);
  page.view(one, await page.load(one));
  const menu = all(one.main).filter(n => n.attrs.role === "menuitem").map(text).filter(t => /stopped/i.test(t));
  const ov = mk();
  overview.view(ov, await overview.load(ov));
  const warned = all(ov.main).some(n => (n.attrs["data-key"] || "") === "warnings:dismiss:machine:" + off.id);
  console.log([when, text(pill), /marked by a user/.test(pill.attrs.title), menu.join(","), warned].join(" | "));
}
await show("offline");
await api.markStopped(off.id);
await show("marked");
await api.clearStopped(off.id);
await show("cleared");
process.exit(0);`)
	want := strings.Join([]string{
		"offline | offline | false | Mark as stopped | true",
		"marked | stopped | true | Clear stopped mark | false",
		"cleared | offline | false | Mark as stopped | true",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The card uses the server's counts. Each button names just its machines,
// even when a drain and a stop overlap or the runner filter changes.
func TestOfflineListSkipsStopped(t *testing.T) {
	t.Parallel()
	got := runJS(t, cardHarness+liveCards+`
const ctx = { query: new URLSearchParams("window=24h"), reload() {}, repaint() {} };
const d = await ov.load(ctx);
const machine = (id, by, state) => ({ id, display_name: id, status: "offline", runners: {},
  stopped: by && { by, at: "2026-01-02T03:04:00Z" }, drain: state && { state } });
const spare = machine("build-2", "scaler", "overridden");
d.machines = [machine("build-1"), spare, machine("build-3", "user", "drained"), machine("build-4", "runners"),
  { ...machine("build-5"), status: "online" }];
function draw(counts) {
  d.ov.machines = counts;
  ctx.main = new Node("main");
  ov.view(ctx, d);
  console.log(show(read(ctx.main, "Machines online")));
}
draw({ total: 5, online: 1, offline: 1, draining: 1, stopped: 2 });
let tile;
walk(ctx.main, n => { if (n.attrs["data-scope"] === "tile:Machines online") tile = n; });
walk(tile, n => {
  if (has(n, "infotip-btn") && has(n, "text") && n.kids.some(k => k.tag === "svg")) console.log("warn:", text(n));
  if (n.attrs["data-tip-key"] === "machines:stopped") walk(n, x => { if (x.tag === "li") console.log(text(x)); });
});
d.ov.runner_scope = { scoped: true, labels: ["linux"] };
d.labelSel.byMachine = { "build-2": { total: 1 } };
draw({ total: 1, online: 0, offline: 0, stopped: 1 });
delete spare.stopped;
draw({ total: 1, online: 0, offline: 0, stopped: 1 }); // reads disagree
draw({ total: 1, online: 0, offline: 1 }); // cleared, still down
spare.status = "online";
draw({ total: 1, online: 1, offline: 0 });
d.machines = null;
draw({ total: 3, online: 1, offline: 1, stopped: 1 });
process.exit(0);`)
	want := `1 of 5 | (1 offline: build-1 #/machines/build-1) | (1 draining: build-3 #/machines/build-3) | (2 stopped on purpose: build-2 #/machines/build-2, build-4 #/machines/build-4)
warn: 1 offline
build-2 Marked by the scaler, 1 Jan, 19:04 PT
build-4 Marked because every runner is stopped or held, 1 Jan, 19:04 PT
0 of 1 | (1 stopped on purpose: build-2 #/machines/build-2)
0 of 1 | (1 stopped on purpose: All machines #/machines)
0 of 1 | (1 offline: build-2 #/machines/build-2)
1 of 1 [ok]
1 of 3 | (1 offline: All machines #/machines) | (1 stopped on purpose: All machines #/machines)`
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
