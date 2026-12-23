package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #510, as rendered on Machines and the machine page: a Linux machine with
// swap configured and none in use says so (it used to show nothing), one
// without swap says "no swap", and an older agent's row and page show
// neither swap nor disks.
func TestSwapAndDisksRendered(t *testing.T) {
	dir := t.TempDir()
	dom := filepath.Join(dir, "dom.mjs")
	if err := os.WriteFile(dom, []byte(fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
sessionStorage.setItem("agentsmith.mock.authed", "1");
sessionStorage.setItem("agentsmith.mock", "windows");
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
const machines = await import("./js/pages/machines.js");
const page = await import("./js/pages/machine.js");
const G = 1024 ** 3;
const mk = (main, id) => ({ main, params: { id }, query: new URLSearchParams(""), setQuery() {}, reload() {} });
const seed = await machines.load(mk(new Node("main")));
const id = seed.items.find(m => m.display_name === "box-1").id;
async function show(name, swapTotal, disks) {
  const set = m => {
    m.host = { ...m.host, swap_total: swapTotal };
    m.latest = { ...m.latest, swap_used: 0, disk_total: 100 * G, disk_used: 40 * G, disks };
    return m;
  };
  const main = new Node("main"), ctx = mk(main, id);
  const data = await machines.load(ctx);
  data.items = [set(data.items.find(m => m.id === id))];
  machines.view(ctx, data);
  const subs = all(main).filter(n => n.classList && n.classList.contains("trend-sub")).map(text);
  const main2 = new Node("main"), ctx2 = mk(main2, id);
  page.view(ctx2, set(await page.load(ctx2)));
  const scope = s => all(main2).filter(n => n.attrs && (n.attrs["data-scope"] || "").startsWith(s));
  const swap = (text(scope("tile:Memory")[0]).match(/swap [^·]*iB$|no swap/) || ["-"])[0];
  console.log([name, subs.join(",") || "-", swap, scope("disk:").map(n => n.attrs["data-scope"]).join(",") || "-"].join(" | "));
}
await show("unused", 6 * G, [{ mount: "/", total: 100 * G, used: 40 * G }, { mount: "/mnt", total: 200 * G, used: 184 * G }]);
await show("none", 0, [{ mount: "/", total: 100 * G, used: 40 * G }]);
await show("older", undefined, undefined);
process.exit(0);`)
	want := strings.Join([]string{
		"unused | swap 0 B / 6.0 GiB,/mnt 92% | swap 0 B / 6.0 GiB | disk:/,disk:/mnt",
		"none | no swap | no swap | disk:/",
		"older | - | - | -",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
