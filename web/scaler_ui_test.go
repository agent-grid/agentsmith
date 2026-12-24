package web

import (
	"strings"
	"testing"
)

// scalerHarness mounts the Settings card of the scaler on the fake DOM, with
// the mock data of one ?mock= scene. mount(scene, x) returns the card; x may
// replace the status read (status), make it fail (fail) or name a demo server.
const scalerHarness = confirmDOM + `
globalThis.HTMLTableCellElement = class extends Node {};
Node.prototype.focus = function () { document.activeElement = this; };
// On the page: every parent up to the body still holds it. The fake DOM's own answer is always yes.
Object.defineProperty(Node.prototype, "isConnected", { get() { for (let x = this; x !== document.body; x = x.parent) if (!x.parent || !x.parent.kids.includes(x)) return false; return true; } });
const { scalerCard } = await import("./js/scaler.js");
const { ApiError } = await import("./js/api.js");
const ms = await import("./js/mock_scaler.js");
const refuse = (status, code, msg) => { throw new ApiError(status, code, msg); };
const sent = [];
async function mount(scene, x = {}) {
  const st = { scaler: ms.scalerSettings(scene), vm_limit: ms.scalerLimit(scene), ...x.settings };
  const store = makeStore(st);
  api.scaler = async () => {
    if (x.fail) throw x.fail;
    return { ...ms.scalerStatus(st.scaler, scene, st.vm_limit, Date.parse("2026-01-02T22:00:00Z"), refuse), ...x.status };
  };
  api.patchSettings = async p => {
    sent.push(JSON.stringify(p));
    if (x.patchFail) throw x.patchFail;
    st.scaler = ms.scalerPatch(st.scaler, p.scaler, p.password, scene, st.vm_limit, refuse);
    return { scaler: st.scaler, vm_limit: st.vm_limit };
  };
  const el = scalerCard(store, { paused: false }, { demo: !!x.demo });
  document.body.append(el);
  await el.first;
  return { el, store };
}
const all = (root, pred, out = []) => { if (pred(root)) out.push(root); for (const k of root.kids || []) all(k, pred, out); return out; };
const shown = n => { for (let p = n; p; p = p.parent) if (p.hidden) return false; return true; };
const buttons = el => all(el, n => n.tag === "button" && n.attrs && /^scaler-/.test(n.attrs.id || "")).map(b => text(b) + (b.disabled ? " (disabled)" : "")).join(", ") || "no buttons";
const scope = (el, name) => { const n = find(el, k => k.attrs && k.attrs["data-scope"] === name); return n ? text(n).replace(/ Try again Status .*$/, "").replace(/ Last decision .*$/, "") : ""; };
const said = el => text(find(el, n => n.attrs && n.attrs.id === "scaler-said"));
const press = async (el, label) => { fire(button(el, label), "click"); await tick(20); };
`

// The first line and the buttons of every state, from the mock scenes.
func TestScalerCardStates(t *testing.T) {
	t.Parallel()
	got := runConnectJS(t, scalerHarness+`
for (const scene of ["", "scaleroff", "scalerdry", "scaleron", "scalerboth", "scalerlimit", "scalerstale"]) {
  const { el } = await mount(scene);
  console.log([scene || "default", scope(el, "scaler-state"), buttons(el), scope(el, "scaler-gates")].join(" | "));
}`)
	want := strings.Join([]string{
		"default | Off · 0 machines on, at most 0 | Start the dry run, Turn on stops… (disabled), Turn on starts… (disabled) | The dry run is not on. No machines are listed. No tag is set. A machine without the tag is never started or stopped. No daily limit is set. Azure is not set up.",
		"scaleroff | Off · 2 machines on, at most 3 | Start the dry run, Turn on stops… (disabled), Turn on starts… (disabled) | The dry run is not on.",
		"scalerdry | Dry run · nothing is started or stopped · 3 machines on, at most 3 | Switch off, Turn on stops…, Turn on starts… | ",
		"scaleron | On · stops only · 3 machines on, at most 3 | Switch off, Turn off stops, Turn on starts… | ",
		"scalerboth | On · starts and stops · 3 machines on, at most 3 | Switch off, Turn off stops, Turn off starts | ",
		"scalerlimit | On · starts and stops · 3 machines on, at most 3 The daily limit is reached: no machine is started until 00:00 UTC. 2 jobs wait. | Switch off, Turn off stops, Turn off starts | ",
		"scalerstale | On · stops only · 3 machines on, at most 3 GitHub's list is too old, nothing is started or stopped. | Switch off, Turn off stops, Turn on starts… |",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// Switch off is one click: it sends the mode alone, without a password, and
// says what it does. It also works when the state can't be read, and a
// failure is said in the card with what to do.
func TestScalerSwitchOff(t *testing.T) {
	t.Parallel()
	got := runConnectJS(t, scalerHarness+`
let { el, store } = await mount("scalerboth");
console.log("on: " + scope(el, "scaler-off-help"));
console.log("dry run: " + scope((await mount("scalerdry")).el, "scaler-off-help"));
document.activeElement = button(el, "Switch off");
await press(el, "Switch off");
console.log("sent " + sent.splice(0).join(" "));
console.log(said(el) + " | focus on the message: " + (document.activeElement === find(el, n => n.attrs && n.attrs.id === "scaler-said")));
console.log(scope(el, "scaler-state") + " | " + buttons(el) + " | dialog " + !!byId("confirm-password"));

// The state can't be read: the button is there from what was stored.
({ el, store } = await mount("scalerfail", { fail: new ApiError(500, "internal", "internal error") }));
console.log(scope(el, "scaler-state") + " | " + buttons(el));
await press(el, "Switch off");
console.log("sent " + sent.splice(0).join(" ") + " | " + store.st.scaler.mode + " " + store.st.scaler.stop_enabled + " " + store.st.scaler.start_enabled);

// The server can't be reached at all.
({ el, store } = await mount("scaleron", { fail: new ApiError(0, "network", "Can't reach the server.") }));
console.log(scope(el, "scaler-state"));
await press(el, "Switch off");
console.log("then " + store.st.scaler.mode);

// Switching off fails: said in the card, the button stays.
({ el, store } = await mount("scaleron", { patchFail: new ApiError(503, "unavailable", "The server could not save just now") }));
await press(el, "Switch off");
console.log(said(el));
console.log(buttons(el) + " | still " + store.st.scaler.stop_enabled);

// Another card's save is running: switching off does not wait for it.
({ el, store } = await mount("scaleron"));
let release;
const other = store.sync({}).catch(() => {});
api.patchSettings = (real => async p => (p.scaler ? real(p) : new Promise(r => { release = r; })))(api.patchSettings);
await press(el, "Switch off");
console.log("during another save: " + store.st.scaler.mode + " " + store.st.scaler.stop_enabled);`)
	want := strings.Join([]string{
		"on: Nothing new is started or stopped. What was already sent to Azure finishes.",
		"dry run: This ends the dry run and its log of what it would start and stop. Nothing is started or stopped now either.",
		`sent {"scaler":{"mode":"off"}}`,
		"Switched off. Nothing new is started or stopped. What was already sent to Azure finishes. | focus on the message: true",
		"Off · 2 machines on, at most 3 | Start the dry run, Turn on stops… (disabled), Turn on starts… (disabled) | dialog false",
		"On · starts and stops Can't read the state now. What is shown is what was stored when the page was loaded. | Try again, Switch off, Turn off stops, Turn off starts",
		`sent {"scaler":{"mode":"off"}} | off false false`,
		"On · stops only Can't reach the server, so the state below may be old.",
		"then off",
		`Not switched off: The server could not save just now. Machines may still be started and stopped. Try again. If it keeps failing, run this on the dashboard machine: echo '{"mode":"off"}' | agentsmith server scaler set`,
		"Switch off, Turn off stops, Turn on starts… | still true",
		"during another save: off false",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// Turning one on asks for the password. A gate that fails is listed with the
// server's reason and nothing is turned on; with the gates held it is on.
func TestScalerTurnOn(t *testing.T) {
	t.Parallel()
	got := runConnectJS(t, scalerHarness+`
const confirm = async pw => { pwInput().value = pw; fire(byTag(byId("confirm-password"), "form"), "submit"); await tick(30); };
let { el, store } = await mount("scalergate");
await press(el, "Turn on stops…");
console.log("dialog " + !!byId("confirm-password") + ", sent " + sent.length);
await confirm("wrong");
console.log("wrong password: " + sent.splice(0).length + " sent, on " + store.st.scaler.stop_enabled + ", dialog open " + !!byId("confirm-password").open);
await confirm("demo");
console.log("sent " + sent.splice(0).join(" ").replace(/"password":"[^"]*"/, '"password":"…"'));
fire(button(byId("confirm-password"), "Cancel"), "click");
await tick(20);
console.log(said(el));
console.log("gates: " + scope(el, "scaler-gates") + " | on " + store.st.scaler.stop_enabled + " | " + buttons(el));

({ el, store } = await mount("scalerdry"));
await press(el, "Turn on starts…");
await confirm("demo");
console.log("sent " + sent.splice(0).join(" ").replace(/"password":"[^"]*"/, '"password":"…"'));
console.log(said(el) + " | " + scope(el, "scaler-state") + " | " + buttons(el));
await press(el, "Turn off starts");
console.log("sent " + sent.splice(0).join(" ") + " | " + scope(el, "scaler-state"));

// From off: the dry run first, without a password.
({ el, store } = await mount("scaleroff"));
await press(el, "Start the dry run");
console.log("sent " + sent.splice(0).join(" ") + " | " + buttons(el));`)
	want := strings.Join([]string{
		"dialog true, sent 0",
		"wrong password: 1 sent, on false, dialog open true",
		`sent {"scaler":{"stop_enabled":true},"password":"…"}`,
		"Not turned on: GitHub is read with a personal login or token. Set up the GitHub App token source first.",
		"gates:  | on false | Switch off, Turn on stops…, Turn on starts…",
		`sent {"scaler":{"start_enabled":true},"password":"…"}`,
		"Turned on starts. | On · starts only · 3 machines on, at most 3 | Switch off, Turn on stops…, Turn off starts",
		`sent {"scaler":{"start_enabled":false}} | Dry run · nothing is started or stopped · 3 machines on, at most 3`,
		`sent {"scaler":{"mode":"dry_run"}} | Switch off, Turn on stops…, Turn on starts…`,
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// Without an admin session, or on a demo server, the card has no buttons.
func TestScalerNoButtonsWithoutSession(t *testing.T) {
	t.Parallel()
	got := runConnectJS(t, scalerHarness+`
for (const [what, x] of [
  ["signed out", { fail: new ApiError(401, "unauthorized", "Sign in.") }],
  ["forbidden", { fail: new ApiError(403, "forbidden", "Not allowed.") }],
  ["demo", { demo: true }],
]) {
  const { el } = await mount("scalerboth", x);
  console.log([what, buttons(el), scope(el, "scaler-locked")].join(" | "));
}
// Signed out between the load and the click: said, and the buttons go.
const { el, store } = await mount("scaleron", { patchFail: new ApiError(401, "unauthorized", "Sign in.") });
await press(el, "Switch off");
console.log(said(el) + " | " + buttons(el));`)
	want := strings.Join([]string{
		"signed out | no buttons | Sign in as the admin to change this.",
		"forbidden | no buttons | Sign in as the admin to change this.",
		"demo | no buttons | A demo server: nothing can be changed here.",
		"Not switched off: you are signed out. Sign in again, then switch off. | no buttons",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The folded part has the numbers, the machines, the hold labels and the last
// actions with their times. Nothing in the card names the cloud account, the
// tenant, the client or a file path.
func TestScalerDetailsAndNoIDs(t *testing.T) {
	t.Parallel()
	got := runConnectJS(t, scalerHarness+`
const { actionResult, scalerGates, refusalWords } = await import("./js/scaler.js");
const { el } = await mount("scalerboth");
const whole = text(el);
for (const figure of ["scaler-wait", "scaler-idle", "scaler-step", "scaler-max", "scaler-limit", "scaler-today"]) console.log(scope(el, figure));
console.log(all(el, n => n.tag === "th").map(text).join(","));
console.log(all(el, n => n.tag === "tr" && n.attrs && /^scaler-machine:/.test(n.attrs["data-key"] || n.attrs["data-scope"] || "")).length + " machine rows, fold: " + text(find(el, n => n.classList && n.classList.contains("fold-label"))));
console.log(["build-1", "build-3", "Stopping", "keep-on", "Confirmed", "$0.46"].map(w => whole.includes(w)).join(","));
console.log("ids: " + ["00000000", "subscriptions", "resourceGroups", "example-rg", ".pem", "/home", "tenant", "client", "m-scaler"].filter(w => whole.includes(w)).join(",") + ".");
console.log([{ refused: "max_usd" }, { refused: "runners_stale" }, { refused: "offers_unknown" }, { refused: "new_code" }, { lost_job: "acme/web#812" }, { refused: "jobs_unread" }, { kind: "auto", ended: "failed", error: "conflict" }, { kind: "auto", ended: "failed", error: "fell_back" }, { kind: "auto", ended: "failed", error: "new_code" }, { kind: "auto", ended: "off", stage: "confirmed", error: "unavailable" }, { kind: "auto", stage: "stopping", error: "unavailable" }, { kind: "auto", ended: "dropped", error: "switched_off" }, { kind: "auto", ended: "work", error: "not_idle" }, { kind: "auto", ended: "gone" }, { kind: "auto", stage: "starting" }, { refused: "job_gone" }, { ended: "off" }, { kind: "dry_run" }, { kind: "auto", stage: "sent" }, { kind: "auto" }].map(actionResult).join(" | "));
console.log(text(find(el, k => k.attrs && k.attrs["data-scope"] === "scaler-read")).replace(/\d[^·]*/g, "TIME ").trim());
const { listAge } = await import("./js/scaler.js");
const readLine = c => { const n = find(c, k => k.attrs && k.attrs["data-scope"] === "scaler-read"); return n ? text(n).replace(/\d[^·]*/g, "TIME ").trim() : ""; };
// The list's age is missing before the first read, and all of it while the mode is off.
console.log(listAge({ queue_read_at: "2026-01-02T21:59:00Z", queue_age_s: 12 }).replace(/^.*, /, "") + " | no list age: " + readLine((await mount("scalerdry", { status: { queue_read_at: undefined, queue_age_s: undefined } })).el) + " | off: " + readLine((await mount("scaleroff")).el));
console.log(scope((await mount("scalerlimit")).el, "scaler-refusals"));
// Every refusal code of the server has words for what to do.
for (const code of ["no_machines", "no_tag", "no_limit", "github", "github_login", "history", "azure", "azure_id", "azure_read", "changed", "action_open", "new_one"])
  console.log(code + ": " + refusalWords({ code: "scaler_" + code, message: "The server's sentence" }).replace("The server's sentence. ", ""));
const odd = await mount("scalerboth", { status: { no_price: ["build-2"], not_recorded: ["build-3"], clock_set_back_at: "2026-01-02T21:00:00Z", dry_run_usd_today: 3.1 } });
console.log(scope(odd.el, "scaler-notes").replace(/go on from .*$/, "go on from TIME") + " | " + scope(odd.el, "scaler-dry-usd"));
console.log(scalerGates({ mode: "dry_run", machines: [{ machine_id: "a" }, { machine_id: "b", azure_id: "x" }], tag: "t", azure: { tenant_id: "x", client_id: "x", cert_file: "x", key_file: "x" } }, 5, { a: "build-1" }).join(" "));`)
	want := strings.Join([]string{
		"2 min Wait before a start", "10 min Idle before a stop", "2 At a time", "3 Most on", "$100.00 Daily limit", "$41.20 Today, estimate",
		"Machine,State,Idle,$ an hour,Machine,Action,Due,Decided,Sent,Confirmed,Result",
		"4 machine rows, fold: Numbers, machines and last actions",
		"true,true,true,true,true,true",
		"ids: .",
		"Not done: daily limit reached | Not done: GitHub's list of runners is too old | Not done: can't read what it offers, so it is left alone | Not done: new_code | Job lost: acme/web#812 | Not done: some new jobs are not read yet | Failed: Azure is doing something else with the VM | Failed: Azure turned it off again | Failed: new_code | Went off | Stopping | Not sent: switched off | Not stopped: working, or not idle long enough | The VM no longer exists | Starting | Not done: the job no longer waits | Went off | Dry run | Sent | Decided",
		"Last decision TIME · GitHub's list read TIME",
		"12s old | no list age: Last decision TIME | off: ",
		"Start: daily limit reached",
		"no_machines: List the machines on the dashboard machine with “agentsmith server scaler set”.",
		"no_tag: Set the tag on the dashboard machine with “agentsmith server scaler set”.",
		"no_limit: Set a daily limit in the “Machine costs” card below.",
		"github: See the GitHub card above, and try again when GitHub can be read.",
		"github_login: The server's sentence.",
		"history: The server's log says why. Try again later.",
		"azure: Fix that Azure setting on the dashboard machine with “agentsmith server scaler set”. The certificate and key are described in docs/azure-power.md.",
		"azure_id: Give it its Azure resource id on the dashboard machine with “agentsmith server scaler set”.",
		"azure_read: Check in Azure that the role is assigned on that machine and that the certificate is still valid, then try again.",
		"changed: The server's sentence.",
		"action_open: The server's sentence.",
		"new_one: Try again; if it stays, the server's log says more.",
		"Without a price, so not in today's cost and never started: build-2. Hours are missing for build-3: today's cost may be too low. The server's clock was set back; decisions go on from TIME | $3.10 Dry run today, counts too",
		"build-1 has no Azure id.",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The mock's own answers: the status of every scene, and what PATCH refuses.
func TestMockScaler(t *testing.T) {
	t.Parallel()
	got := runJS(t, `
const store = new Map([["agentsmith.mock", "scalergate"], ["agentsmith.mock.authed", "1"]]);
globalThis.sessionStorage = { getItem: k => (store.has(k) ? store.get(k) : null), setItem: (k, v) => store.set(k, String(v)) };
globalThis.location = { search: "" };
const { handle } = await import("./js/mock.js");
const call = (m, p, b) => handle(m, "/api/ui/" + p, b, "scalergate");
const s = await call("GET", "scaler", null);
console.log(s.mode, s.stop_enabled, s.start_enabled, s.on, s.max_on, s.machines.map(m => m.name).join(","), s.usd_limit);
const set = await call("GET", "settings", null);
console.log(set.scaler.mode, set.scaler.machines.length, set.vm_limit.usd_per_day);
for (const b of [{ scaler: { stop_enabled: true } }, { scaler: { stop_enabled: true }, password: "wrong" }, { scaler: { stop_enabled: true }, password: "demo" }])
  await call("PATCH", "settings", b).catch(e => console.log(e.status, e.code));
console.log((await call("PATCH", "settings", { scaler: { mode: "off" } })).scaler.mode);
console.log((await call("GET", "scaler", null)).mode);`)
	want := "dry_run false false 3 3 build-1,build-2,build-3,build-4 100\ndry_run 4 100\n400 bad_request\n401 wrong_password\n409 scaler_github_login\noff\noff"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The page takes each scene's name from ?mock=: a name it does not know becomes the
// plain mock, and the card would then show "Off" in every scene.
func TestMockScalerNames(t *testing.T) {
	t.Parallel()
	got := runJS(t, `
const store = new Map();
globalThis.sessionStorage = { getItem: k => store.get(k) ?? null, setItem: (k, v) => store.set(k, String(v)), removeItem: k => store.delete(k) };
globalThis.location = { search: "" };
const { mockMode } = await import("./js/api.js");
const { scalerSettings } = await import("./js/mock_scaler.js");
for (const name of ["scaleroff", "scalerdry", "scaleron", "scalerboth", "scalergate", "scalerlimit", "scalerstale", "scalerfail"]) {
  location.search = "?mock=" + name;
  const set = scalerSettings(mockMode());
  console.log(mockMode(), set.mode, set.stop_enabled, set.start_enabled, set.machines.length);
}`)
	want := strings.Join([]string{
		"scaleroff off false false 4",
		"scalerdry dry_run false false 4",
		"scaleron dry_run true false 4",
		"scalerboth dry_run true true 4",
		"scalergate dry_run false false 4",
		"scalerlimit dry_run true true 4",
		"scalerstale dry_run true false 4",
		"scalerfail dry_run true true 4",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
