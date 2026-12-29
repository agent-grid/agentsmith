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
const say = what => console.log(what + ": " + [text(id("alarms-next")), text(id("alarms-said")), text(id("alarms-not-yet")).startsWith("No alarms are sent yet.") && /sign of life through a second service/.test(text(id("alarms-not-yet")))].join(" | "));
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
st = { available: true, missing: "check", bot: "fake_bot", group: "CI", last_check: { at: now, problem: "no_write" } };
await tick(3200);
say("found");
console.log("check: " + text(id("alarms-check")).replace(/.*: /, ""));
st = { ...st, missing: "test", last_check: { at: now, problem: "" } };
await open();
api.testAlarms = async () => (st = { ...st, last_failure: { at: now, problem: "wait" } });
fire(id("alarms-test"), "click"); await tick(5);
say("not confirmed");
api.testAlarms = async () => (st = { ...st, missing: "", last_failure: undefined, last_sent_at: now });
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
found: The group isn't confirmed. The last check below says why. | The group is “CI”. | true
check: Members may not write in this group. Allow it in the group's permissions.
not confirmed: Next: the test message. | Not confirmed. Telegram asked for a pause. Try again in a few minutes. | true
confirmed: The connection to Telegram works. No alarms are sent yet. | Telegram confirmed the message. Look in the group: did it arrive with sound? | true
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
const show = async (what, x) => {
  st = { available: true, missing: "check", bot: "fake_bot", group: "CI", last_sent_at: at, ...x };
  await open();
  const words = text(el), check = id("alarms-check");
  console.log(what + ": " + [words.includes("The bot is in"), words.includes("“CI” isn't confirmed."), words.includes("Last confirmed"), check ? check.attrs.class + " " + text(check) : "none"].join(" | "));
};
await show("fine", { missing: "", last_check: { at, problem: "" } });
await show("new token", {});
await show("removed", { last_check: { at, problem: "group" } });
await show("moved", { missing: "test", last_sent_at: undefined, last_check: { at, problem: "" }, moved_at: at, public: true });
console.log(text(id("alarms-moved")));
console.log(text(id("alarms-public")));
st = { available: true, missing: "group", bot: "fake_bot", setup: { link: "https://t.me/fake_bot?startgroup=ABCDEFGHIJKLMNOPQRSTUVWXYZ", expires_at: at, problem: "channel" } };
await open();
console.log(text(el).includes("until 09:05 UTC+5:30.") + " " + text(el).includes("That is a channel. The alarms need a group: open the link and choose one."));
`)
	want := `fine: true | false | true | gh-step-note Last check 09:05 UTC+5:30: the bot is in the group and may write.
new token: false | true | false | none
removed: false | true | false | msg err Last check 09:05 UTC+5:30: The bot isn't in the group any more, or may not write there. Add it to a group again.
moved: true | false | false | gh-step-note Last check 09:05 UTC+5:30: the bot is in the group and may write.
The group became a supergroup (09:05 UTC+5:30), so Telegram gave it a new ID. AgentSmith uses the new one.
This group is public: anyone can find it and read the alarms. Make it private in Telegram, or choose another group.
true true`
	if strings.TrimSpace(got) != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
