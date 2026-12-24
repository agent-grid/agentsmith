package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A Windows machine is watch-only until managed runners exist there (SPEC.md
// §3.6, #350): the Machines row, the machine page and "Run this repo on my
// fleet" say so in fixed words and never show a command, even when one is
// sent.
func TestWindowsWatchOnlyWords(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dom := filepath.Join(dir, "dom.mjs")
	if err := os.WriteFile(dom, []byte(`globalThis.GH_STATE = "connected";`+"\n"+fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
const c = await import("./js/consent.js");
const f = await import("./js/fleetflow.js");
const win = { state: "unsupported", allow: [], repo: "acme/web", allow_command: "sudo agentsmith agent provision allow acme/web --labels size-s", deny_commands: ["sudo agentsmith agent provision deny acme/web"] };
const boxes = n => (function all(x) { return [x, ...(x.kids || []).flatMap(all)]; })(n).filter(x => x.tag === "pre");
const lines = c.consentLines({ repo: "acme/web", consent: [{ machine_id: "m1", machine: "win-1", reason: "windows_unsupported", role: "size-s", command: "sudo agentsmith agent provision allow acme/web --labels size-s" }] });
console.log([c.ordersShort(win), c.ordersWords(win), c.ordersSentence(win), c.ordersHelp(win).length, c.ordersHelp(win, { id: "x", lead: false }).length,
  f.reasonText({ reason: "windows_unsupported", fix: "sudo agentsmith agent provision allow acme/web" }), f.reasonText({ reason: "os" }),
  lines.length, lines.map(n => n.textContent).join(" | "), lines.flatMap(boxes).length].join("\n"));
process.exit(0);`)
	want := strings.Join([]string{
		"Watch only: AgentSmith can't create runners on Windows yet",
		"Watch only: AgentSmith can't create runners on Windows yet",
		"Watch only: AgentSmith can't create runners on Windows yet. It shows the runners already on this machine.",
		"0", "0",
		"Runners on Windows aren't available yet", "This OS is not supported",
		"1", "win-1 can't host size-s runners for acme/web: runners on Windows aren't available yet.", "0",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// ?mock=windows: win-1's Machines row and machine page carry the sentence,
// no sudo and no command box; box-1 beside it keeps its command.
func TestWindowsMachineRowAndPage(t *testing.T) {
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
const all = n => [n, ...(n.kids || []).flatMap(all)];
const scoped = (root, s) => all(root).find(n => n.attrs && n.attrs["data-scope"] === s) || null;
const text = n => n.textContent.replace(/\s+/g, " ").trim();
const shape = n => JSON.stringify({ text: text(n), boxes: all(n).filter(x => x.tag === "pre").length, command: /sudo|provision (allow|deny)/.test(n.textContent) });

const list = await api.machines();
const win = list.items.find(m => m.host.os === "windows");
const box = list.items.find(m => m.display_name === "box-1");
console.log("api", JSON.stringify(win.runner_orders), box.runner_orders.state, /^sudo agentsmith agent provision allow /.test(box.runner_orders.allow_command));

const page = await import("./js/pages/machine.js");
async function render(id) {
  const main = new Node("main");
  const ctx = { main, params: { id }, query: new URLSearchParams("window=1h"), setQuery() {}, reload() {} };
  page.view(ctx, await page.load(ctx));
  return scoped(main, "runner-orders");
}
console.log("page", shape(await render(win.id)));
console.log("unix page", all(await render(box.id)).filter(x => x.tag === "pre").length > 0);

const machines = await import("./js/pages/machines.js");
const main = new Node("main");
const ctx = { main, params: {}, query: new URLSearchParams(""), setQuery() {}, reload() {} };
machines.view(ctx, await machines.load(ctx));
console.log("row", shape(scoped(main, "runner-orders:" + win.id)));
console.log("unix row", /sudo agentsmith agent provision allow /.test(scoped(main, "runner-orders:" + box.id).textContent));
process.exit(0);`)
	want := strings.Join([]string{
		`api {"state":"unsupported","allow":[],"allow_command":""} off true`,
		`page {"text":"Watch only: AgentSmith can't create runners on Windows yet. It shows the runners already on this machine.","boxes":0,"command":false}`,
		`unix page true`,
		`row {"text":"Watch only Watch only: AgentSmith can't create runners on Windows yet","boxes":0,"command":false}`,
		`unix row true`,
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// "Run this repo on my fleet" (?mock=fleet0 and ?mock=fleet): win-1 is
// listed, can't be ticked, reads "Runners on Windows aren't available yet"
// with no fix line, and step 0 never asks for the allow command on it.
func TestWindowsFleetListLine(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dom := filepath.Join(dir, "dom.mjs")
	if err := os.WriteFile(dom, []byte(`globalThis.GH_STATE = "connected";`+"\n"+fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	for scenario, step0 := range map[string]string{"fleet0": "Still needed on: mini-1, mini-2, box-1", "fleet": "no step 0"} {
		got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
sessionStorage.setItem("agentsmith.mock", "`+scenario+`");
sessionStorage.setItem("agentsmith.mock.authed", "1");
globalThis.addEventListener = () => {}; globalThis.removeEventListener = () => {};
Node.prototype.replaceChildren = function (...xs) { for (const k of this.kids) k.parent = null; this.kids = []; this.append(...xs.filter(x => x !== null && x !== undefined)); };
Node.prototype.showModal = function () { this.open = true; };
Node.prototype.close = function () { this.open = false; for (const l of this.listeners.close || []) l(); };
const f = await import("./js/fleetflow.js");
const d = f.openRunOnFleet({ paused: false, reload() {} }, "acme/web");
const text = n => n.textContent.replace(/\s+/g, " ").trim();
const all = n => [n, ...(n.kids || []).flatMap(all)];
const machines = () => all(d).filter(n => n.tag === "li" && n.classList.contains("fleet-machine"));
await new Promise(r => setTimeout(r, 800)); // the first render; the next poll is 3 s away
for (let i = 0; i < 400 && !machines().length; i++) await new Promise(r => setTimeout(r, 25));
const rows = machines();
const win = rows.find(n => text(n).includes("win-1"));
console.log([rows.length, text(win), win.classList.contains("ineligible"), all(win).filter(n => n.tag === "input").map(i => i.attrs.type + ":" + i.disabled).join(","),
  all(win).filter(n => n.tag === "pre").length, /sudo|provision allow/.test(text(win)), (text(d).match(/Still needed on: [^.]*/) || ["no step 0"])[0]].join("\n"));
d.close();
process.exit(0);`)
		want := strings.Join([]string{"5", "win-1 Windows amd64 Runners on Windows aren't available yet", "true", "checkbox:true", "0", "false", step0}, "\n")
		if got != want {
			t.Errorf("?mock=%s: got\n%s\nwant\n%s", scenario, got, want)
		}
	}
}
