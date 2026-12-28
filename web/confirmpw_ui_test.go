package web

import (
	"strings"
	"testing"
)

const waitForJS = `
async function waitFor(cond, what) {
  const deadline = performance.now() + 10000;
  while (!cond()) {
    if (performance.now() >= deadline) throw new Error("Timed out waiting for " + what);
    await new Promise(r => setTimeout(r, 10));
  }
}
`

// confirmDOM adds what the shared "Confirm it's you" dialog needs to the fake
// DOM: showModal and close (which fires the close listeners once), and a
// lookup by id from document.body.
const confirmDOM = waitForJS + `
globalThis.addEventListener = () => {}; globalThis.removeEventListener = () => {};
Node.prototype.showModal = function () { this.open = true; };
Node.prototype.close = function () { if (!this.open) return; this.open = false; (this.listeners.close || []).forEach(f => f()); };
globalThis.find = (n, pred) => pred(n) ? n : n.kids.map(k => find(k, pred)).find(Boolean);
globalThis.byId = id => find(document.body, n => n.attrs && n.attrs.id === id);
globalThis.byTag = (root, tag) => find(root, n => n.tag === tag);
globalThis.fire = (n, type) => (n.listeners[type] || []).forEach(f => f({ preventDefault() {}, type }));
globalThis.text = n => n.textContent.replace(/\s+/g, " ").trim();
globalThis.tick = ms => new Promise(r => setTimeout(r, ms));
globalThis.pwInput = () => find(byId("confirm-password"), n => n.attrs && n.attrs.type === "password");
globalThis.button = (root, label) => find(root, n => n.tag === "button" && text(n) === label);
`

// Create token: the form has no password field. Create opens the confirm
// dialog; a wrong password keeps it open, cleared, with the reset help and the
// form's values intact; Cancel goes back to the form as it was; the right
// password creates the token in one request.
func TestCreateTokenConfirmsPasswordInItsOwnDialog(t *testing.T) {
	t.Parallel()
	out := runConnectJS(t, confirmDOM+`
const { openCreate } = await import("./js/pages/connect.js");
const calls = [];
const real = api.createAPIToken;
api.createAPIToken = req => { calls.push(req.password); return real(req); };
const opener = document.createElement("button");
const d = openCreate(ctx, { url: "https://dash.example.com", opener });
console.log("FORM_PW:" + !!find(d, n => n.attrs && n.attrs.type === "password"));
byId("ca-name").value = "agent-1";
byId("ca-expiry").value = "30";
fire(byTag(d, "form"), "submit");
console.log("CONFIRM_OPEN:" + !!byId("confirm-password"));
console.log("CONFIRM_TEXT:" + text(byId("confirm-password")));

pwInput().value = "wrong";
fire(byTag(byId("confirm-password"), "form"), "submit");
const errEl = find(byId("confirm-password"), n => n.attrs && n.attrs.role === "alert");
await waitFor(() => text(errEl).includes("Wrong admin password"), "the wrong-password alert");
console.log("AFTER_WRONG_OPEN:" + !!byId("confirm-password") + ":pw=" + JSON.stringify(pwInput().value));
console.log("AFTER_WRONG_ERR:" + text(errEl));
console.log("KEPT:" + byId("ca-name").value + ":" + byId("ca-expiry").value);
const bad = find(errEl, n => n.classList.contains("cpw-bad")), hint = find(errEl, n => n.classList.contains("cpw-hint"));
console.log("STYLE:" + errEl.classList.contains("err") + ":" + text(bad) + ":" + text(hint).startsWith("Forgot it?"));

fire(button(byId("confirm-password"), "Cancel"), "click");
console.log("AFTER_CANCEL:" + !!byId("confirm-password") + ":" + !!byId("ca-dialog") + ":" + byId("ca-name").value + ":" + byId("ca-expiry").value);

fire(byTag(d, "form"), "submit");
pwInput().value = "right";
fire(byTag(byId("confirm-password"), "form"), "submit");
await waitFor(() => !byId("confirm-password") && text(d).includes("Shown once"), "the created token");
console.log("AFTER_RIGHT:" + !!byId("confirm-password") + ":" + text(d).includes("Shown once"));
console.log("CALLS:" + JSON.stringify(calls));
console.log("EVENTS:[" + events.join(",") + "]");
`)
	for _, want := range []string{
		"FORM_PW:false",
		"CONFIRM_OPEN:true",
		"Confirm it's you", "Admin password", "Create token",
		"Asked again so a signed-in browser alone cannot create a token.",
		`AFTER_WRONG_OPEN:true:pw=""`,
		"Wrong admin password. Forgot it? Run agentsmith server passwd on the dashboard host. That signs everyone out and revokes every API token.",
		"KEPT:agent-1:30",
		// Only "Wrong admin password." is red; the reset help is muted.
		"STYLE:false:Wrong admin password.:true",
		"AFTER_CANCEL:false:true:agent-1:30",
		"AFTER_RIGHT:false:true",
		`CALLS:["wrong","right"]`,
		"EVENTS:[]",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
}

// The shared dialog on its own: success calls the action once with the
// password and resolves with its result; other errors show in the dialog;
// Cancel resolves null without calling the action; an empty field asks for
// the password without a request.
func TestConfirmPasswordDialog(t *testing.T) {
	t.Parallel()
	out := runConnectJS(t, confirmDOM+`
const { confirmPassword } = await import("./js/confirmpw.js");
const { ApiError } = await import("./js/api.js");
const seen = [];
let p = confirmPassword({ confirmLabel: "Do it", why: "Because.", ctx, action: async pw => { seen.push(pw); return 42; } });
console.log("PAUSED:" + ctx.paused);
fire(byTag(byId("confirm-password"), "form"), "submit");
console.log("EMPTY:" + text(byId("confirm-password")).includes("Enter the admin password.") + ":" + seen.length);
pwInput().value = "s3cret";
fire(byTag(byId("confirm-password"), "form"), "submit");
console.log("RESULT:" + JSON.stringify(await p) + ":" + JSON.stringify(seen) + ":open=" + !!byId("confirm-password") + ":paused=" + ctx.paused);

let n = 0;
p = confirmPassword({ confirmLabel: "Do it", action: async () => { n++; throw new ApiError(409, "conflict", "Too many active tokens; revoke one first."); } });
pwInput().value = "s3cret";
fire(byTag(byId("confirm-password"), "form"), "submit");
await waitFor(() => text(byId("confirm-password")).includes("Too many active tokens"), "the token limit error");
console.log("OTHER:" + !!byId("confirm-password") + ":" + text(byId("confirm-password")).includes("Too many active tokens"));
fire(button(byId("confirm-password"), "Cancel"), "click");
console.log("CANCEL:" + JSON.stringify(await p) + ":" + n);

p = confirmPassword({ confirmLabel: "Do it", action: async () => { n++; } });
fire(byId("confirm-password"), "cancel");
console.log("ESC:" + JSON.stringify(await p) + ":" + n);
`)
	for _, want := range []string{
		"PAUSED:true",
		"EMPTY:true:0",
		`RESULT:{"value":42}:["s3cret"]:open=false:paused=undefined`,
		"OTHER:true:true",
		"CANCEL:null:1",
		"ESC:null:1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
}

// Forget the runner token uses the same dialog and sends the password with
// the DELETE itself.
func TestForgetTokenUsesConfirmDialog(t *testing.T) {
	t.Parallel()
	out := runConnectJS(t, confirmDOM+`
const { forgetTokenDialog } = await import("./js/pages/github.js");
const calls = [];
api.clearToken = async (kind, pw) => { calls.push([kind, pw]); return null; };
let reloaded = 0;
const c = { reload() { reloaded++; } };
const p = forgetTokenDialog(c, null);
console.log("TEXT:" + text(byId("confirm-password")));
pwInput().value = "s3cret";
fire(byTag(byId("confirm-password"), "form"), "submit");
await p;
console.log("CALLS:" + JSON.stringify(calls) + ":reloaded=" + reloaded);
`)
	for _, want := range []string{
		"Confirm it's you", "Forget token", "Add machine will ask for a token each time.",
		`CALLS:[["provision","s3cret"]]:reloaded=1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
}
