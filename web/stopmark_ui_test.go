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

// The Overview's "1 offline" names the offline machine when another one is
// marked as stopped, which the count leaves out.
func TestOfflineListSkipsStopped(t *testing.T) {
	if got := runJS(t, fakeDOM+`
const { liveTiles } = await import('./js/livecards.js');
const machine = (name, extra) => ({ id: 'm_' + name, display_name: name, status: 'offline', ...extra });
const d = { machines: { total: 2, online: 0, offline: 1, draining: 0, stopped: 1 }, runners: { total: 0, online: 0, busy: 0, offline: 0 }, waiting: { total: 0, groups: [] } };
const tiles = liveTiles(d, { at: new Date().toISOString(), waiting: 0, running: 0 }, { machines: [machine('build-1'), machine('build-2', { stopped: { by: 'runners', at: new Date().toISOString() } })], inScope: () => true });
const links = [];
const walk = n => { if (n.tag === 'a') links.push(n.attrs.href); (n.kids || []).forEach(walk); };
tiles.forEach(walk);
console.log(links.filter(h => h && h.startsWith('#/machines/')).join(' '));
process.exit(0);`); got != "#/machines/m_build-1" {
		t.Fatal(got)
	}
}
