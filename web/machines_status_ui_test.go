package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The Machines quick filter: All, Online (busy included) and Offline with
// counts, kept in ?status=; an offline machine marked as stopped reads
// "stopped"; watch only is a badge.
func TestMachinesStatusFilter(t *testing.T) {
	t.Parallel()
	dom := filepath.Join(t.TempDir(), "dom.mjs")
	if err := os.WriteFile(dom, []byte(fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
sessionStorage.setItem("agentsmith.mock.authed", "1");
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
const page = await import("./js/pages/machines.js");
const picked = [];
const mk = query => ({ main: new Node("main"), params: {}, query: new URLSearchParams(query), setQuery() {}, reload() {}, setFilter: next => picked.push(next.status) });
const data = await page.load(mk(""));
const base = data.items[0];
const m = (name, status, total, stopped, extra) => ({ ...base, id: name, display_name: name, status, runners: { ...base.runners, total, stopped }, ...extra });
data.items = [
  m("build-1", "online", 2, 0, { runner_orders: { state: "off", allow: [] } }),
  m("build-2", "busy", 2, 1),
  m("build-3", "offline", 2, 0),
  m("build-4", "offline", 2, 2, { stopped: { at: "2026-01-01T00:00:00Z", by: "runners" } }),
  m("build-5", "offline", 0, 0),
];
function show(query) {
  const ctx = mk(query);
  page.view(ctx, data);
  const nodes = all(ctx.main);
  const buttons = nodes.filter(n => n.attrs && (n.attrs["data-key"] || "").startsWith("machines:status:"));
  const names = nodes.filter(n => n.tag === "a" && /^#\/machines\//.test(n.attrs.href || "")).map(text);
  console.log([query || "-", buttons.map(b => text(b) + (b.attrs["aria-pressed"] === "true" ? "*" : "")).join(", "), names.join(",")].join(" | "));
  return { nodes, buttons };
}
const { nodes, buttons } = show("");
show("status=online");
show("status=offline");
show("status=bogus");
for (const b of buttons) b.listeners.click[0]();
console.log("picks " + picked.join(","));
console.log("pills " + nodes.filter(n => n.classList.contains("pill")).map(text).filter(t => /offline|stopped/.test(t)).join(","));
const orders = nodes.find(n => n.attrs && n.attrs["data-scope"] === "runner-orders:build-1");
console.log("badge " + text(all(orders).find(n => n.classList.contains("chip"))) + " | " + orders.attrs.title);
// A project filter dims a machine: All still lists and counts it.
data.sel = { ...data.sel, repos: ["acme/web"] };
data.items[0].serves_filter = false;
show("");
show("status=online");
delete data.items[0].serves_filter;
data.sel = { ...data.sel, repos: [] };
// Every offline machine dimmed: they exist, but none matches.
data.sel = { ...data.sel, repos: ["acme/web"] };
for (const x of data.items) if (x.status === "offline") x.serves_filter = false;
console.log(/No offline machines match these filters\./.test(text(show("status=offline").nodes[0])));
data.sel = { ...data.sel, repos: [] };
data.items = data.items.filter(x => x.status !== "offline");
const none = show("status=offline").nodes;
console.log(/No offline machines\./.test(text(none[0])));
process.exit(0);`)
	want := strings.Join([]string{
		"- | All 5*, Online 2, Offline 3 | build-1,build-2,build-3,build-4,build-5",
		"status=online | All 5, Online 2*, Offline 3 | build-1,build-2",
		"status=offline | All 5, Online 2, Offline 3* | build-3,build-4,build-5",
		"status=bogus | All 5*, Online 2, Offline 3 | build-1,build-2,build-3,build-4,build-5",
		"picks ,online,offline",
		"pills offline,stopped,offline",
		"badge Watch only | Watch only: this machine doesn't accept new runners from the dashboard",
		"- | All 5*, Online 1, Offline 3 | build-1,build-2,build-3,build-4,build-5",
		"status=online | All 5, Online 1*, Offline 3 | build-2",
		"status=offline | All 5, Online 2, Offline 0* | ",
		"true",
		"status=offline | All 2, Online 2, Offline 0* | ",
		"true",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
