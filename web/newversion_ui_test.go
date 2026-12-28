package web

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

// newVersionJS is a tab that build-1 served, with its clock, its storage and
// the server it asks in the test's hands. at() moves the clock and runs what
// the page does every 90 seconds.
const newVersionJS = `import assert from "node:assert/strict";
` + fakeDOM + `
store.delete("agentsmith.mock");
const metas = { 'meta[name="agentsmith-build"]': Object.assign(new Node("meta"), { attrs: { content: "build-1" } }) };
const on = {};
document.querySelector = s => metas[s] || null;
document.addEventListener = (type, f) => (on[type] ||= []).push(f);
document.hidden = false;
const fire = (type, e = {}) => (on[type] || []).forEach(f => f(e));
let reloads = 0;
location.reload = () => { reloads++; };
let clock = 1_000_000;
Date.now = () => clock;
let every = 0, everyRun;
globalThis.setInterval = (f, ms) => { every = ms; everyRun = f; return 0; };
const realFetch = fetch;
globalThis.fetch = (path, init) => realFetch("%s" + path, init);
const serve = what => realFetch("%s/now/" + what);
const events = [];
globalThis.dispatchEvent = e => events.push(e.type);
const field = (tagName, type, value = "") => Object.assign(new Node(tagName), { tagName, type, value });
const { api } = await import("./js/api.js");
const { watchBuild, buildLabel } = await import("./js/newversion.js");
// The listener doesn't return check()'s promise. By the time fire returns,
// check() is already awaiting the build promise, so it handles the answer first.
const fireVisibilityChange = () => {
  const build = api.build;
  let request;
  api.build = () => { request = build(); return request; };
  try { fire("visibilitychange"); } finally { api.build = build; }
  return request;
};
let check;
// tab starts a page, with its bar where says() reads it.
const tab = opts => { const b = watchBuild(opts); document.body.kids = []; document.body.appendChild(b.bar); check = b.check; };
tab();
const at = ms => { clock += ms; return check(); };
const flat = n => n.textContent.replace(/\s+/g, " ").trim();
const says = () => flat(document.body);
const eq = (what, got, want) => { if (got !== want) { console.log(what + ": got " + JSON.stringify(got) + ", want " + JSON.stringify(want)); process.exit(1); } };
const BAR = "New version: reload Reload";
`

// runNewVersionJS runs a check of the tab against a fake server. Its first
// answer is build-1; serve() sets the next ones: a build, "401", "500" or
// "html".
func runNewVersionJS(t *testing.T, src string) {
	t.Helper()
	now := "build-1"
	srv := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if what, ok := strings.CutPrefix(r.URL.Path, "/now/"); ok {
			now = what
			return
		}
		if r.URL.Path != "/api/ui/me" {
			t.Errorf("the check asked %s", r.URL.Path)
		}
		switch now {
		case "401":
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"error":{"code":"unauthorized","message":"Sign in."}}`)
		case "500":
			w.WriteHeader(http.StatusInternalServerError)
		case "html":
			fmt.Fprint(w, "<!doctype html><p>Starting</p>")
		default:
			fmt.Fprintf(w, `{"authenticated":true,"version":%q}`, now)
		}
	}))
	if out := runJS(t, fmt.Sprintf(newVersionJS, srv.URL, srv.URL)+src+"\nconsole.log('ok');"); out != "ok" {
		t.Fatal(out)
	}
}

func TestNewVersionSameBuild(t *testing.T) {
	t.Parallel()
	runNewVersionJS(t, `
eq("every", every, 90_000);
await at(90_000);
document.hidden = true;
await at(600_000);
eq("reloads", reloads, 0);
eq("bar", says(), "");`)
}

func TestNewVersionReloadsUnusedTab(t *testing.T) {
	t.Parallel()
	runNewVersionJS(t, `
await serve("build-2");
document.hidden = true;
await at(1000);
eq("hidden: reloads", reloads, 1);
// The next build finds the tab visible, and used until just now.
await serve("build-3");
document.hidden = false;
fire("keydown");
await at(119_999);
eq("in use: reloads", reloads, 1);
eq("in use: bar", says(), BAR);
await at(1);
eq("idle: reloads", reloads, 2);
// A pointer that the page moved under is not somebody at the mouse.
await serve("build-4");
fire("pointermove", { screenX: 5, screenY: 5 });
clock += 120_000;
fire("pointermove", { screenX: 5, screenY: 5 });
await at(0);
eq("still pointer: reloads", reloads, 3);`)
}

// Leaving the tab with the bar up reloads it, but only once the server has
// answered again.
func TestNewVersionReloadsOnLeavingTab(t *testing.T) {
	t.Parallel()
	runNewVersionJS(t, waitForJS+`
await serve("build-2");
fire("keydown");
await at(0);
eq("bar", says(), BAR);
await serve("500");
document.hidden = true;
await assert.rejects(fireVisibilityChange(), { status: 500 });
await new Promise(r => setTimeout(r, 300));
eq("server down: reloads", reloads, 0);
await serve("build-2");
fire("visibilitychange");
await waitFor(() => reloads, "the hidden tab to reload");
await new Promise(r => setTimeout(r, 300));
eq("reloads", reloads, 1);`)
}

func TestNewVersionKeepsWork(t *testing.T) {
	t.Parallel()
	runNewVersionJS(t, `
await serve("build-2");
document.hidden = true;
const never = async what => {
  await at(600_000);
  eq(what + ": reloads", reloads, 0);
  eq(what + ": bar", says(), BAR);
};
for (const el of [field("INPUT", "text"), field("INPUT", "password"), field("TEXTAREA", "textarea"), field("SELECT", "select-one")]) {
  document.activeElement = el;
  await never("focus in " + el.type);
}
document.activeElement = null;
metas["dialog[open]"] = new Node("dialog");
await never("dialog");
delete metas["dialog[open]"];
// Typed, and the focus moved on.
const el = field("INPUT", "text", "120");
fire("focusin", { target: el });
el.value = "300";
fire("input", { target: el });
await never("unsaved input");
el.value = "120"; // put back
await at(0);
eq("no unsaved input: reloads", reloads, 1);`)
}

// Something the page holds its refresh back for counts like a dialog, and a
// field that has left the page no longer counts.
func TestNewVersionPausedPageAndGoneField(t *testing.T) {
	t.Parallel()
	runNewVersionJS(t, `
let paused = true;
tab({ paused: () => paused });
await serve("build-2");
document.hidden = true;
await at(0);
eq("paused: reloads", reloads, 0);
eq("paused: bar", says(), BAR);
paused = false;
const el = field("INPUT", "checkbox");
el.checked = false;
fire("focusin", { target: el });
el.checked = true;
fire("change", { target: el });
await at(0);
eq("ticked: reloads", reloads, 0);
Object.defineProperty(el, "isConnected", { value: false });
await at(0);
eq("gone: reloads", reloads, 1);`)
}

func TestNewVersionFailedCheck(t *testing.T) {
	t.Parallel()
	runNewVersionJS(t, `
document.hidden = true;
for (const what of ["401", "500", "html"]) {
  await serve(what);
  await at(600_000);
}
const answering = globalThis.fetch;
globalThis.fetch = async () => { throw new TypeError("network"); };
await at(600_000);
eq("reloads", reloads, 0);
eq("bar", says(), "");
eq("sent to login", events.join(), "");
// The next check asks again.
globalThis.fetch = answering;
await serve("build-2");
await at(90_000);
eq("after: reloads", reloads, 1);`)
}

func TestNewVersionNoReloadLoop(t *testing.T) {
	t.Parallel()
	runNewVersionJS(t, `
await serve("build-2");
document.hidden = true;
await at(0);
eq("first: reloads", reloads, 1);
// The tab is back, and is still served by build-1.
tab();
await at(600_000);
eq("after: reloads", reloads, 1);
eq("after: bar", says(), BAR);
// Rolled back: nothing to say.
await serve("build-1");
await at(90_000);
eq("rolled back: bar", says(), "");
// A tab that can't remember its reload does not start one.
sessionStorage.setItem = () => { throw new Error("no storage"); };
await serve("build-3");
await at(90_000);
eq("no storage: reloads", reloads, 1);
eq("no storage: bar", says(), BAR);`)
}

// The server restarts under a check: that one is refused, the next is answered
// by the new build, and others come while it is on its way or while the page
// reloads. All of it is one reload, or one bar.
func TestNewVersionRestartUnderCheck(t *testing.T) {
	t.Parallel()
	for _, hidden := range []bool{true, false} {
		runNewVersionJS(t, fmt.Sprintf(`
const hidden = %t;
document.hidden = hidden;
const answering = globalThis.fetch;
let refuse, asked = 0;
globalThis.fetch = () => { asked++; return new Promise((_, no) => { refuse = () => no(new TypeError("fetch failed")); }); };
const first = check();
fire("visibilitychange");
eq("asked while one is on its way", asked, 1);
await serve("build-2");
refuse();
await first;
eq("refused: reloads", reloads, 0);
eq("refused: bar", says(), "");
globalThis.fetch = (...a) => { asked++; return answering(...a); };
fire("keydown");
const second = check();
fire("visibilitychange");
await Promise.all([second, check()]);
eq("asked", asked, 2);
const request = fireVisibilityChange();
eq("the event asked", !!request, !hidden);
await Promise.all([request, check()]);
await new Promise(r => setTimeout(r, 300));
eq("reloads", reloads, hidden ? 1 : 0);
eq("bar", says(), hidden ? "" : BAR);
eq("bars", document.body.kids.filter(n => n.classList.contains("banner")).length, hidden ? 0 : 1);`, hidden))
	}
}

// A deploy between loading the page and the first check: the first answer is
// already the new build, and is not taken for the build of this page.
func TestNewVersionDeployBeforeFirstCheck(t *testing.T) {
	t.Parallel()
	runNewVersionJS(t, `
await serve("build-2");
fire("keydown");
await at(0);
eq("in use: bar", says(), BAR);
document.hidden = true;
await at(0);
eq("hidden: reloads", reloads, 1);`)
}

// The real router: a page change is a full reload once a newer build is known,
// but not a change of filters, nor with unsaved input or an open dialog.
func TestNewVersionReloadsOnPageChange(t *testing.T) {
	t.Parallel()
	runNewVersionJS(t, `
Node.prototype.removeChild = function (n) { n.remove(); };
Object.defineProperty(Node.prototype, "parentNode", { get() { return this.parent; } });
const app = new Node("div");
document.getElementById = () => app;
document.querySelectorAll = () => [];
globalThis.matchMedia = () => ({ matches: false, addEventListener() {} });
globalThis.localStorage = sessionStorage;
let hashchange;
globalThis.addEventListener = (type, f) => { if (type === "hashchange") hashchange = f; };
location.hash = "#/none-1";
await import("./js/app.js");
const go = hash => { location.hash = hash; hashchange(); };
const known = async () => { fire("keydown"); await everyRun(); };
await known();
go("#/none-2");
eq("same build: reloads", reloads, 0);
await serve("build-2");
await known();
eq("in use: reloads", reloads, 0);
go("#/none-2?window=7d");
eq("filter: reloads", reloads, 0);
const el = field("INPUT", "text", "120");
fire("focusin", { target: el });
el.value = "300";
fire("input", { target: el });
go("#/none-3");
eq("unsaved input: reloads", reloads, 0);
el.value = "120";
metas["dialog[open]"] = new Node("dialog");
go("#/none-4");
eq("dialog: reloads", reloads, 0);
delete metas["dialog[open]"];
const [, col] = app.kids[0].kids, [bar, before] = col.kids;
eq("bar above the page", flat(bar), BAR);
go("#/none-5");
eq("page change: reloads", reloads, 1);
eq("the old build drew the next page", col.kids[1] === before, true);
go("#/none-6");
eq("once per build: reloads", reloads, 1);
eq("the page is drawn", col.kids[1] === before, false);
eq("the bar stayed", app.kids[0].kids[1].kids[0] === bar, true);`)
}

func TestNewVersionBuildLabel(t *testing.T) {
	t.Parallel()
	runNewVersionJS(t, `
for (const [version, want] of [["v0.4.0-12-g5563f2e", "5563f2e"], ["5563f2e", "5563f2e"], ["v0.4.0", "v0.4.0"], ["v0.4.0-1-g5563f2e-dirty", "5563f2e-dirty"], ["0.0.0-dev", "0.0.0-dev"]]) {
  eq(version, buildLabel(version), want);
}`)
}

// ?mock=newversion shows the bar beside the page, whose foot names the build.
func TestNewVersionMock(t *testing.T) {
	t.Parallel()
	out := runJS(t, fakeDOM+`
store.set("agentsmith.mock", "newversion");
const app = new Node("div");
document.getElementById = () => app;
document.querySelector = () => null;
document.querySelectorAll = () => [];
location.hash = "#/no-such-page";
globalThis.addEventListener = () => {};
globalThis.matchMedia = () => ({ matches: false, addEventListener() {} });
globalThis.localStorage = sessionStorage;
await import("./js/app.js");
const flat = n => n.textContent.replace(/\s+/g, " ").trim();
const [side, col] = app.kids[0].kids;
console.log(flat(col.kids[0]));
console.log(flat(side));
process.exit(0);`)
	bar, side, _ := strings.Cut(out, "\n")
	if bar != "New version: reload Reload" || !strings.Contains(side, "Build v0.4.0") {
		t.Fatalf("bar %q, sidebar %q", bar, side)
	}
}
