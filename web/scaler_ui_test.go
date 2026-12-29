package web

import (
	"os"
	"regexp"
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
  // st is the server's, the store has its own copy: the page learns only from answers.
  const st = { scaler: ms.scalerSettings(scene), vm_limit: ms.scalerLimit(scene), ...x.settings };
  const store = makeStore(structuredClone(st));
  // server: what the mock has stored, and how it answers. A test may put its
  // own read or patch there (one that hangs, or fails after the change).
  // now: the mock's clock, which its last decision is 30 seconds behind.
  const server = { st, reads: 0, signals: [], now: Date.parse("2026-01-02T22:00:00Z"),
    read: async () => {
      if (x.fail) throw x.fail;
      return { ...ms.scalerStatus(st.scaler, scene, st.vm_limit, server.now, refuse), ...x.status };
    },
    save(p) { st.scaler = ms.scalerPatch(st.scaler, p.scaler, p.password, scene, st.vm_limit, refuse); return { scaler: st.scaler, vm_limit: st.vm_limit }; },
    patch: async p => { if (x.patchFail) throw x.patchFail; return server.save(p); } };
  // open: the reads that are out and were not given up.
  server.open = () => server.signals.filter(x => !x.done && !x.signal.aborted).length;
  api.scaler = signal => { const x = { signal, done: false }; server.reads++; server.signals.push(x); return server.read().finally(() => { x.done = true; }); };
  api.patchSettings = p => { sent.push(JSON.stringify(p)); return server.patch(p); };
  // No timer in a test unless it asks for one: it reads with el.read().
  const el = scalerCard(store, { paused: false }, { demo: !!x.demo, everyMs: x.everyMs || 0, offLimitMs: x.offLimitMs || 10000, readLimitMs: x.readLimitMs || 10000 });
  document.body.append(el);
  await el.first;
  return { el, store, server };
}
const never = () => new Promise(() => {});
// until waits for ok() to hold, a minute at most: never a fixed time for something a timer does.
const until = async (ok, ms = 60000) => { for (const end = Date.now() + ms; !ok(); await tick(5)) if (Date.now() > end) throw new Error("waited " + ms + " ms in vain"); };
// T takes the clock out of a line.
const T = s => s.replace(/\d\d:\d\d PT/g, "TIME").replace(/\d+s ago/g, "now");
const all = (root, pred, out = []) => { if (pred(root)) out.push(root); for (const k of root.kids || []) all(k, pred, out); return out; };
const shown = n => { for (let p = n; p; p = p.parent) if (p.hidden) return false; return true; };
const buttons = el => all(el, n => n.tag === "button" && n.attrs && /^scaler-/.test(n.attrs.id || "")).map(b => text(b) + (b.disabled ? " (disabled)" : "")).join(", ") || "no buttons";
const scope = (el, name) => { const n = find(el, k => k.attrs && k.attrs["data-scope"] === name); return n ? text(n).replace(/ Try again (Status|Message) .*$/, "").replace(/ (Last decision|No decision yet) .*$/, "") : ""; };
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
		"default | Off | Start the dry run, Turn on stops… (disabled), Turn on starts… (disabled) | The dry run is not on. No machines are listed. No tag is set. A machine without the tag is never started or stopped. No daily limit is set. Azure is not set up.",
		"scaleroff | Off | Start the dry run, Turn on stops… (disabled), Turn on starts… (disabled) | The dry run is not on.",
		"scalerdry | Dry run · nothing is started or stopped · 3 machines on, at most 3 | Switch off, Turn on stops…, Turn on starts… | ",
		"scaleron | On · stops only · 3 machines on, at most 3 | Switch off, Turn off stops, Turn on starts… | ",
		"scalerboth | On · starts and stops · 3 machines on, at most 3 | Switch off, Turn off stops, Turn off starts | ",
		"scalerlimit | On · starts and stops · 3 machines on, at most 3 Jobs wait and no machine is started: the daily limit is reached. Raise it, or wait for 00:00 UTC. | Switch off, Turn off stops, Turn off starts | ",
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
console.log(T(scope(el, "scaler-state")) + " | " + buttons(el));
await press(el, "Switch off");
console.log("sent " + sent.splice(0).join(" ") + " | " + store.st.scaler.mode + " " + store.st.scaler.stop_enabled + " " + store.st.scaler.start_enabled);

// The server can't be reached at all.
({ el, store } = await mount("scaleron", { fail: new ApiError(0, "network", "Can't reach the server.") }));
console.log(T(scope(el, "scaler-state")));
await press(el, "Switch off");
console.log("then " + store.st.scaler.mode);

// Switching off fails: said in the card, the button stays.
({ el, store } = await mount("scaleron", { patchFail: new ApiError(409, "conflict", "The server could not save just now") }));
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
		"Off | Start the dry run, Turn on stops… (disabled), Turn on starts… (disabled) | dialog false",
		"Not known now · the page was loaded TIME, now: On, starts and stops Can't read the state: internal error. | Try again, Switch off, Turn off stops, Turn off starts",
		`sent {"scaler":{"mode":"off"}} | off false false`,
		"Not known now · the page was loaded TIME, now: On, stops only Can't reach the server.",
		"then off",
		`Not switched off: The server could not save just now. Machines may still be started and stopped. Try again. If it keeps failing, run this on the dashboard machine: echo '{"mode":"off"}' | agentsmith server scaler set`,
		"Switch off, Turn off stops, Turn on starts… | still true",
		"during another save: off false",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

func TestHandsoffWords(t *testing.T) {
	got := runConnectJS(t, scalerHarness+`
const { el } = await mount("scalerboth", { status: {
  alerts: [{ machine: "build-1", code: "hands_off", text: "Set aside 25 hours ago (maintenance). Idle wait is 15 min." },
  { machine: "build-1", code: "hands_off_wait", text: "Job waiting for acme/web: linux. The owner set this machine aside for maintenance." }],
  refusals: [{ action: "stop", reason: "hands_off" }],
} });
console.log(scope(el, "scaler-alerts") + " " + scope(el, "scaler-refusals"));
`)
	for _, want := range []string{"build-1", "25 hours ago", "15 min", "acme/web: linux", "maintenance", "the owner has not authorized this machine"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %q", want, got)
		}
	}
}

// What a machine waits for before its stop, and why it was let go, one sentence
// or two for each: also for someone who never heard of a hold.
func TestScalerHoldWords(t *testing.T) {
	t.Parallel()
	got := runConnectJS(t, scalerHarness+`
const { holdWords } = await import("./js/scaler.js");
// The clock's day is left out: the mock's is long over.
const clock = s => T(s).replace(/\d+ \w+, TIME/g, "TIME");
const at = "2026-01-02T17:15:00Z", say = x => console.log(clock(holdWords({ since: at, ...x })) || "nothing");
const on = x => say({ phase: "hold", wait_s: 300, ...x }), off = x => on({ off_at: at, off_s: 150, ...x });
on({});
on({ why: "labels_on" });
on({ why: "labels_on", detail: "build-1-a" });
on({ why: "read_failed", detail: "acme/web" });
on({ why: "read_failed", detail: "acme:7" });
on({ why: "labels_on", detail: "build-1-a", again: "labels_on", again_detail: "build-1-a" });
on({ why: "labels_on", again: "server_restarted" });
off({ off_s: 0 });
off({});
off({ again: "labels_on", again_detail: "build-1-a" });
off({ off_s: 380 });
off({ off_s: 300, why: "run_without_jobs", detail: "acme/web" });
say({ phase: "stop_sent" });
const ended = { until: "2026-01-02T17:30:00Z" };
say({ phase: "release", why: "job_waits", detail: "acme/web", ...ended });
say({ phase: "closed", why: "job_waits", detail: "acme/web", ...ended });
say({ phase: "refused", why: "job_waits" });
say({ phase: "release", why: "stopped", ...ended });
say({ phase: "closed", why: "stopped", ...ended });
say({ phase: "closed", why: "stopped", gone: ["build-1-a"], ...ended });
say({ phase: "closed", why: "runner_changed", detail: "build-1-a", gone: ["build-1-a", "build-1-b"], ...ended });
say({ phase: "refused", why: "own_labels", detail: "build-1-a" });
say({ phase: "refused", why: "check_too_big", detail: "317/288/45/0" });
say({ phase: "refused", why: "check_too_big", detail: "310/288/1/301" });
say({ phase: "refused", why: "check_too_big", detail: "2/0/0/0" });
say({ phase: "refused", why: "check_too_big" });
on({ why: "read_too_slow", detail: "283/288/40/1" });
off({ again: "read_too_slow" });
say({ phase: "closed", why: "too_long", detail: "read_too_slow", ...ended });

// In the card: once, and in place of the bare refusal.
const { el } = await mount("scalerhold", { status: { refusals: [{ action: "stop", machine_id: "m-scaler-2", reason: "no_hold" }, { action: "stop", machine_id: "m-scaler-1", reason: "no_hold" }] } });
console.log(clock(scope(el, "scaler-holds")));
console.log(scope(el, "scaler-refusals"));
console.log(all(el, n => n.tag === "tr" && n.attrs && /^scaler-machine:/.test(n.attrs["data-key"] || n.attrs["data-scope"] || "")).map(text).join(" | "));
console.log("none: " + scope((await mount("scalerboth")).el, "scaler-holds") + ".");`)
	want := strings.Join([]string{
		"Waits until its job labels are off.",
		"Waits until its job labels are off.",
		"Waits until its job labels are off: labels other than stop-hold on runner build-1-a.",
		"Waits until its job labels are off: GitHub could not be read whole for acme/web.",
		"Waits until its job labels are off: GitHub could not be read whole for acme.",
		"Waits until its job labels are off again: labels other than stop-hold on runner build-1-a.",
		"Waits until its job labels are off. The wait began again: the server was restarted.",
		"Labels off since TIME, 0 of 5 minutes.",
		"Labels off since TIME, 2 of 5 minutes.",
		"Labels off since TIME, 2 of 5 minutes. The wait began again: labels other than stop-hold on runner build-1-a.",
		"Labels off since TIME, 5 of 5 minutes.",
		"Labels off since TIME, 5 of 5 minutes. No stop yet: a run in acme/web just began and shows no jobs yet.",
		"The stop was sent at TIME.",
		"Not stopped: a job in acme/web needs this machine. Waits until its job labels are back.",
		"Not stopped: a job in acme/web needs this machine. Left alone until TIME.",
		"Not stopped: a job needs this machine.",
		"The stop is over. Waits until its job labels are back.",
		"nothing",
		"The stop is over. Runner build-1-a is no longer registered at GitHub.",
		"Not stopped: runner build-1-a is gone, new or registered again. Left alone until TIME. Runners build-1-a, build-1-b are no longer registered at GitHub.",
		"Not stopped: runner build-1-a has GitHub's own labels, which can't be taken off; register it again without them.",
		"Not stopped: its last check needs at least 317 requests to GitHub in one go, and at most 288 can ever be spared (45 repositories may use its runners, 0 runs are open there).",
		"Not stopped: its last check needs at least 310 requests to GitHub in one go, and at most 288 can ever be spared (1 repository may use its runners, 301 runs are open there).",
		"Not stopped: its last check needs GitHub, and the limit on requests an hour leaves none for it.",
		"Not stopped: its last check needs more requests to GitHub in one go than can ever be spared.",
		"Waits until its job labels are off: GitHub answered too slowly; its last check needs at least 283 answers within seconds (40 repositories may use its runners, 1 run is open there).",
		"Labels off since TIME, 2 of 5 minutes. The wait began again: GitHub answered too slowly for its last check.",
		"Not stopped: 15 minutes passed; last reason: GitHub answered too slowly for its last check. Left alone until TIME.",
		"build-2: Labels off since TIME, 2 of 5 minutes. build-3: Not stopped: its last check needs at least 318 requests to GitHub in one go, and at most 288 can ever be spared (45 repositories may use its runners, 1 run is open there). build-4: Not stopped: a job in acme/web needs this machine. Left alone until TIME.",
		"Stop of build-1: waits until its runners can get no new jobs",
		"build-1 Busy – not available $0.46 | build-2 Waiting to stop – not available $0.46 | build-3 Would stop – not available $0.46 | build-4 Idle 4m 20s $0.46",
		"none: .",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// Every reason that the server can give has words, with and without what it is
// about.
func TestScalerHoldReasons(t *testing.T) {
	t.Parallel()
	var codes []string
	for _, file := range []string{"../internal/server/stop_hold_judge.go", "../internal/scaler/hold.go"} {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range regexp.MustCompile(`(?m)^\t(?:hold|Labels|Job|Held|No)[A-Z]\w*\s+= "([a-z_]+)"`).FindAllStringSubmatch(string(src), -1) {
			codes = append(codes, m[1])
		}
	}
	if len(codes) < 28 {
		t.Fatalf("only %q", codes)
	}
	got := runConnectJS(t, scalerHarness+`
const { holdReason } = await import("./js/scaler.js");
for (const code of "`+strings.Join(append(codes, "too_much_to_read"), " ")+`".split(" ")) for (const d of ["", "acme/x"]) {
  const words = holdReason(code, d);
  if (words.includes(code) || words.includes("undefined") || !/ .* /.test(words)) console.log(code + " " + d + ": " + words);
}`)
	if got != "" {
		t.Errorf("no words for\n%s", got)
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
		"forbidden | Try again, Switch off, Turn off stops, Turn off starts | ",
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
console.log([{ refused: "max_usd" }, { refused: "runners_stale" }, { refused: "offers_unknown" }, { refused: "new_code" }, { lost_job: "acme/web#812" }, { refused: "queue_not_read" }, { refused: "queue_not_read", detail: "GitHub was asked for 40 of 55 runs" }, { refused: "job_not_checked" }, { refused: "guard_unreadable", detail: "forbidden" }, { refused: "guard_unreadable", detail: "rate_limited" }, { refused: "guard_waiting" }, { kind: "auto", ended: "failed", error: "conflict" }, { kind: "auto", ended: "failed", error: "locked" }, { kind: "auto", ended: "failed", error: "fell_back" }, { kind: "auto", ended: "failed", error: "listener_missing" }, { kind: "auto", ended: "failed", error: "turned_off" }, { kind: "auto", ended: "failed", error: "new_code" }, { kind: "auto", ended: "off", stage: "confirmed", error: "unavailable" }, { kind: "auto", stage: "stopping", error: "unavailable" }, { kind: "auto", ended: "dropped", error: "switched_off" }, { kind: "auto", ended: "work", error: "not_idle" }, { kind: "auto", ended: "gone" }, { kind: "auto", ended: "on", error: "listeners_short" }, { kind: "auto", ended: "on", error: "unavailable" }, { kind: "auto", stage: "starting" }, { refused: "job_gone" }, { ended: "off" }, { kind: "dry_run" }, { kind: "auto", stage: "sent" }, { kind: "auto" }].map(actionResult).join(" | "));
console.log(text(find(el, k => k.attrs && k.attrs["data-scope"] === "scaler-read")).replace(/\d[^·]*/g, "TIME ").trim());
console.log([{ kind: "auto", action: "start", ended: "on" }, { kind: "auto", action: "start", ended: "done" }, { kind: "dry_run", action: "start", ended: "on" }, { kind: "dry_run", action: "start", ended: "done" }, { kind: "dry_run", action: "stop", ended: "done" }, { kind: "auto", action: "stop", ended: "off" }, { kind: "auto", action: "start", refused: "job_gone" }, { kind: "auto", action: "stop", refused: "too_much_to_read" }].map(actionResult).join(" | "));
const { listAge } = await import("./js/scaler.js");
const readLine = c => { const n = find(c, k => k.attrs && k.attrs["data-scope"] === "scaler-read"); return n ? text(n).replace(/\d[^·]*/g, "TIME ").trim() : ""; };
// The list's age is missing before the first read, and all of it while the mode is off.
console.log(listAge({ queue_read_at: "2026-01-02T21:59:00Z", queue_age_s: 12 }).replace(/^.*, /, "") + " | no list age: " + readLine((await mount("scalerdry", { status: { queue_read_at: undefined, queue_age_s: undefined } })).el) + " | off: " + readLine((await mount("scaleroff")).el));
console.log(scope((await mount("scalerlimit")).el, "scaler-refusals"));
// Every refusal code of the server has words for what to do.
for (const code of ["no_machines", "no_tag", "no_limit", "github", "github_login", "history", "azure", "azure_id", "azure_read", "guard", "changed", "action_open", "new_one"])
  console.log(code + ": " + refusalWords({ code: "scaler_" + code, message: "The server's sentence" }).replace("The server's sentence. ", ""));
const odd = await mount("scalerboth", { status: { no_price: ["m-scaler-2"], not_recorded: ["m-scaler-3"], clock_set_back_at: "2026-01-02T21:00:00Z", dry_run_usd_today: 3.1 } });
console.log(scope(odd.el, "scaler-notes").replace(/go on from .*$/, "go on from TIME") + " | " + scope(odd.el, "scaler-dry-usd"));
console.log(scalerGates({ mode: "dry_run", machines: [{ machine_id: "a" }, { machine_id: "b", azure_id: "x" }], tag: "t", azure: { tenant_id: "x", client_id: "x", cert_file: "x", key_file: "x" } }, 5, { a: "build-1" }).join(" "));`)
	want := strings.Join([]string{
		"2 min Wait before a start", "10 min Idle before a stop", "2 At a time", "3 Most on", "$100.00 Daily limit", "$41.20 Today, estimate",
		"Machine,State,Idle,$ an hour,Machine,Action,Due,Decided,Sent,Confirmed,Result",
		"4 machine rows, fold: Numbers, machines and last actions",
		"true,true,true,true,true,true",
		"ids: .",
		"Not done: daily limit reached | Not done: GitHub's list of runners is too old | Not done: can't read what it offers, so it is left alone | Not done: new_code | Job lost: acme/web#812 | Not done: not every waiting job is known | Not done: not every waiting job is known: GitHub was asked for 40 of 55 runs | Not done: its jobs could not be checked in time; a later decision goes on | Not done: its shutdown time in Azure can't be read: Azure does not allow it | Not done: its shutdown time in Azure can't be read: Azure asks to wait | Not done: waiting to see its shutdown time in Azure renewed once, which takes up to about 20 minutes | Failed: Azure is doing something else with the VM | Failed: a read-only lock in Azure is on the VM | Failed: Azure turned it off again | Failed: two checks at least a minute apart found no runner for the job | Failed: it was on and then turned off, perhaps by a person | Failed: new_code | Went off | Stopping | Not sent: switched off | Not stopped: working, or not idle long enough | The VM no longer exists | Came on without a runner for every job | Came on | Starting | Not done: no job needs this start any more: none still waits, or another start covers it | Went off | Dry run | Sent | Decided",
		"Last decision TIME · GitHub's list read TIME",
		"Came on | Closed, not known whether a runner came back for every job | Came on | Done | Done | Went off | Not done: no job needs this start any more: none still waits, or another start covers it | Not done: making room would need too many reads at GitHub first",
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
		"guard: Whoever keeps the shutdown times moving on has to repair that. When it is waiting for a renewal, try again in about 20 minutes. See docs/azure-power.md.",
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

// With the mode off, and before the first decision, the server sends zeros
// and no machines: the card shows no figure that it does not have, and the
// daily limit is the one in the settings.
func TestScalerShowsOnlyWhatTheAnswerHas(t *testing.T) {
	t.Parallel()
	got := runConnectJS(t, scalerHarness+`
let { el, store, server } = await mount("scaleroff");
const status = await server.read();
console.log("the mock, off: " + [status.as_of, status.on, status.usd_today, status.usd_limit, status.machines.length, status.queue_read_at].join(" "));
console.log(scope(el, "scaler-state") + " | " + scope(el, "scaler-today") + " | " + scope(el, "scaler-limit") + " | " + scope(el, "scaler-machines-none"));
// The first dry run: the limit of the settings holds, so both can be turned on.
await press(el, "Start the dry run");
console.log(buttons(el) + " | gates: " + scope(el, "scaler-gates"));

// Switched off with three machines running: no "0 machines on", no "$0.00".
({ el, store, server } = await mount("scalerboth"));
console.log(scope(el, "scaler-state") + " | " + scope(el, "scaler-today"));
await press(el, "Switch off");
console.log(scope(el, "scaler-state") + " | " + scope(el, "scaler-today") + " | " + scope(el, "scaler-machines-none"));
console.log("last actions keep their names: " + all(el, n => n.tag === "td" && /^build-/.test(text(n))).length);

// A dry run before its first decision: GitHub's list has an age, nothing else is known.
({ el, store, server } = await mount("scalerdry"));
server.read = async () => ({ ...ms.scalerStatus(server.st.scaler, "scalerdry", server.st.vm_limit, Date.parse("2026-01-02T22:00:00Z"), refuse), as_of: undefined, on: 0, usd_today: 0, usd_limit: 0, dry_run_usd_today: 0, machines: [], refusals: [] });
await el.read();
const line = find(el, k => k.attrs && k.attrs["data-scope"] === "scaler-read");
console.log(scope(el, "scaler-state") + " | " + text(line).replace(/read .*,/, "read TIME,") + " | " + scope(el, "scaler-today") + " | " + scope(el, "scaler-machines-none") + " | " + buttons(el));

// The server's own sentence about an old list stands in for the card's, once.
({ el, store, server } = await mount("scalerstale", { status: { alerts: [{ code: "jobs_stale", severity: "warning", text: "The waiting jobs were read 4 min ago, so no machine is started or stopped. It holds back 1 machine." }] } }));
console.log(scope(el, "scaler-stale") + " | other alerts: " + (scope(el, "scaler-alerts") || "none"));

// Switched off and the dry run started again: the server still has the decision from before. Not shown as of now.
({ el, store, server } = await mount("scalerboth"));
await press(el, "Switch off");
await press(el, "Start the dry run");
console.log("the old decision: " + scope(el, "scaler-state") + " | " + scope(el, "scaler-today"));
server.now = Date.now() + 60000;
await el.read();
console.log("a new one: " + scope(el, "scaler-state") + " | " + scope(el, "scaler-today"));
// Machines without a price come as ids, and are shown by name; one that left the list keeps its id.
({ el, store, server } = await mount("scalerboth", { status: { no_price: ["m-scaler-2"], not_recorded: ["m-scaler-3", "m-left"] } }));
console.log(scope(el, "scaler-notes"));`)
	want := strings.Join([]string{
		"the mock, off:  0 0 0 0 ",
		"Off | – not available Today, estimate | $100.00 Daily limit | 4 listed. No decision is made about them while this is off, so their state is not known here.",
		"Switch off, Turn on stops…, Turn on starts… | gates: ",
		"On · starts and stops · 3 machines on, at most 3 | $41.20 Today, estimate",
		"Off | – not available Today, estimate | 4 listed. No decision is made about them while this is off, so their state is not known here.",
		"last actions keep their names: 4",
		"Dry run · nothing is started or stopped | No decision yet · GitHub's list read TIME, 12s old | – not available Today, estimate | 4 listed. Their state is not known yet. | Switch off, Turn on stops…, Turn on starts…",
		"The waiting jobs were read 4 min ago, so no machine is started or stopped. It holds back 1 machine. | other alerts: none",
		"the old decision: Dry run · nothing is started or stopped | – not available Today, estimate",
		"a new one: Dry run · nothing is started or stopped · 3 machines on, at most 3 | $41.20 Today, estimate",
		"Without a price, so not in today's cost and never started: build-2. Hours are missing for build-3, m-left: today's cost may be too low.",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The state is read again: by the timer while the page is visible, when the
// page is looked at again, and it says so when a read fails. What another tab
// turned on shows up, with the off switch.
func TestScalerReadsAgain(t *testing.T) {
	t.Parallel()
	got := runConnectJS(t, scalerHarness+`
let visible;
document.addEventListener = (type, f) => { if (type === "visibilitychange") visible = f; };
document.removeEventListener = () => { visible = null; };
document.hidden = false;
let { el, store, server } = await mount("scaleroff", { everyMs: 30 });
console.log(scope(el, "scaler-state") + " | " + buttons(el));
// Another tab starts the dry run and turns stops on.
server.st.scaler = { ...server.st.scaler, mode: "dry_run", stop_enabled: true };
await until(() => store.st.scaler.stop_enabled);
console.log("by the timer: " + scope(el, "scaler-state") + " | " + buttons(el));
// Hidden: no reads. Visible again: one at once.
document.hidden = true;
await tick(40);
let n = server.reads;
await tick(80);
console.log("hidden: " + (server.reads - n) + " reads");
server.st.scaler = { ...server.st.scaler, start_enabled: true };
document.hidden = false;
visible();
await tick(5);
console.log("visible again: " + scope(el, "scaler-state"));
// Off the page: the timer ends.
el.stop();
document.body.kids = document.body.kids.filter(k => k !== el);
n = server.reads;
await tick(80);
console.log("stopped: " + (server.reads - n) + " reads");

// Reads fail after a good one: the age of what is shown, no alert of then, and the off switch stays.
({ el, store, server } = await mount("scalerlimit"));
console.log(scope(el, "scaler-state"));
server.read = async () => { throw new ApiError(502, "http_502", "Request failed (502)."); };
await el.read();
console.log(T(scope(el, "scaler-state")) + " | " + buttons(el));
// Loaded while off, and never read: not a bare "Off", and the switch is offered.
({ el, store, server } = await mount("scaleroff", { fail: new ApiError(0, "network", "Could not reach the server.") }));
console.log(T(scope(el, "scaler-state")) + " | " + buttons(el) + " | " + scope(el, "scaler-off-help"));
await press(el, "Switch off");
console.log("sent " + sent.splice(0).join(" "));

// A read that lands leaves the focus where it is: on a button, and in the dialog.
({ el, store, server } = await mount("scalerboth"));
const off = button(el, "Switch off");
off.focus();
await el.read();
console.log("same button, still focused: " + (document.activeElement === off && button(el, "Switch off") === off));
fire(button(el, "Turn off starts"), "click"); // nothing in the way: a change draws the buttons anew
await tick(20);
sent.splice(0);
await press(el, "Turn on starts…");
pwInput().focus();
server.st.scaler = { ...server.st.scaler, stop_enabled: false };
await el.read();
console.log("in the dialog: " + (document.activeElement === pwInput()) + " | behind it: " + scope(el, "scaler-state"));
fire(button(byId("confirm-password"), "Cancel"), "click");

// A change takes the old alerts and count with it until the next read.
({ el, store, server } = await mount("scalerlimit"));
const answer = server.read;
server.read = never;
await press(el, "Turn off starts");
console.log("after a change: " + scope(el, "scaler-state"));
server.read = answer;
await el.read();
console.log("read: " + scope(el, "scaler-state"));

// The daily limit is saved in the card below: the gate goes without a reload.
({ el, store, server } = await mount("scalerdry", { settings: { vm_limit: { usd_per_day: 0 } } }));
console.log(buttons(el) + " | " + scope(el, "scaler-gates"));
api.patchSettings = async () => ({ vm_prices: [], vm_limit: { usd_per_day: 50 } });
await store.costs({ vm_limit: { usd_per_day: 50 } });
console.log(buttons(el) + " | " + scope(el, "scaler-gates"));

// Reads that never answer, with the timer on: one at a time, each given up after its limit, and the card says so.
({ el, store, server } = await mount("scaleron", { everyMs: 20, readLimitMs: 50 }));
server.read = never;
let most = 0;
const watch = setInterval(() => { most = Math.max(most, server.open()); }, 5);
// The read at the mount, one that was given up, and the next: however long a loaded machine takes for it.
await until(() => server.reads >= 3);
clearInterval(watch);
console.log("reads hang: " + T(scope(el, "scaler-state")) + " | " + buttons(el) + " | open at once: " + most + " | more than one read: " + (server.reads > 2));
console.log("folded: " + T(scope(el, "scaler-age")));
// "Switch off" ends the read that is out before it sends, and sends at once.
let openThen = -1;
server.patch = (save => p => { openThen = server.open(); return save(p); })(server.patch);
sent.splice(0);
fire(button(el, "Switch off"), "click");
console.log("sent " + sent.splice(0).join(" ") + " | reads open then: " + openThen);
await tick(20);
el.stop();

// "Switched off." goes when a read finds it on again.
({ el, store, server } = await mount("scalerboth"));
await press(el, "Switch off");
console.log(said(el).slice(0, 13) + " | " + scope(el, "scaler-state"));
server.st.scaler = { ...server.st.scaler, mode: "dry_run", stop_enabled: true };
await el.read();
console.log("on again elsewhere: [" + said(el) + "] " + scope(el, "scaler-state") + " | " + buttons(el));`)
	want := strings.Join([]string{
		"Off | Start the dry run, Turn on stops… (disabled), Turn on starts… (disabled)",
		"by the timer: On · stops only | Switch off, Turn off stops, Turn on starts…",
		"hidden: 0 reads",
		"visible again: On · starts and stops",
		"stopped: 0 reads",
		"On · starts and stops · 3 machines on, at most 3 Jobs wait and no machine is started: the daily limit is reached. Raise it, or wait for 00:00 UTC.",
		"Not known now · last read TIME, now: On, starts and stops Can't read the state: Request failed (502). | Try again, Switch off, Turn off stops, Turn off starts",
		"Not known now · the page was loaded TIME, now: Off Can't reach the server. | Try again, Switch off, Start the dry run, Turn on stops… (disabled), Turn on starts… (disabled) | The state is not known now. This switches it off, whatever it is.",
		`sent {"scaler":{"mode":"off"}}`,
		"same button, still focused: true",
		"in the dialog: true | behind it: Dry run · nothing is started or stopped · 3 machines on, at most 3",
		"after a change: On · stops only",
		"read: On · stops only · 3 machines on, at most 3",
		"Switch off, Turn on stops… (disabled), Turn on starts… (disabled) | No daily limit is set.",
		"Switch off, Turn on stops…, Turn on starts… | ",
		"reads hang: Not known now · last read TIME, now: On, stops only Can't read the state: No answer in 0.05 seconds. | Try again, Switch off, Turn off stops, Turn on starts… | open at once: 1 | more than one read: true",
		"folded: Not known now. What follows is from TIME, now.",
		`sent {"scaler":{"mode":"off"}} | reads open then: 0`,
		"Switched off. | Off",
		"on again elsewhere: [] On · stops only | Switch off, Turn off stops, Turn on starts…",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// "Switch off" never hangs and is never out of reach: a request without an
// answer ends after its limit, a second click sends nothing more, a read on
// its way does not undo it, and an open password dialog can be closed.
func TestScalerSwitchOffAlwaysEnds(t *testing.T) {
	t.Parallel()
	got := runConnectJS(t, scalerHarness+`
let { el, store, server } = await mount("scalerboth", { offLimitMs: 40 });
const answer = server.read, save = server.patch;
// No answer at all, to nothing.
server.patch = never;
server.read = never;
button(el, "Switch off").focus();
fire(button(el, "Switch off"), "click");
fire(button(el, "Switch off"), "click"); // a second click on its heels
await tick(10);
console.log("two clicks: " + sent.splice(0).length + " sent | " + said(el) + " | " + buttons(el));
await waitFor(() => said(el).startsWith("No answer after"), "the switch-off timeout");
console.log(said(el));
console.log(T(scope(el, "scaler-state")) + " | " + buttons(el) + " | focus on the button: " + (document.activeElement === button(el, "Switch off")));
// The server is back: the same button works.
server.patch = save;
server.read = answer;
await press(el, "Switch off");
console.log(said(el) + " | " + scope(el, "scaler-state"));

// The answer comes after the limit: it is taken, and the state is read.
({ el, store, server } = await mount("scalerboth", { offLimitMs: 30 }));
let reply;
server.patch = p => new Promise(r => { reply = () => r(server.save(p)); });
fire(button(el, "Switch off"), "click");
await waitFor(() => said(el).startsWith("No answer after"), "the timeout before the late reply");
console.log("late: " + said(el).slice(0, 26) + " | " + T(scope(el, "scaler-state")));
reply();
await waitFor(() => said(el).startsWith("Switched off:"), "the state read after the late reply");
console.log("then: " + T(said(el)) + " | " + scope(el, "scaler-state") + " | " + buttons(el));

// A read was on its way when the button was pressed: its answer is dropped.
({ el, store, server } = await mount("scalerboth"));
const before = await server.read();
let land;
server.read = () => { server.read = answer2; return new Promise(r => { land = r; }); };
const answer2 = async () => ms.scalerStatus(server.st.scaler, "scalerboth", server.st.vm_limit, Date.parse("2026-01-02T22:00:00Z"), refuse);
const slow = el.read();
await press(el, "Switch off");
land(before);
await slow;
await tick(5);
console.log("an old read lands: " + scope(el, "scaler-state") + " | " + store.st.scaler.mode);

// The server says yes, but its mode is not off: not called switched off.
({ el, store, server } = await mount("scalerboth"));
server.patch = async () => ({ scaler: { ...server.st.scaler } });
await press(el, "Switch off");
console.log(said(el).slice(0, 78) + " | " + buttons(el));

// The password dialog waits for the server: it can be closed, and "Switch off" works.
({ el, store, server } = await mount("scaleron"));
const real = server.patch;
server.patch = p => (p.password ? never() : real(p));
await press(el, "Turn on starts…");
pwInput().value = "demo";
fire(byTag(byId("confirm-password"), "form"), "submit");
await tick(20);
const close = button(byId("confirm-password"), "Close");
console.log("while it waits: " + text(close) + (close.disabled ? " (disabled)" : "") + ", no Cancel: " + !button(byId("confirm-password"), "Cancel"));
fire(close, "click");
await tick(20);
console.log("dialog " + !!byId("confirm-password") + " | " + said(el) + " | " + T(scope(el, "scaler-state")));
sent.splice(0);
await press(el, "Switch off");
console.log("sent " + sent.splice(0).join(" ") + " | " + said(el).slice(0, 13) + " | " + scope(el, "scaler-state"));

// The dialog was closed, "Switch off" pressed, and then the server's late yes to "turn on" comes: no "Turned on" stays.
({ el, store, server } = await mount("scaleron"));
let yes;
server.patch = (save => p => (p.password ? new Promise(r => { yes = () => r({ scaler: { ...server.st.scaler, start_enabled: true } }); }) : save(p)))(server.patch);
await press(el, "Turn on starts…");
pwInput().value = "demo";
fire(byTag(byId("confirm-password"), "form"), "submit");
await tick(20);
fire(button(byId("confirm-password"), "Close"), "click");
await tick(20);
await press(el, "Switch off");
yes();
await tick(20);
console.log("a late yes: [" + said(el) + "] " + scope(el, "scaler-state") + " | " + buttons(el));`)
	want := strings.Join([]string{
		"two clicks: 1 sent | Switching off… | Switch off (disabled), Turn off stops, Turn off starts",
		`No answer after 0.04 seconds. Whether it is switched off is not known until the state is read again. Machines may still be started and stopped. Try again. If it keeps failing, run this on the dashboard machine: echo '{"mode":"off"}' | agentsmith server scaler set`,
		"Not known now · last read TIME, now: On, starts and stops | Switch off, Turn off stops, Turn off starts | focus on the button: true",
		"Switched off. Nothing new is started or stopped. What was already sent to Azure finishes. | Off",
		"late: No answer after 0.03 secon | Not known now · last read TIME, now: On, starts and stops",
		"then: Switched off: the state was read again at TIME. Nothing new is started or stopped. What was already sent to Azure finishes. | Off | Start the dry run, Turn on stops… (disabled), Turn on starts… (disabled)",
		"an old read lands: Off | off",
		"Not switched off: the server answered, but its mode is “dry_run”. Machines may | Switch off, Turn off stops, Turn off starts",
		"while it waits: Close, no Cancel: true",
		"dialog false | The server has not answered yet. Whether starts are on is not known until the state is read again. “Switch off” works meanwhile. | Not known now · last read TIME, now: On, stops only",
		`sent {"scaler":{"mode":"off"}} | Switched off. | Off`,
		"a late yes: [] Off | Start the dry run, Turn on stops… (disabled), Turn on starts… (disabled)",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// A change whose answer is lost is not called done or not done: the card
// says that it does not know, reads the state, and shows what is true.
func TestScalerLostAnswer(t *testing.T) {
	t.Parallel()
	got := runConnectJS(t, scalerHarness+`
const confirm = async pw => { pwInput().value = pw; fire(byTag(byId("confirm-password"), "form"), "submit"); await tick(20); };
const gateway = new ApiError(504, "http_504", "Request failed (504).");
// The server turned stops on, and a proxy lost the answer.
let { el, store, server } = await mount("scalerdry");
const answer = server.read;
server.patch = async p => { server.save(p); throw gateway; };
server.read = never;
await press(el, "Turn on stops…");
await confirm("demo");
console.log("dialog: " + text(find(byId("confirm-password"), n => n.attrs && n.attrs.role === "alert")));
console.log("behind it: " + T(scope(el, "scaler-state")) + " | " + buttons(el));
fire(button(byId("confirm-password"), "Cancel"), "click");
await tick(20);
console.log(said(el));
server.read = answer;
await el.read();
console.log(T(said(el)) + " | " + scope(el, "scaler-state") + " | " + buttons(el));

// The same for "Switch off": done on the server, lost on the way.
({ el, store, server } = await mount("scalerboth"));
server.patch = async p => { server.save(p); throw gateway; };
await press(el, "Switch off");
console.log(T(said(el)) + " | " + scope(el, "scaler-state"));
// Lost and not done: it says that too, with what to do.
({ el, store, server } = await mount("scalerboth"));
server.patch = async () => { throw gateway; };
await press(el, "Switch off");
console.log(T(said(el)) + " | " + buttons(el));
// And for a change without a password.
({ el, store, server } = await mount("scalerboth"));
server.patch = async p => { server.save(p); throw gateway; };
const hold = server.read;
server.read = never;
await press(el, "Turn off starts");
console.log(said(el) + " | " + T(scope(el, "scaler-state")));
server.read = hold;
await el.read();
console.log(T(said(el)));

// Every refusal is followed by a read, "changed" too: another admin was there.
({ el, store, server } = await mount("scalerdry"));
server.patch = async () => { server.st.scaler = { ...server.st.scaler, mode: "off" }; throw new ApiError(409, "scaler_changed", "The settings changed meanwhile. Look at them and try again."); };
let n = server.reads;
await press(el, "Turn on stops…");
await confirm("demo");
fire(button(byId("confirm-password"), "Cancel"), "click");
await tick(20);
console.log(said(el) + " | " + (server.reads - n) + " read | " + scope(el, "scaler-state"));
// A wrong password changed nothing: no read for it.
({ el, store, server } = await mount("scalerdry"));
n = server.reads;
await press(el, "Turn on stops…");
await confirm("wrong");
console.log("wrong password: " + (server.reads - n) + " reads");
fire(button(byId("confirm-password"), "Cancel"), "click");

// Too many attempts, then Cancel: it is said in the card, and the focus is on the button again.
({ el, store, server } = await mount("scalerdry"));
server.patch = async () => { throw new ApiError(429, "rate_limited", "Too many attempts."); };
await press(el, "Turn on stops…");
await confirm("demo");
fire(button(byId("confirm-password"), "Cancel"), "click");
await tick(20);
console.log(said(el) + " | focus on the button: " + (document.activeElement === button(el, "Turn on stops…")));`)
	want := strings.Join([]string{
		"dialog: Request failed (504). Whether stops are on is not known until the state is read again. Close this to see it.",
		"behind it: Not known now · last read TIME, now: Dry run, nothing is started or stopped | Switch off, Turn on stops…, Turn on starts…",
		"Request failed (504). Whether stops are on is not known until the state is read again.",
		"The state was read again at TIME: On, stops only. | On · stops only · 3 machines on, at most 3 | Switch off, Turn off stops, Turn on starts…",
		"Switched off: the state was read again at TIME. Nothing new is started or stopped. What was already sent to Azure finishes. | Off",
		`Not switched off: the state was read again at TIME and it is “On, starts and stops”. Machines may still be started and stopped. Try again. If it keeps failing, run this on the dashboard machine: echo '{"mode":"off"}' | agentsmith server scaler set | Switch off, Turn off stops, Turn off starts`,
		"Request failed (504). Whether it was saved is not known until the state is read again. | Not known now · last read TIME, now: On, starts and stops",
		"The state was read again at TIME: On, stops only.",
		"Not turned on: The settings changed meanwhile. Look at them and try again. | 1 read | Off",
		"wrong password: 0 reads",
		"Not turned on: too many attempts. Wait a few minutes and try again. | focus on the button: true",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The settings can't be loaded: the page still has the off switch and the
// command for it.
func TestScalerOffWithoutSettings(t *testing.T) {
	t.Parallel()
	got := runConnectJS(t, scalerHarness+`
const { scalerOffPanel } = await import("./js/scaler.js");
const { load, loadFailed } = await import("./js/pages/settings.js");
console.log("signed out: " + loadFailed({}, new ApiError(401, "unauthorized", "Sign in.")) + " | else: " + loadFailed({}, new ApiError(500, "internal", "internal error")).attrs.id + " | 404: " + loadFailed({}, new ApiError(404, "not_found", "Not found.")).attrs.id);
// The settings take long: the off switch is there meanwhile, and goes when they come.
const main = document.createElement("main");
let arrive;
api.settings = () => new Promise(r => { arrive = r; });
const loading = load({ main }, 20);
await waitFor(() => button(main, "Switch off"), "the switch while settings load");
console.log("slow: " + text(main).slice(0, 78));
arrive({ ok: true });
console.log("arrived: " + JSON.stringify(await loading) + " [" + text(main) + "]");
api.settings = async () => ({ ok: true });
await load({ main }, 20);
await tick(40);
console.log("fast: [" + text(main) + "]");
let el = scalerOffPanel({ offLimitMs: 30 });
document.body.append(el);
console.log(text(el));
api.patchSettings = async p => { sent.push(JSON.stringify(p)); return { scaler: { mode: "off" } }; };
await press(el, "Switch off");
console.log("sent " + sent.splice(0).join(" ") + " | " + said(el));
api.patchSettings = never;
fire(button(el, "Switch off"), "click");
await waitFor(() => said(el).startsWith("No answer after"), "the fallback switch-off timeout");
console.log(said(el).slice(0, 29) + " | " + buttons(el));

// The settings arrive while the stand-in panel's "Switch off" is out: the panel stays until that
// has ended, and the card that follows says how it went.
let settled, refuse503;
api.settings = () => new Promise(r => { settled = r; });
api.patchSettings = p => { sent.push(JSON.stringify(p)); return new Promise((_, no) => { refuse503 = () => no(new ApiError(503, "http_503", "Request failed (503).")); }); };
let back = false;
const slow = load({ main }, 20).then(() => { back = true; });
await waitFor(() => button(main, "Switch off"), "the switch while settings load");
await press(main, "Switch off");
settled({ ok: true });
await tick(20);
console.log("settings are there, switch-off still out: page waits " + !back + " | " + text(main).includes("Switching off…"));
refuse503();
await slow;
console.log("after it: [" + text(main) + "]");
const card = await mount("scaleron", { fail: new ApiError(0, "network", "Could not reach the server.") });
console.log(said(card.el));
const read = await mount("scaleron");
console.log("no second time: [" + said(read.el) + "]");`)
	want := strings.Join([]string{
		"signed out: null | else: scaler | 404: scaler",
		"slow: Start and stop machines Not known now · the settings are still loading Switch ",
		`arrived: {"ok":true} []`,
		"fast: []",
		`Start and stop machines Not known now · the settings can't be loaded Switch off This switches the start and stop of machines off, whatever its state is. No password. On the dashboard machine the same is: echo '{"mode":"off"}' | agentsmith server scaler set`,
		`sent {"scaler":{"mode":"off"}} | Switched off. Nothing new is started or stopped. What was already sent to Azure finishes.`,
		"No answer after 0.03 seconds. | Switch off",
		"settings are there, switch-off still out: page waits true | true",
		"after it: []",
		`Request failed (503). Whether it is switched off is not known until the state is read again. Machines may still be started and stopped. Try again. If it keeps failing, run this on the dashboard machine: echo '{"mode":"off"}' | agentsmith server scaler set`,
		"no second time: []",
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

func TestLastOnBudgetScenes(t *testing.T) {
	for scene, want := range map[string]string{"scalerbudget": "3 3 true", "scalerrecovered": "0 0 true"} {
		got := runJS(t, mockScenario(scene)+`
Date.now = () => Date.parse("2026-01-02T22:00:00Z");
globalThis.location = { search: "?mock=" + sessionStorage.getItem("agentsmith.mock") };
const { api } = await import("./js/api.js");
const a = (await api.overview("24h")).scaler_alerts || [], b = (await api.scaler()).alerts;
console.log(a.length, new Set(b.map(x => x.machine_id)).size, JSON.stringify(a) === JSON.stringify(b));`)
		if got != want {
			t.Errorf("%s: Overview, distinct machines, same alerts: %q, want %q", scene, got, want)
		}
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
for (const name of ["scaleroff", "scalerdry", "scaleron", "scalerboth", "scalerbudget", "scalerrecovered", "scalergate", "scalerlimit", "scalerremoved", "scalerstale", "scalerfail"]) {
  location.search = "?mock=" + name;
  const set = scalerSettings(mockMode());
  console.log(mockMode(), set.mode, set.stop_enabled, set.start_enabled, set.machines.length);
}`)
	want := strings.Join([]string{
		"scaleroff off false false 4",
		"scalerdry dry_run false false 4",
		"scaleron dry_run true false 4",
		"scalerboth dry_run true true 4",
		"scalerbudget dry_run true true 3",
		"scalerrecovered dry_run true true 3",
		"scalergate dry_run false false 4",
		"scalerlimit dry_run true true 4",
		"scalerremoved dry_run true true 4",
		"scalerstale dry_run true false 4",
		"scalerfail dry_run true true 4",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
