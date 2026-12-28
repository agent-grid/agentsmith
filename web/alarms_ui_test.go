package web

import (
	"strings"
	"testing"
)

// Settings → Alarms names the next step, says that no alarms are sent yet, and
// keeps no token in the page (SPEC.md §3.11).
func TestAlarmsCard(t *testing.T) {
	t.Parallel()
	got := runConnectJS(t, confirmDOM+`
Node.prototype.contains = function (x) { return !!find(this, n => n === x); };
Node.prototype.querySelector = function (s) { return find(this, n => n !== this && n.attrs && "#" + n.attrs.id === s); };
Node.prototype.focus = function () { document.activeElement = this; };
const { alarmsCard } = await import("./js/alarms.js");
const now = new Date().toISOString();
let st = { available: true, missing: "token" }, sent = [];
api.alarms = async () => st;
const el = alarmsCard(ctx), id = x => find(el, n => n.attrs && n.attrs.id === x);
await el.loaded;
const say = what => console.log(what + ": " + [text(id("alarms-next")), text(id("alarms-said")), text(id("alarms-not-yet")).startsWith("No alarms are sent yet.")].join(" | "));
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
console.log("link: " + id("alarms-link").attrs.href);
st = { available: true, missing: "test", bot: "fake_bot", group: "CI", last_check: { at: now, problem: "no_write" } };
await tick(3200);
say("found");
console.log("check: " + text(id("alarms-check")).replace(/.*: /, ""));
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
link: https://t.me/fake_bot?startgroup=ABCDEFGHIJKLMNOPQRSTUVWXYZ
found: Next: the test message. | The group is “CI”. | true
check: Members may not write in this group. Allow it in the group's permissions.
not confirmed: Next: the test message. | Not confirmed. Telegram asked for a pause. Try again in a few minutes. | true
confirmed: Telegram is set up. | Telegram confirmed the message. Look in the group: did it arrive with sound? | true
demo: A demo or development server sends nothing to Telegram.`
	if strings.TrimSpace(got) != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
