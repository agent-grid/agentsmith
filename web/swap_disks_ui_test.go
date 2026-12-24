package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #510, as rendered on Machines and the machine page: a Linux machine with
// swap configured and none in use says so (it used to show nothing), one
// without swap says "no swap". An older agent's row and page show no disks,
// and swap only from 1 GiB in use.
func TestSwapAndDisksRendered(t *testing.T) {
	t.Parallel()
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
// An offline machine's Disks panel is the stale .panel that machines.css mutes.
{
  const main = new Node("main"), ctx = mk(main, seed.items.find(m => m.display_name === "mini-1").id);
  const m = await page.load(ctx);
  m.status = "offline";
  page.view(ctx, m);
  const p = all(main).find(n => n.attrs && n.attrs["data-scope"] === "panel:Disks");
  console.log("offline | " + ["panel", "stale"].map(c => p.classList.contains(c)).join(","));
}
async function show(name, swapTotal, disks, used = 0) {
  const set = m => {
    m.host = { ...m.host, swap_total: swapTotal };
    m.latest = { ...m.latest, swap_used: used, disk_total: 100 * G, disk_used: 40 * G, disks };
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
await show("older, swapping", undefined, undefined, 2 * G);
process.exit(0);`)
	want := strings.Join([]string{
		"offline | true,true",
		"unused | swap 0 B / 6.0 GiB,/mnt 92% | swap 0 B / 6.0 GiB | disk:/,disk:/mnt",
		"none | no swap | no swap | disk:/",
		"older | - | - | -",
		"older, swapping | swap 2.0 GiB | swap 2.0 GiB | -",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

func TestOfflineDisksMuted(t *testing.T) {
	t.Parallel()
	css, err := os.ReadFile("static/css/machines.css")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(css), ".panel.stale :is(.disk-mount, .disk-pct) { color: var(--as-text-muted); }") {
		t.Fatal("an offline machine's disks are not muted")
	}
}

// Review of #519: on the Overview, a dismissed disk row stays dismissed while
// the same disk is the fullest at the same severity, and shows again when
// another disk is or the severity rises. An older agent names no disk.
func TestDismissedDiskRowReturnsForAnotherDisk(t *testing.T) {
	t.Parallel()
	got := runJS(t, cardHarness+`
const local = new Map();
globalThis.localStorage = { getItem: k => local.get(k) ?? null, setItem: (k, v) => local.set(k, String(v)), removeItem: k => local.delete(k) };
const all = n => [n, ...(n.kids || []).flatMap(all)];
async function show(name, pct, mount, severity = "warning") {
  const main = new Node("main");
  const ctx = { main, query: new URLSearchParams("window=24h"), reload() {}, repaint() {} };
  const d = await ov.load(ctx);
  d.ov.machine_alerts = [{ kind: "disk_full", severity, machine_id: "m_test", machine: "build-1", disk_pct: pct, hint: "", ...(mount ? { disk_mount: mount } : {}) }];
  ov.view(ctx, d);
  const button = all(main).find(n => n.attrs && n.attrs["data-key"] === "warnings:dismiss:disk_full:m_test");
  console.log(name + ": " + (button ? "shown" : "dismissed"));
  return () => button.listeners.click[0]();
}
(await show("/ at 91", 91, "/"))();
await show("/ at 93", 93, "/");
(await show("/mnt at 93", 93, "/mnt"))();
await show("/mnt at 94", 94, "/mnt");
(await show("/mnt critical", 96, "/mnt", "critical"))();
(await show("unnamed", 91, ""))();
await show("unnamed again", 92, "");
process.exit(0);`)
	want := strings.Join([]string{
		"/ at 91: shown", "/ at 93: dismissed", "/mnt at 93: shown", "/mnt at 94: dismissed",
		"/mnt critical: shown", "unnamed: shown", "unnamed again: dismissed",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
