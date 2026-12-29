package web

import (
	"strings"
	"testing"
)

// Settings → Alarms names the next step, says that no alarms are sent yet, and
// keeps no token in the page (SPEC.md §3.11).
func TestAlarmsCard(t *testing.T) {
	t.Parallel()
	got := runConnectJS(t, confirmDOM+alarmsDOM+`
const now = new Date().toISOString();
st = { available: true, missing: "token" };
const sent = [];
await open();
const say = what => console.log(what + ": " + [text(id("alarms-next")), text(id("alarms-said")), /^(No alarms are sent yet|Alarms are off)\./.test(text(id("alarms-not-yet"))) && /second service comes in a later version/.test(text(id("alarms-not-yet")))].join(" | "));
say("start");
api.setAlarmToken = async t => { sent.push(t); throw new Error("Telegram doesn't know this token."); };
const paste = async () => { id("alarms-token").value = "FAKE"; fire(find(el, n => n.tag === "form"), "submit"); const left = id("alarms-token")?.value; await tick(5); return left; };
console.log("left in the field: " + JSON.stringify(await paste()) + " sent " + sent);
say("refused");
api.setAlarmToken = async () => (st = { available: true, missing: "group", bot: "fake_bot" });
await paste();
say("bot");
api.openAlarmGroup = async () => (st = { ...st, setup: { link: "https://t.me/fake_bot?startgroup=ABCDEFGHIJKLMNOPQRSTUVWXYZ", expires_at: now } });
fire(id("alarms-group"), "click");
await tick(5);
console.log("link: " + id("alarms-link").attrs.href + " or " + text(id("alarms-code")));
console.log("everyone: " + text(el).includes("Everyone in this group sees the alarms, with machine names."));
st = { available: true, missing: "check", bot: "fake_bot", group: "CI", group_at: now, last_check: { at: now, problem: "no_write" } };
await tick(3200);
say("found");
console.log("as success: " + id("alarms-said").className.includes("ok"));
console.log("check: " + text(id("alarms-check")).replace(/.*: /, ""));
st = { ...st, missing: "test", last_check: { at: now, problem: "" } };
await open();
api.testAlarms = async () => (st = { ...st, missing: "test", last_failure: { at: now, problem: "wait" } });
fire(id("alarms-test"), "click"); await tick(5);
say("not confirmed");
api.testAlarms = async () => (st = { ...st, missing: "enable", last_failure: undefined, last_sent_at: now });
fire(id("alarms-test"), "click"); await tick(5);
say("confirmed");
st = { available: false, missing: "token" };
const demo = alarmsCard(ctx);
await demo.loaded;
console.log("demo: " + text(demo.kids[1]));
`)
	want := `start: Next: the bot. |  | true
left in the field: "" sent FAKE
refused: Next: the bot. | Telegram doesn't know this token. | true
bot: Next: the group. | Telegram knows this token. The bot is @fake_bot. | true
link: https://t.me/fake_bot?startgroup=ABCDEFGHIJKLMNOPQRSTUVWXYZ or /start@fake_bot ABCDEFGHIJKLMNOPQRSTUVWXYZ
everyone: true
found: The group isn't confirmed. The last check below says why. | Found the group “CI”. | true
as success: false
check: Members may not write in this group. Allow it in the group's permissions.
not confirmed: The last message wasn't confirmed. | Telegram didn't confirm the message. | true
confirmed: Next: switch the alarms on. | Telegram confirmed the message. Look in the group: did it arrive with sound? | true
demo: A demo or development server sends nothing to Telegram.`
	if strings.TrimSpace(got) != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

const alarmsDOM = `
Node.prototype.contains = function (x) { return !!find(this, n => n === x); };
Node.prototype.querySelector = function (s) { return find(this, n => n !== this && n.attrs && "#" + n.attrs.id === s); };
Node.prototype.focus = function () { document.activeElement = this; };
const { alarmsCard } = await import("./js/alarms.js");
let st, el;
api.alarms = async () => st;
const id = x => find(el, n => n.attrs && n.attrs.id === x);
const open = async () => { el = alarmsCard(ctx); await el.loaded; };
`

// The token leaves the page once: in the body of a request to the page's own
// server. It is in no address, header, storage or element. Whether that
// connection is encrypted is up to how the dashboard is served.
func TestAlarmTokenOnlyToOwnServer(t *testing.T) {
	t.Parallel()
	got := runConnectJS(t, confirmDOM+alarmsDOM+`
const TOKEN = "1234567890:OBVIOUSLY-FAKE-TEST-TOKEN-0000", calls = [], stored = [];
for (const s of ["localStorage", "sessionStorage"]) globalThis[s] = { getItem: () => null, removeItem() {}, setItem(k, v) { stored.push(k + v); } };
globalThis.fetch = async (url, init) => { calls.push([url, init]); return { ok: true, status: 200, headers: new Map(), text: async () => JSON.stringify(st) }; };
api.setAlarmToken = (await import("./js/api.js?real")).api.setAlarmToken; // this harness's own client is the mock
st = { available: true, missing: "token" };
await open();
id("alarms-token").value = TOKEN;
st = { available: true, missing: "group", bot: "fake_bot" };
fire(find(el, n => n.tag === "form"), "submit");
await tick(20);
const has = x => JSON.stringify(x).includes(TOKEN), all = n => [text(n), n.value || "", { ...n.attrs }, ...(n.kids || []).map(all)];
const carry = calls.filter(has);
console.log(carry.map(([url, i]) => [i.method, url, i.credentials, i.body === JSON.stringify({ token: TOKEN }), has(i.headers)].join(" ")).join("; "));
console.log([calls.some(([url]) => has(String(url))), has(stored), has(all(el))].join());
`)
	if want := "PUT /api/ui/alarms/token same-origin true false\nfalse,false,false"; strings.TrimSpace(got) != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// What was confirmed shows as that only while the last check passed, and times
// are in the viewer's zone, with its name.
func TestAlarmsCardUnconfirmed(t *testing.T) {
	t.Parallel()
	got := runConnectJS(t, confirmDOM+alarmsDOM+`
process.env.TZ = "Asia/Kolkata";
const at = new Date(); at.setHours(9, 5, 0, 0);
Date.now = () => at.getTime() + 60000;
const show = async (what, x) => {
  st = { available: true, missing: "check", bot: "fake_bot", group: "CI", last_sent_at: at, ...x };
  await open();
  const words = text(el), check = id("alarms-check");
  console.log(what + ": " + [words.includes("The bot is in"), words.includes("“CI” isn't confirmed."), words.includes("Last confirmed"), check ? check.attrs.class + " " + text(check) : "none"].join(" | "));
};
await show("fine", { missing: "", last_check: { at, problem: "" } });
await show("new token", {});
await show("removed", { last_check: { at, problem: "group" } });
Date.now = () => at.getTime() + 31 * 60000;
await show("old", { missing: "", last_check: { at, problem: "" } });
Date.now = () => at.getTime() + 60000;
await show("moved", { missing: "test", last_sent_at: undefined, last_check: { at, problem: "" }, moved_at: at, public: true });
console.log(text(id("alarms-moved")));
console.log(text(id("alarms-public")));
st = { available: true, missing: "group", bot: "fake_bot", setup: { link: "https://t.me/fake_bot?startgroup=ABCDEFGHIJKLMNOPQRSTUVWXYZ", expires_at: at, problem: "busy" } };
await open();
console.log(text(el).includes("until 09:05 UTC+5:30.") + " " + text(el).includes("Another program reads this bot's messages."));
`)
	want := `fine: true | false | true | gh-step-note Last check 09:05 UTC+5:30: the bot is in the group and may write.
new token: false | true | false | none
removed: false | true | false | msg err Last check 09:05 UTC+5:30: The bot isn't in the group any more, or may not write there. Add it to a group again.
old: true | false | true | msg err Last check 09:05 UTC+5:30: the bot is in the group and may write. None since, though one is due every 10 minutes. Look at the server's log.
moved: true | false | false | gh-step-note Last check 09:05 UTC+5:30: the bot is in the group and may write.
The group became a supergroup (09:05 UTC+5:30), so Telegram gave it a new ID. AgentSmith uses the new one.
This group is public: anyone can find it and read the alarms. Make it private in Telegram, or choose another group.
true true`
	if strings.TrimSpace(got) != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// Nothing that failed or ended shows as well, also after a reload, and a link
// that ended never reports the old group as found.
func TestAlarmsCardProblems(t *testing.T) {
	t.Parallel()
	got := runConnectJS(t, confirmDOM+alarmsDOM+`
const at = new Date().toISOString(), ok = { at, problem: "" };
const done = () => find(el, n => n.tag === "ol").kids.map(li => (li.attrs.class.includes("done") ? "done" : "open")).join();
const show = async (what, x) => { st = { available: true, enabled: true, missing: "", bot: "fake_bot", group: "CI", last_sent_at: at, last_check: ok, ...x }; await open(); say(what); };
const say = what => console.log(what + ": " + [done(), text(id("alarms-next")), ...["alarms-refused", "alarms-untold", "alarms-ended"].map(x => id(x) && text(id(x)).replace(/^Last message .*, not/, "Last message, not")).filter(Boolean)].join(" | "));
await show("fine", {});
await show("token refused", { missing: "check", last_check: { at, problem: "token" } });
console.log("connected: " + text(el).includes("is connected"));
await show("later test failed", { missing: "test", last_failure: { at, problem: "refused" } });
await show("not checked", { missing: "check", last_check: undefined });
console.log("points to a check: " + text(el).includes("below says why") + " " + text(el).includes("once a pause that Telegram asked for is over"));
const link = { link: "https://t.me/fake_bot?startgroup=ABCDEFGHIJKLMNOPQRSTUVWXYZ", expires_at: at };
const first = { missing: "group", group: undefined, last_sent_at: undefined, last_check: undefined, enabled: false };
const ends = async (what, before, after) => {
  await show("link", { group_at: at, setup: link, ...before });
  st = { ...st, setup: undefined, ...after };
  await tick(3200);
  say(what);
  console.log("said: " + JSON.stringify(text(id("alarms-said"))) + (id("alarms-said").className.includes("ok") ? " as success " : " ") + text(id("alarms-group")));
};
for (const problem of ["expired", "channel", "seen", "unsaved"]) await ends(problem, first, { setup: { expires_at: at, problem } });
await ends("cut off", first, {});
await ends("expired, with a group", {}, { setup: { expires_at: at, problem: "expired" } });
await ends("cut off, with a group", {}, {});
await ends("found", {}, { group: "NEW", group_at: "2026-01-02T03:04:05Z" });
await show("days later", { setup: { expires_at: at, problem: "expired" } });
`)
	want := `fine: done,done,done,done | Alarms go to the group.
token refused: open,open,open,open | The group isn't confirmed. The last check below says why. | Telegram doesn't accept the token of @fake_bot any more. Paste a new one.
connected: false
later test failed: done,done,open,open | The last message wasn't confirmed. | Last message, not confirmed: Telegram refused the message, though the bot is in the group and may write. Try again later, or choose another group.
not checked: done,open,open,open | The group isn't confirmed yet.
points to a check: false true
link: done,open,open,open | Next: the group.
expired: done,open,open,open | Next: the group. | The link has expired. Make a new one.
said: "" New link
link: done,open,open,open | Next: the group.
channel: done,open,open,open | Next: the group. | The code was posted in a channel, where others can read it, so the link has ended. The alarms need a group: make a new link and choose one.
said: "" New link
link: done,open,open,open | Next: the group.
seen: done,open,open,open | Next: the group. | The code was posted in another place than the link puts it, so the link has ended. Make a new one.
said: "" New link
link: done,open,open,open | Next: the group.
unsaved: done,open,open,open | Next: the group. | The group was found, but the server couldn't save it. Make a new link.
said: "" New link
link: done,open,open,open | Next: the group.
cut off: done,open,open,open | Next: the group.
said: "The search for the group was cut off. Make a new link." Add to a group
link: done,open,done,done | Alarms go to the group.
expired, with a group: done,done,done,done | Alarms go to the group.
said: "The link has expired. Make a new one. The group is still “CI”." Choose another group
link: done,open,done,done | Alarms go to the group.
cut off, with a group: done,done,done,done | Alarms go to the group.
said: "The search for the group was cut off. Make a new link. The group is still “CI”." Choose another group
link: done,open,done,done | Alarms go to the group.
found: done,done,done,done | Alarms go to the group.
said: "Found the group “NEW”." as success Choose another group
days later: done,done,done,done | Alarms go to the group.`
	if strings.TrimSpace(got) != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// With a group, another token or group asks for the admin password first.
func TestAlarmsCardPassword(t *testing.T) {
	t.Parallel()
	got := runConnectJS(t, confirmDOM+alarmsDOM+`
const calls = [];
let refuse = null;
const answer = async (...a) => { if (refuse) throw refuse; calls.push(a.map(x => x ?? "-").join(" ")); return st; };
api.setAlarmToken = (t, p) => answer("token", t, p);
api.openAlarmGroup = p => answer("group", p);
const act = async () => {
  if (!id("alarms-token")) { fire(id("alarms-replace"), "click"); await tick(5); }
  id("alarms-token").value = "FAKE";
  fire(find(el, n => n.tag === "form"), "submit");
  await tick(5);
};
const confirm = async () => {
  const d = byId("confirm-password");
  console.log(d ? text(d).includes("Asked again so that nobody at a signed-in browser can send the alarms somewhere else.") : "no dialog");
  if (!d) return;
  pwInput().value = "PW";
  fire(byTag(d, "form"), "submit");
  await tick(5);
};
st = { available: true, missing: "token" };
await open(); await act(); await confirm();
st = { available: true, missing: "group", bot: "fake_bot" };
await open(); fire(id("alarms-group"), "click"); await tick(5); await confirm();
st = { available: true, missing: "", bot: "fake_bot", group: "CI", last_check: { at: new Date().toISOString(), problem: "" } };
await open(); await act(); await confirm();
await open();
id("alarms-group").listeners.click.forEach(f => f({ currentTarget: id("alarms-group"), preventDefault() {} }));
await tick(5); await confirm();
console.log(calls.join("; "));
await open(); await act();
for (const [code, words] of [["telegram_wait", "Telegram asked for a pause. Try again in 7 min."], ["rate_limited", "Too many attempts."]]) {
  refuse = Object.assign(new Error(words), { status: 429, code });
  await confirm();
  console.log(text(find(byId("confirm-password"), n => n.attrs && n.attrs.role === "alert")));
}
`)
	want := "no dialog\nno dialog\ntrue\ntrue\ntoken FAKE -; group -; token FAKE PW; group PW\ntrue\nTelegram asked for a pause. Try again in 7 min.\ntrue\nToo many attempts. Wait a few minutes and try again."
	if strings.TrimSpace(got) != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The switch: when it is offered, what the box says, the password to switch
// off, and names that a redraw doesn't take away.
func TestAlarmsCardSwitch(t *testing.T) {
	t.Parallel()
	got := runConnectJS(t, confirmDOM+alarmsDOM+`
const at = new Date().toISOString(), ok = { at, problem: "" }, calls = [];
const base = { available: true, bot: "fake_bot", group: "CI", last_sent_at: at, last_check: ok, open: 0, waiting: 0, machines: [{ id: "m_1", name: "build-1", short: "build-1", custom: false }] };
api.patchAlarms = async p => { calls.push(JSON.stringify(p)); return (st = { ...st, ...("enabled" in p ? { enabled: p.enabled, missing: p.enabled ? "" : "enable" } : {}) }); };
const box = what => console.log(what + ": " + text(id("alarms-not-yet")).split(" A sign")[0] + " | " + !!id("alarms-on") + " " + !!id("alarms-off"));
for (const [what, x] of Object.entries({ "no test": { missing: "test" }, ready: { missing: "enable" }, "on, no group": { enabled: true, missing: "check", last_check: { at, problem: "group" } }, "on, last failed": { enabled: true, missing: "test", last_failure: { at, problem: "unclear" }, waiting: 1, open: 1 } })) {
  st = { ...base, ...x };
  await open();
  box(what);
}
console.log(text(el).includes("1 open, 1 not confirmed yet: tried again every minute."));
st = { ...base, missing: "enable" };
await open();
console.log(text(el).includes("open already come as one message, but those about shutdown times come separately."));
id("alarms-name-m_1").value = "typed";
fire(id("alarms-on"), "click"); await tick(5);
box("switched on");
console.log("focus on " + document.activeElement.attrs.id + ", first look " + /The first look comes within a few minutes\./.test(text(el)));
console.log("still typed: " + id("alarms-name-m_1").value);
fire(find(id("alarms-names"), n => n.tag === "form"), "submit"); await tick(5);
console.log(text(id("alarms-names-said")));
fire(id("alarms-off"), "click"); await tick(5);
pwInput().value = "PW";
fire(byTag(byId("confirm-password"), "form"), "submit"); await tick(5);
box("switched off");
console.log("focus on " + document.activeElement.attrs.id);
console.log(calls.join(" "));
`)
	want := `no test: No alarms are sent yet. | false false
ready: Alarms are off. | true false
on, no group: Alarms are on, but can't be sent now. | false true
on, last failed: Alarms are on. | false true
true
true
switched on: Alarms are on. | false true
focus on alarms-off, first look true
still typed: typed
Saved.
switched off: Alarms are off. | true false
focus on alarms-on
{"enabled":true} {"names":{"m_1":"typed"}} {"enabled":false,"password":"PW"}`
	if strings.TrimSpace(got) != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// Alarms that may be missing show in red, in the box and in step 4, with the
// reason; so does a state that can't be read.
func TestAlarmsCardLate(t *testing.T) {
	t.Parallel()
	got := runConnectJS(t, confirmDOM+alarmsDOM+`
const at = new Date().toISOString(), ok = { at, problem: "" };
const show = async (what, x) => {
  st = { available: true, enabled: true, missing: "", bot: "fake_bot", group: "CI", last_sent_at: at, last_check: ok, last_look_at: at, open: 0, waiting: 0, ...x };
  await open();
  const last = find(el, n => n.tag === "ol").kids[3], [box, step] = [id("alarms-late"), id("alarms-late-step")];
  console.log(what + ": " + [last.attrs.class.includes("done") ? "done" : "open", box ? box.attrs.class + " " + text(box).replace(/ look was \d.*/, " look was X") : "-", !!step && text(step) === text(box), /Alarms go to the group/.test(text(el))].join(" | "));
};
await show("well", {});
for (const look_problem of ["alerts", "machines", "store", "none"]) await show(look_problem, { look_problem });
await show("never", { look_problem: "none", last_look_at: undefined });
await show("refused", { missing: "test", last_failure: { at, problem: "refused" } });
await show("off", { enabled: false, missing: "enable", look_problem: "store" });
await show("well", {});
const real = setTimeout, soon = [];
globalThis.setTimeout = (f, ms) => (ms > 1000 ? (soon.push(f), 0) : real(f, ms));
await open();
api.alarms = async () => { throw new Error("no"); };
await soon.pop()(); await tick(5);
console.log(id("alarms-said").className + " " + text(id("alarms-said")));
api.alarms = async () => st;
await soon.pop()(); await tick(5);
console.log(JSON.stringify(text(id("alarms-said"))));
`)
	want := `well: done | - | false | true
alerts: open | msg err Alarms may be missing. The server can't read its alerts. Its log says why. The last whole look was X | true | false
machines: open | msg err Alarms may be missing. The server can't read the alerts about starting and stopping machines. Its log says why. The others are sent. The last whole look was X | true | false
store: open | msg err Alarms may be missing. The server can't read or write its database, so it sends nothing. Its log says why. The last whole look was X | true | false
none: open | msg err Alarms may be missing. The server hasn't looked at its alerts. Restart it if this stays. The last whole look was X | true | false
never: open | msg err Alarms may be missing. The server hasn't looked at its alerts. Restart it if this stays. No look was whole yet. | true | false
refused: open | msg err The last message wasn't confirmed. Step 3 says why. | true | false
off: open | - | false | false
well: done | - | false | true
msg err The state of the alarms can't be read now, so what is shown here may be old.
""`
	if strings.TrimSpace(got) != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// Only the names that were changed here are sent, a removed machine is named and
// stops no other, and an empty field shows the name that is used then.
func TestAlarmsCardNames(t *testing.T) {
	t.Parallel()
	got := runConnectJS(t, confirmDOM+alarmsDOM+`
const m = (n, short) => ({ id: "m_" + n, name: "build-" + n + "-long", short: short || "build-" + n, default: "build-" + n, custom: !!short });
st = { available: true, missing: "token", machines: [m(1), m(2, "Two"), m(3)] };
const sent = [];
api.patchAlarms = async p => { sent.push(JSON.stringify(p)); return (st = { ...st, machines: [m(1, p.names.m_1), m(2, "By another tab")] }); };
await open();
console.log(["m_1", "m_2"].map(x => id("alarms-name-" + x).attrs.placeholder).join());
const save = async () => { fire(find(id("alarms-names"), n => n.tag === "form"), "submit"); await tick(5); console.log(id("alarms-names-said").className + ": " + text(id("alarms-names-said"))); };
await save();
id("alarms-name-m_1").value = "One";
id("alarms-name-m_3").value = "Three";
await save();
console.log(sent.join(" "));
console.log(id("alarms-name-m_2").value);
`)
	want := `build-1,build-2
msg: Nothing was changed.
msg err: Saved. Not saved, because the machine was removed: build-3-long.
{"names":{"m_1":"One","m_3":"Three"}}
By another tab`
	if strings.TrimSpace(got) != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
