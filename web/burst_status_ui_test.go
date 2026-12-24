package web

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/burst"
)

// burstStates is what the tests make their BurstStatus from.
const burstStates = `
const pool = { org: "acme", group: "ci", labels: ["linux", "big"] }, at = "2026-01-02T22:00:00Z";
const vm = (state, i = 1) => ({ ...pool, name: "asb-" + i, state, repo: "acme/web", state_since: at, created_at: at, expires_at: "2026-01-03T01:00:00Z" });
const list = (vms, x = "2026-01-02T22:00:00Z") => ({ at: x, vms }), old = "2026-01-02T21:59:00Z";
const status = x => ({ as_of: "2026-01-02T22:30:00Z", mode: "off", blocked: [], states: {}, vms: [], pools: [pool], day: { vm_hours: 1.5, usd: 0.7 }, ...x });
const pause = (reason, x) => ({ since: at, reason, ...x });
`

// Every state of the card: its first word and line, and the notes under it.
func TestBurstStatusWords(t *testing.T) {
	t.Parallel()
	got := runJS(t, `const { statusWords } = await import("./js/burststatus.js");`+burstStates+`
const say = x => { const w = statusWords(status(x)); console.log(w ? [w.tag + (w.bad ? "!" : ""), w.line, ...w.notes].join(" | ") : "nothing"); };
say({});
say({ mode: "dry_run", blocked: ["unavailable", "azure_unset"], last_list: list(0) });
say({ blocked: ["azure_secret_missing"], vms: [vm("busy"), vm("idle")] });
say({ blocked: ["clients_failed", "sync_stale"], last_list: list(2), pause: pause("delete_all") });
say({ blocked: ["azure_unset"], vms: [vm("busy")], last_list: list(3) });
say({ mode: "on", pause: pause("failures", { pool }), blocked: ["sync_stale"] });
say({ pause: pause("delete_all"), vms: [vm("deleting")], last_list: list(1) });
say({ last_list: list(2) });
say({ mode: "on", blocked: ["no_pools", "azure_unset"], pools: [] });
say({ mode: "on", pools: [{ ...pool, reason: "max_vms" }], vms: [vm("busy")] });
say({ mode: "on", pools: [{ ...pool, reason: "backoff" }, { ...pool, org: "other" }], vms: [vm("busy"), vm("planned"), vm("creating"), vm("booting")] });
say({ mode: "on" });
say({ mode: "on", last_list: list(0) });
say({ mode: "on", last_list: list(2) });
say({ mode: "on", last_list: list(2, old) });
say({ last_list: list(2, old) });
say({ vms: [vm("busy")], last_list: list(2, old) });
say({ mode: "on", vms: [vm("busy")], last_list: list(1, old) });
say({ last_list: list(0, old) });
say({ vms: [{ ...vm("busy"), created_at: old }] });
say({ mode: "on", pause: pause("credential"), vms: [vm("busy")] });
say({ pause: pause("credential"), last_list: list(2) });
say({ mode: "on", pause: pause("credential"), last_list: list(0), blocked: ["sync_stale"] });
say({ vms: [vm("busy"), vm("idle")] });
say({ mode: "dry_run", blocked: ["sync_stale"], vms: [vm("idle")], last_list: list(2) });`)
	want := strings.Join([]string{
		"nothing",
		"nothing",
		"Problem! | 2 cloud VMs may cost money, and deleting may not work. | The Azure client secret is not stored. The command for it is under Azure below.",
		"Problem! | The cloud's list of 2 Jan, 14:00 PT named 2 VMs, which may cost money, and deleting may not work. | The connection to Azure and GitHub could not be set up. The server's log says why. | No new VM starts since 2 Jan, 14:00 PT: Delete all was asked for. | Resume when new VMs may start again.",
		"Problem! | 1 cloud VM may cost money, and deleting may not work. | The Azure settings are missing. Set them under Azure below. | The cloud's list of 2 Jan, 14:00 PT named 3 VMs.",
		"Paused | No new VM starts since 2 Jan, 14:00 PT: three VMs in a row failed (acme, linux big). | The server's log says why. Fix that, then resume. | GitHub was not read recently, so what waits is not known. See the GitHub card above.",
		"Paused | No new VM starts since 2 Jan, 14:00 PT: Delete all was asked for. | Resume when new VMs may start again. | 1 cloud VM: 1 being deleted.",
		"Cleaning up | The cloud's list of 2 Jan, 14:00 PT named 2 VMs, but no record of them is left here. A VM without a record is deleted within minutes, also while it runs a job.",
		"On, but blocked | No VM can start. | No jobs may use them yet. Add some below. | The Azure settings are missing. Set them under Azure below.",
		"On | No new VM starts now. | acme, linux big: the limit of VMs at once is reached. | 1 cloud VM: 1 busy.",
		"On | 4 cloud VMs: 1 busy, 3 starting.",
		"On | No cloud VM is known. One may start when a job waits too long. | The cloud was never listed, so one could exist all the same.",
		"On | No cloud VM is known. One may start when a job waits too long. | The cloud was last listed at 2 Jan, 14:00 PT.",
		"On | The cloud's list of 2 Jan, 14:00 PT named 2 VMs, but no record of them is left here. A VM without a record is deleted within minutes, also while it runs a job.",
		"Problem! | The cloud's list of 2 Jan, 13:59 PT named 2 VMs, which may cost money, and deleting may not work. | The cloud was last listed at 2 Jan, 13:59 PT, so clean-up may not work.",
		"Problem! | The cloud's list of 2 Jan, 13:59 PT named 2 VMs, which may cost money, and deleting may not work. | The cloud was last listed at 2 Jan, 13:59 PT, so clean-up may not work.",
		"Problem! | 1 cloud VM may cost money, and deleting may not work. | The cloud was last listed at 2 Jan, 13:59 PT, so clean-up may not work. | The cloud's list of 2 Jan, 13:59 PT named 2 VMs.",
		"Problem! | 1 cloud VM may cost money, and deleting may not work. | The cloud was last listed at 2 Jan, 13:59 PT, so clean-up may not work.",
		"nothing",
		"Problem! | 1 cloud VM may cost money, and deleting may not work. | The cloud was never listed, so clean-up may not work.",
		"Problem! | 1 cloud VM may cost money, and deleting may not work. | No new VM starts since 2 Jan, 14:00 PT: Azure or GitHub refused the stored credential. | On the server, pipe a new one into agentsmith server burst set-credential azure, or github. Then resume.",
		"Problem! | The cloud's list of 2 Jan, 14:00 PT named 2 VMs, which may cost money, and deleting may not work. | No new VM starts since 2 Jan, 14:00 PT: Azure or GitHub refused the stored credential. | On the server, pipe a new one into agentsmith server burst set-credential azure, or github. Then resume.",
		"Paused | No new VM starts since 2 Jan, 14:00 PT: Azure or GitHub refused the stored credential. | On the server, pipe a new one into agentsmith server burst set-credential azure, or github. Then resume. | GitHub was not read recently, so what waits is not known. See the GitHub card above.",
		"Off | No new VM starts. Still there: 2 cloud VMs: 1 busy, 1 idle.",
		"Dry run | No new VM starts. Still there: 1 cloud VM: 1 idle. | The cloud's list of 2 Jan, 14:00 PT named 2 VMs. A VM without a record is deleted within minutes, also while it runs a job.",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// Every result of Delete all, and what the last day cost.
func TestBurstDeleteAllWords(t *testing.T) {
	t.Parallel()
	got := runJS(t, `const { deleteAllWords, dayWords } = await import("./js/burststatus.js");`+burstStates+`
const say = (result, x, unmarked) => console.log(deleteAllWords({ result, unmarked, status: status(x) }).join(": "));
say("deleting", { vms: [vm("deleting")], last_list: list(1) });
say("deleting", { vms: [vm("deleting")], last_list: list(3) });
say("incomplete", { vms: [vm("busy")] }, 1);
say("unreachable", { vms: [vm("deleting")], blocked: ["azure_secret_missing", "sync_stale"] });
say("unreachable", { vms: [vm("busy")], blocked: ["clients_failed"] }, 1);
say("deleting", { vms: [vm("deleting")], pause: pause("credential"), last_list: list(3) });
say("deleting", { vms: [vm("deleting")], last_list: list(1, old) });
say("deleting", { vms: [vm("deleting")], last_list: list(3, old) });
say("leftover", { last_list: list(2) });
say("leftover", { last_list: list(2), pause: pause("credential") });
say("leftover", { last_list: list(2, old) });
say("new_code", {});
say("nothing", { last_list: list(0) });
say("nothing", {});
console.log(dayWords(status({})));
console.log(dayWords(status({ day: { vm_hours: 0.01 } })));`)
	want := strings.Join([]string{
		"ok: Deleting 1 cloud VM. New VMs are paused.",
		"ok: Deleting 1 cloud VM. The cloud's list of 2 Jan, 14:00 PT named 3 VMs; the rest are deleted too. New VMs are paused.",
		"err: 1 VM could not be marked for deletion. Press Delete all again. New VMs are paused.",
		"err: No VM can be deleted now. The Azure client secret is not stored. The command for it is under Azure below. What is marked is deleted once that works. New VMs are paused.",
		"err: No VM can be deleted now. The connection to Azure and GitHub could not be set up. The server's log says why. What is marked is deleted once that works. 1 VM could not be marked: press Delete all again then. New VMs are paused.",
		"err: 1 cloud VM marked for deletion, but deleting may not work. Azure or GitHub refused the stored credential. The cloud's list of 2 Jan, 14:00 PT named 3 VMs. New VMs are paused.",
		"err: 1 cloud VM marked for deletion, but deleting may not work. The cloud was last listed at 2 Jan, 13:59 PT, so clean-up may not work. New VMs are paused.",
		"err: 1 cloud VM marked for deletion, but deleting may not work. The cloud was last listed at 2 Jan, 13:59 PT, so clean-up may not work. The cloud's list of 2 Jan, 13:59 PT named 3 VMs. New VMs are paused.",
		"ok: The cloud's list of 2 Jan, 14:00 PT named 2 VMs. They are deleted within minutes, if they are still there. New VMs are paused.",
		"err: The cloud's list of 2 Jan, 14:00 PT named 2 VMs, and deleting may not work. Azure or GitHub refused the stored credential. New VMs are paused.",
		"err: The cloud's list of 2 Jan, 13:59 PT named 2 VMs, and deleting may not work. The cloud was last listed at 2 Jan, 13:59 PT, so clean-up may not work. New VMs are paused.",
		"err: The server answered \"new_code\", which this page does not know. New VMs are paused.",
		"ok: No cloud VM is known. The cloud was last listed at 2 Jan, 14:00 PT. New VMs are paused.",
		"ok: No cloud VM is known. The cloud was never listed, so one could exist all the same. New VMs are paused.",
		"Last 24 hours: 1.50 VM-hours, about $0.70. Read at 2 Jan, 14:30 PT.",
		"Last 24 hours: 0.01 VM-hours, cost unknown, as a VM has no price. Read at 2 Jan, 14:30 PT.",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// No code of the server reaches the page as a code.
func TestBurstStatusKnowsEveryCode(t *testing.T) {
	t.Parallel()
	codes, err := json.Marshal(map[string][]string{
		"blocked": {api.BurstBlockedUnavailable, api.BurstBlockedAzureUnset, api.BurstBlockedAzureSecret, api.BurstBlockedGitHubToken, api.BurstBlockedSyncStale, api.BurstBlockedNoPools, api.BurstBlockedClients},
		"pause":   {burst.PauseFailures, burst.PauseQuota, burst.PauseCredential, burst.PauseDeleteAll},
		"held":    {api.BurstReasonBackoff, api.BurstReasonHoursCap, api.BurstReasonSpendCap, api.BurstReasonMaxVMs},
		"state":   {string(burst.Planned), string(burst.Creating), string(burst.Booting), string(burst.Deleting)}, // idle and busy are words
	})
	if err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `const { statusWords } = await import("./js/burststatus.js");`+burstStates+`
const codes = `+string(codes)+`;
const make = { blocked: c => ({ mode: "on", blocked: [c] }), pause: c => ({ pause: pause(c) }), held: c => ({ mode: "on", pools: [{ ...pool, reason: c }] }), state: c => ({ mode: "on", vms: [vm(c)] }) };
for (const [k, list] of Object.entries(codes)) for (const c of list) {
  const w = statusWords(status(make[k](c))), text = [w.line, ...w.notes].join(" ");
  // "quota" and "credential" are words too: an unknown cause has no advice.
  if ((k === "pause" ? !w.notes.length : text.includes(c)) || text.includes("undefined")) console.log(k, c, text);
}
console.log("done");`)
	if got != "done" {
		t.Error(got)
	}
}

// Each mock state shows its own line, and the page takes each name.
func TestMockBurstScenes(t *testing.T) {
	t.Parallel()
	got := runJS(t, `
const store = new Map();
globalThis.sessionStorage = { getItem: k => store.get(k) ?? null, setItem: (k, v) => store.set(k, String(v)), removeItem: k => store.delete(k) };
globalThis.location = { search: "" };
const { mockMode } = await import("./js/api.js");
const { burstAct, burstScene, burstSettings, burstStatus } = await import("./js/mock_burst.js");
const { statusWords } = await import("./js/burststatus.js");
for (const name of ["burst", "burston", "burstheld", "burstblocked", "burstpaused", "burstrefused", "burststuck", "burstleft", "burstoff", "burstfail"]) {
  location.search = "?mock=" + name;
  const x = burstScene(name, Date.now()), set = burstSettings(name), w = statusWords(burstStatus(set, x, false));
  if (name !== "burst" && !set.azure) console.log(name, "lacks azure");
  const all = burstAct(set, x, true, false);
  console.log(mockMode(), "|", w ? w.tag + ": " + w.line.replace(/(\d+ \w+, )?[^ ]+ [A-Z]+(?=:| named)/, "T") : "nothing", "|", all.result, all.status.pause.reason, burstAct(set, x, false, false).pause);
}`)
	want := strings.Join([]string{
		"burst | nothing | nothing delete_all undefined",
		"burston | On: 2 cloud VMs: 1 busy, 1 starting. | deleting delete_all undefined",
		"burstheld | On: No new VM starts now. | deleting delete_all undefined",
		"burstblocked | On, but blocked: No VM can start. | nothing delete_all undefined",
		"burstpaused | Paused: No new VM starts since T: three VMs in a row failed (acme, self-hosted linux x64 large). | nothing failures undefined",
		"burstrefused | Problem: 2 cloud VMs may cost money, and deleting may not work. | deleting credential undefined",
		"burststuck | Problem: 3 cloud VMs may cost money, and deleting may not work. | unreachable delete_all undefined",
		"burstleft | Cleaning up: The cloud's list of T named 2 VMs, but no record of them is left here. A VM without a record is deleted within minutes, also while it runs a job. | leftover delete_all undefined",
		"burstoff | Off: No new VM starts. Still there: 2 cloud VMs: 1 busy, 1 idle. | deleting delete_all undefined",
		"burstfail | On: No cloud VM is known. One may start when a job waits too long. | nothing delete_all undefined", // its read fails in mock.js
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The card: a read that fails is never "none", both buttons send the password
// in the request that acts, and nothing touches what is typed in the form.
func TestBurstStatusCard(t *testing.T) {
	t.Parallel()
	got := runConnectJS(t, confirmDOM+burstStates+`
const { burstCard } = await import("./js/burst.js");
const { ApiError } = await import("./js/api.js");
const { BURST_DEMO } = await import("./js/mock_burst.js");
globalThis.HTMLTableCellElement = class extends Node {};
// What takes the focus, by its text; an empty element is hidden and
// can't, nor can what is in a closed fold.
let focused = [];
const hidden = n => !!n && (n.hidden || hidden(n.parent));
Node.prototype.focus = function () { focused.push(hidden(this) ? "HIDDEN" : text(this) || "NOTHING"); document.activeElement = this; };
const focus = () => focused.splice(0).filter(x => x).join(",");
const calls = [];
let next = async () => { throw new ApiError(500, "internal", "internal error"); };
api.burst = () => { calls.push("read"); return next(); };
let act = async () => status({ mode: "on" });
api.burstResume = async pw => { calls.push("resume " + pw); return act(); };
api.burstDeleteAll = async pw => { calls.push("delete-all " + pw); return act(); };
const card = burstCard(makeStore({ burst: { ...BURST_DEMO, mode: "on" } }), ctx);
const labels = () => { const out = []; const walk = n => { if (n.tag === "button") out.push(text(n)); n.kids.forEach(walk); }; walk(find(card, n => n.classList.contains("burst-state"))); return out.filter(Boolean).join(","); };
const line = () => { const n = find(card, n => n.classList.contains("burst-line")); return n ? text(n) : "none"; };
const show = async what => { await tick(20); console.log(what + " > " + line() + " > " + labels() + " > " + calls.splice(0).join(",")); };
const confirm = async pw => { pwInput().value = pw; fire(byTag(byId("confirm-password"), "form"), "submit"); await tick(20); };
const msg = () => text(find(card, n => n.classList.contains("msg")));
const said = find(card, n => n.classList.contains("msg"));
console.log("first > " + line() + " > " + labels());
await show("fails");
const max = find(card, n => n.attrs.id === "burst-max"), mode = find(card, n => n.attrs.id === "burst-mode");
console.log("mode: " + text(mode) + ", first in the card: " + card.kids[1].kids[0].classList.contains("burst-state"));
max.value = "5";

next = async () => status({ mode: "on", pause: pause("quota"), vms: [vm("busy")] });
fire(button(card, "Try again"), "click");
await show("paused");
fire(button(card, "Resume…"), "click");
console.log(text(byId("confirm-password")).includes("Asked again so a signed-in browser alone cannot start or delete cloud VMs."));
fire(button(byId("confirm-password"), "Cancel"), "click");
await show("cancelled");
fire(button(card, "Resume…"), "click");
await confirm("pw1");
await show("resumed");
console.log(msg());

act = async () => { throw new ApiError(500, "burst_state_unknown", "What is left could not be read. Ask again in a minute."); };
fire(button(card, "Delete all…"), "click");
await confirm("pw2");
console.log(text(byId("confirm-password")).includes("What is left could not be read. Ask again in a minute."));
fire(button(byId("confirm-password"), "Cancel"), "click");
await show("unknown");

// A read that began before the action does not undo what the action said.
let late;
next = () => new Promise(r => { late = r; });
fire(button(card, "Check again"), "click");
act = async () => ({ result: "nothing", status: status({ pause: pause("delete_all") }) });
fire(button(card, "Delete all…"), "click");
await confirm("pw3");
late(status({ mode: "on" }));
await show("deleted");
console.log(msg());

next = async () => status({});
fire(button(card, "Check again"), "click");
await show("nothing known");
console.log(!!button(card, "Delete all…"), max.value, text(card).includes("No cloud VM is known. The cloud was never listed, so one could exist all the same."), msg() === "", said === find(card, n => n.classList.contains("msg")));
console.log("focus: " + focus().split(",").pop());

// Not taken from a field that the reader went on to.
fire(button(card, "Check again"), "click");
document.activeElement = max;
await show("typing");
console.log("focus: " + focus());
document.activeElement = null;

// What is no state is a failed read, also as the answer to an action.
for (const bad of [null, { ...status({}), vms: undefined }]) {
  next = async () => bad;
  fire(button(card, "Check again") || button(card, "Try again"), "click");
  await show("no state");
}
next = async () => status({ pause: pause("delete_all") });
for (const bad of [{ result: "nothing" }, null]) {
  act = async () => bad;
  fire(button(card, "Delete all…"), "click");
  await confirm("pw4");
  await show("no answer");
}
console.log(msg());
console.log("focus: " + focus().split(",").pop());
`)
	want := strings.Join([]string{
		"first > Reading whether cloud VMs are running… > Delete all…",
		"fails > Unknown: Can't read whether cloud VMs are running. > Try again,Delete all… > read",
		"mode: Off Dry run: show what would start On, first in the card: true",
		"paused > Paused: No new VM starts since 2 Jan, 14:00 PT: Azure's quota is used up. > Resume…,Delete all…,› 1 VM,Check again > read",
		"true",
		"cancelled > Paused: No new VM starts since 2 Jan, 14:00 PT: Azure's quota is used up. > Resume…,Delete all…,› 1 VM,Check again > ",
		"resumed > On: No cloud VM is known. One may start when a job waits too long. > Delete all…,Check again > resume pw1",
		"Resumed.",
		"true",
		"unknown > Paused: No new VM starts since 2 Jan, 14:00 PT: Azure's quota is used up. > Resume…,Delete all…,› 1 VM,Check again > delete-all pw2,read",
		"deleted > Paused: No new VM starts since 2 Jan, 14:00 PT: Delete all was asked for. > Resume…,Delete all…,Check again > read,delete-all pw3",
		"No cloud VM is known. The cloud was never listed, so one could exist all the same. New VMs are paused.",
		"nothing known > none >  > read",
		"true 5 true true true",
		"focus: › Cloud VMs",
		"typing > none >  > read",
		"focus: ",
		"no state > Unknown: Can't read whether cloud VMs are running. > Try again,Delete all… > read",
		"no state > Unknown: Can't read whether cloud VMs are running. > Try again,Delete all… > read",
		"no answer > Paused: No new VM starts since 2 Jan, 14:00 PT: Delete all was asked for. > Resume…,Delete all…,Check again > delete-all pw4,read",
		"no answer > Paused: No new VM starts since 2 Jan, 14:00 PT: Delete all was asked for. > Resume…,Delete all…,Check again > delete-all pw4,read",
		"The answer could not be read. This is the state now.",
		"focus: The answer could not be read. This is the state now.",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// While nothing was answered yet: the line is where the usual answer goes, so
// that answer adds and removes nothing above it, and the focus is passed on.
func TestBurstStatusReading(t *testing.T) {
	t.Parallel()
	got := runConnectJS(t, confirmDOM+burstStates+`
const { burstCard } = await import("./js/burst.js");
const { BURST_DEMO } = await import("./js/mock_burst.js");
globalThis.HTMLTableCellElement = class extends Node {};
let card, answer;
const inPage = n => [card, byId("confirm-password")].some(root => root && find(root, x => x === n)); // not by parent: one that was replaced keeps it
Object.defineProperty(Node.prototype, "isConnected", { configurable: true, get() { return inPage(this); } });
Node.prototype.focus = function () { document.activeElement = this; };
api.burst = () => new Promise(r => { answer = async x => { r(status(x)); await tick(20); }; });
const where = () => { const a = document.activeElement; return a && inPage(a) ? text(a) : "LOST"; };
const open = mode => { document.activeElement = document.body; card = burstCard(makeStore({ burst: { ...BURST_DEMO, mode } }), ctx); };
const toggle = () => find(card.kids[1].kids.at(-1), n => n.classList.contains("fold-toggle"));
const top = () => text(find(card, n => n.classList.contains("burst-state")));
// The controls of the card in their order, but for the text of the last toggle.
const controls = () => { const out = []; const walk = n => { if (["button", "input", "select"].includes(n.tag)) out.push(n === toggle() ? "LAST" : n.attrs.id || text(n)); if (!n.hidden) n.kids.forEach(walk); }; walk(card); return out.join(); };

open("dry_run");
const before = controls();
console.log("top: " + JSON.stringify(top()) + ", last: " + text(toggle()) + ", says none: " + text(card).includes("No cloud VM"));
toggle().focus();
await answer({});
console.log("top: " + JSON.stringify(top()) + ", last: " + text(toggle()) + ", same controls: " + (before === controls()) + ", focus: " + where());

open("off");
fire(toggle(), "click");
button(card, "Delete all…").focus();
await answer({});
console.log("a button that is gone: " + where() + ", still open: " + toggle().attrs["aria-expanded"]);

open("off");
fire(button(card, "Delete all…"), "click");
pwInput().focus();
await answer({});
fire(button(byId("confirm-password"), "Cancel"), "click");
await tick(20);
console.log("cancelled after the answer: " + where());

open("off");
toggle().focus();
await answer({ vms: [vm("busy")] });
console.log("a VM after all: " + where());

open("on");
console.log("on: " + top());
`)
	want := strings.Join([]string{
		`top: "", last: › Reading whether cloud VMs are running…, says none: false`,
		`top: "", last: › Cloud VMs, same controls: true, focus: › Cloud VMs`,
		"a button that is gone: › Cloud VMs, still open: true",
		"cancelled after the answer: › Cloud VMs",
		"a VM after all: Off: No new VM starts. Still there: 1 cloud VM: 1 busy.",
		"on: Reading whether cloud VMs are running… Delete all…",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
