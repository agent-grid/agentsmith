package web

import (
	"os"
	"path/filepath"
	"testing"
)

// #603: a runner stopped on purpose says so on Machines, the machine page and
// the Overview, and is no warning. Without service_state it reads offline.
func TestStoppedOnPurposeRendered(t *testing.T) {
	t.Parallel()
	dom := filepath.Join(t.TempDir(), "dom.mjs")
	if err := os.WriteFile(dom, []byte(fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
sessionStorage.setItem("agentsmith.mock", "stopped");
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
const mk = (main, id) => ({ main, params: { id }, query: new URLSearchParams("window=1h"), setQuery() {}, reload() {} });

const machines = await import("./js/pages/machines.js");
let main = new Node("main"), ctx = mk(main);
const data = await machines.load(ctx);
const m = data.items.find(x => x.display_name === "build-1");
console.log("counts", m.runners.total, m.runners.online, m.runners.offline, m.runners.stopped);
machines.view(ctx, data);
console.log("row", all(main).filter(n => n.classList && n.classList.contains("runners-note")).map(text).filter(x => /stopped/.test(x)).join("|"));

const page = await import("./js/pages/machine.js");
main = new Node("main"); ctx = mk(main, m.id);
const md = await page.load(ctx);
page.view(ctx, md);
const pills = () => all(main).filter(n => n.classList && n.classList.contains("pill")).map(text);
console.log("page", pills().filter(x => x === "Stopped on purpose").length, pills().filter(x => x === "offline").length);

const { runnerPill } = await import("./js/status.js");
console.log("pill", [{ listener: false }, { listener: false, service_state: "enabled" }, { listener: false, service_state: "disabled" }, { listener: true, service_state: "disabled" }, { listener: false, managed: true, service_state: "disabled" }].map(r => text(runnerPill(r))).join("|"));

const overview = await import("./js/pages/overview.js");
main = new Node("main"); ctx = mk(main);
const od = await overview.load(ctx);
overview.view(ctx, od);
const page2 = text(main);
console.log("overview", od.ov.runners.stopped, od.ov.runners.offline, /1 runner stopped on purpose/.test(page2), /not listening/.test(page2));

const { statusText } = await import("./js/fleetflow.js");
console.log("repo", statusText({ runners: [{ machine_id: "a", status: "online" }, { machine_id: "a", status: "stopped" }] }));
const { reasonText } = await import("./js/routing.js");
console.log("routing", reasonText({ reason: "stopped" }, "acme/web"));
process.exit(0);`)
	want := `counts 5 4 0 1
row 4 online · 1 stopped on purpose
page 1 0
pill offline|offline|Stopped on purpose|idle|offline
overview 1 0 true false
repo 2 runners on 1 machine · 1 online · 1 stopped on purpose
routing its runners are stopped on purpose`
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
