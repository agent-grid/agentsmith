package web

import (
	"strings"
	"testing"
)

// A maintenance warning and every emergency release need independent dismissals,
// even when both releases have the same timestamp and refer to the same machine.
func TestExclusionDismissal(t *testing.T) {
	got := runJS(t, cardHarness+`
const local = new Map();
globalThis.localStorage = { getItem: k => local.get(k), setItem: (k, v) => local.set(k, v), removeItem: k => local.delete(k) };
const ctx = { query: new URLSearchParams("window=24h"), params: {}, reload() {}, repaint() {}, setQuery() {} };
const d = await ov.load(ctx);
const a = { code: "hands_off", severity: "warning", machine_id: "m1", machine: "build-1", text: "Set aside" };
const first = { ...a, event_id: "first", since: "2026-01-02T00:00:00Z", text: "Emergency release" };
const second = { ...first, event_id: "second" };
const key = "warnings:dismiss:scaler:hands_off:m1";
function visible(alerts) {
  ctx.main = new Node("main");
  d.ov.scaler_alerts = alerts;
  ov.view(ctx, d);
  const buttons = [];
  walk(ctx.main, n => { if (n.attrs?.["data-key"]?.startsWith(key)) buttons.push(n); });
  console.log(buttons.map(b => b.attrs["data-key"].slice(key.length) || "ordinary").join(",") || "none");
  return buttons[0];
}
visible([a]).listeners.click[0]();
visible([a, first])?.listeners.click[0]();
visible([first, a]);
visible([second, first, a]);
visible([a, second, first]);
process.exit(0);`)
	if got != "ordinary\n:first\nnone\n:second\n:second" {
		t.Errorf("dismissals crossed between exclusions: %q", got)
	}
}

func TestLastOnBudgetDismissal(t *testing.T) {
	got := runJS(t, cardHarness+`
const local = new Map();
globalThis.localStorage = { getItem: k => local.get(k), setItem: (k, v) => local.set(k, v), removeItem: k => local.delete(k) };
const ctx = { query: new URLSearchParams("window=24h"), params: {}, reload() {}, repaint() {}, setQuery() {} };
const d = await ov.load(ctx);
const a = { code: "last_on_budget", severity: "warning", machine_id: "m1", machine: "build-1", text: "test",
  requires: "acme/web: linux", usd_per_hour: 0.125, day_start: "2026-01-02T00:00:00Z" };
function show(alerts) {
  ctx.main = new Node("main");
  d.ov.scaler_alerts = alerts;
  ov.view(ctx, d);
  let button;
  walk(ctx.main, n => { if (n.attrs?.["data-key"] === "warnings:dismiss:scaler:last_on_budget:m1") button = n; });
  return button;
}
for (const change of [{}, { requires: "acme/web: other" }, { usd_per_hour: 0.126 }, { day_start: "2026-01-03T00:00:00Z" }]) {
  local.clear();
  show([a]).listeners.click[0]();
  show([]); // short gap between decisions, including across midnight
  console.log(show([{ ...a, ...change }]) ? "visible" : "dismissed");
}
process.exit(0);`)
	if got != "dismissed\nvisible\nvisible\nvisible" {
		t.Errorf("same, new requirement, price, UTC day: %q", got)
	}
}

// Each job that GitHub gave up on has a row of its own, with its repository and
// a link to the job, though it is about no machine.
func TestJobNotTakenWarning(t *testing.T) {
	got := runJS(t, cardHarness+`
const local = new Map();
globalThis.localStorage = { getItem: k => local.get(k), setItem: (k, v) => local.set(k, v), removeItem: k => local.delete(k) };
const ctx = { query: new URLSearchParams("window=24h"), params: {}, reload() {}, repaint() {}, setQuery() {} };
const d = await ov.load(ctx);
const a = id => ({ code: "job_not_taken", severity: "critical", event_id: String(id), job_id: id, repo: "acme/web", since: new Date(Date.now() - 300000).toISOString(), text: "test" });
const key = "warnings:dismiss:scaler:job_not_taken::";
function show() {
  ctx.main = new Node("main");
  d.ov.scaler_alerts = [a(41), a(42)];
  ov.view(ctx, d);
  const buttons = [], links = [];
  walk(ctx.main, n => {
    if (n.attrs?.["data-key"]?.startsWith(key)) buttons.push(n);
    if (/^#\/jobs\/\d+$/.test(n.attrs?.href || "")) links.push(n.attrs.href + " " + n.textContent.trim());
  });
  const text = ctx.main.textContent.replace(/\s+/g, " ");
  console.log(buttons.map(b => b.attrs["data-key"].slice(key.length)).join(","), links.filter(l => /View job$/.test(l)).join(","),
    text.includes("GitHub gave up on a job: no runner took it"), /acme\/web · 5m \d\ds ago/.test(text));
  return buttons;
}
show()[0].listeners.click[0]();
show();
process.exit(0);`)
	if got != "41,42 #/jobs/41 View job,#/jobs/42 View job true true\n42 #/jobs/42 View job true true" {
		t.Errorf("rows, links, words, repository and time: %q", got)
	}
}

// Without the permission the Overview says that it can't tell, instead of
// looking as if there was no such job.
func TestJobNotTakenRefusedWarning(t *testing.T) {
	got := runJS(t, cardHarness+`
const ctx = { query: new URLSearchParams("window=24h"), params: {}, reload() {}, repaint() {}, setQuery() {} };
const d = await ov.load(ctx);
for (const g of [{}, { checks_refused: true, source: "app", checks_unread: 1 }, { checks_refused: true, source: "app_token" }, { checks_refused: true, source: "poll_token" }]) {
  const old = d.ov.github;
  d.ov.github = { ...old, configured: true, ...g };
  ctx.main = new Node("main");
  ov.view(ctx, d);
  d.ov.github = old;
  console.log(ctx.main.textContent.match(/Can't tell when GitHub gives up on a job: (the GitHub App needs Checks: read|GitHub doesn't let the stored token read checks)/)?.[0] || "none", ctx.main.textContent.includes("1 job not checked"));
}
process.exit(0);`)
	const text = "Can't tell when GitHub gives up on a job: "
	if got != "none false\n"+text+"the GitHub App needs Checks: read true\n"+text+"the GitHub App needs Checks: read false\n"+text+"GitHub doesn't let the stored token read checks false" {
		t.Errorf("%q", got)
	}
}

// A dismissed alert about several machines shows again when another joins.
func TestGuardAlertDismissal(t *testing.T) {
	got := runJS(t, cardHarness+`
const local = new Map();
globalThis.localStorage = { getItem: k => local.get(k), setItem: (k, v) => local.set(k, v), removeItem: k => local.delete(k) };
const ctx = { query: new URLSearchParams("window=24h"), params: {}, reload() {}, repaint() {}, setQuery() {} };
const d = await ov.load(ctx);
const a = { code: "guard_ends", severity: "critical", since: "2026-01-02T12:00:00Z", text: "Azure turns off 2 machines, from 13:00 UTC on",
  machines: [{ id: "m1", name: "build-1" }, { id: "m2", name: "build-2" }] };
let text;
function show(alert) {
  ctx.main = new Node("main");
  d.ov.scaler_alerts = [alert];
  ov.view(ctx, d);
  text = ctx.main.textContent.replace(/\s+/g, " ");
  let button;
  walk(ctx.main, n => { if (n.attrs?.["data-key"] === "warnings:dismiss:scaler:guard_ends:") button = n; });
  return button;
}
show(a).listeners.click[0]();
console.log(show(a) ? "visible" : "dismissed");
console.log(show({ ...a, text: a.text + " Last read at 12:50 UTC.", machines: [...a.machines].reverse() }) ? "visible" : "dismissed");
console.log(show({ ...a, machines: [...a.machines, { id: "m3", name: "build-3" }] }) ? "visible" : "dismissed");
console.log(show({ ...a, since: "2026-01-02T15:00:00Z" }) ? "visible" : "dismissed");
console.log(text.includes("Several machines to be turned off by Azure soon"));
show({ ...a, due_at: new Date(Date.now() - 60000).toISOString() });
console.log(text.includes("Several machines turned off by Azure, or due to be"), text.includes("Azure soon"));
process.exit(0);`)
	if got != "dismissed\ndismissed\nvisible\nvisible\ntrue\ntrue false" {
		t.Errorf("same, another text, another machine, the next outage, words: %q", got)
	}
}

// The Overview Warnings section (SPEC.md §7): a count and severity summary,
// per-row dismissal kept in localStorage by key and signature across
// refreshes, a changed row (worse severity) shows again, a row gone for two
// minutes is forgotten so a recurrence shows again, a short absence keeps
// the dismissal, sticky rows can't be dismissed, and dismissed rows can be
// shown and restored.
func TestWarningsSection(t *testing.T) {
	t.Parallel()
	got := runJS(t, fakeDOM+`
const local = new Map();
globalThis.localStorage = { getItem: k => local.get(k) ?? null, setItem: (k, v) => local.set(k, String(v)), removeItem: k => local.delete(k) };
const w = await import("./js/warnings.js");
const all = n => [n, ...(n.kids || []).flatMap(all)];
const byKey = (root, k) => all(root).find(n => n.attrs && n.attrs["data-key"] === k);
const rows = root => all(root).filter(n => n.classList && n.classList.contains("attention-item") && !n.classList.contains("dismissed")).map(n => n.attrs["data-scope"]);
const gone = root => all(root).filter(n => n.classList && n.classList.contains("dismissed")).map(n => n.attrs["data-scope"]);
const head = root => all(root).find(n => n.classList && n.classList.contains("warnings-head")).textContent.replace(/\s+/g, " ").trim();
const click = n => n.listeners.click[0]();
let paints = 0;
const repaint = () => { paints++; };
const items = (over = {}) => [
  { key: "exposed:acme/web", kind: "fail", what: "acme/web is public", sticky: true },
  { key: "queue:acme/web:self-hosted,linux", kind: "warn", what: "22 jobs waiting", meta: "Oldest 12m" },
  { key: "agent-drift", sig: "warn:1:0", kind: "warn", what: "1 agent behind server" },
  { key: "github-sync-error", kind: "fail", what: "GitHub sync failing" },
  ...(over.extra || []),
].map(it => ({ ...it, ...(over[it.key] || {}) }));
let t = 1_000_000;
let focused = null;
Node.prototype.focus = function () { focused = this.attrs["data-key"]; };
const tick = () => new Promise(r => setTimeout(r, 0));

let s = w.section(items(), { repaint, now: t });
console.log("head: " + head(s));
console.log("rows: " + rows(s).join(","));
console.log("sticky has no dismiss: " + !byKey(s, "warnings:dismiss:exposed:acme/web"));
console.log("dismiss label: " + byKey(s, "warnings:dismiss:github-sync-error").attrs["aria-label"]);

click(byKey(s, "warnings:dismiss:github-sync-error"));
console.log("stored: " + Object.keys(JSON.parse(local.get(w.STORE_KEY)).dismissed).join(","));
s = w.section(items(), { repaint, now: t += 10e3 });
await tick();
console.log("after dismiss: " + head(s) + " | " + rows(s).join(","));
console.log("focus after dismiss: " + focused);

// The next poll changes the meta and the count text: still dismissed.
click(byKey(s, "warnings:dismiss:queue:acme/web:self-hosted,linux"));
s = w.section(items({ "queue:acme/web:self-hosted,linux": { what: "23 jobs waiting", meta: "Oldest 13m" } }), { repaint, now: t += 10e3 });
console.log("poll keeps it: " + rows(s).join(","));

// Worse severity: shows again.
s = w.section(items({ "queue:acme/web:self-hosted,linux": { kind: "fail" } }), { repaint, now: t += 10e3 });
console.log("escalated: " + rows(s).join(","));

// Gone briefly (one failed fetch): still dismissed when it comes back.
const without = () => items().filter(it => it.key !== "github-sync-error");
w.section(without(), { repaint, now: t += 10e3 });
s = w.section(items(), { repaint, now: t += 10e3 });
console.log("brief absence: " + rows(s).join(","));

// Gone for two minutes (resolved), then back: shows again.
w.section(without(), { repaint, now: t += 10e3 });
w.section(without(), { repaint, now: t += w.GONE_MS });
s = w.section(items(), { repaint, now: t += 10e3 });
console.log("recurred: " + rows(s).join(","));

// Dismiss all skips the sticky row; show and restore.
click(byKey(s, "warnings:dismiss-all"));
s = w.section(items(), { repaint, now: t += 10e3 });
await tick();
console.log("focus after dismiss all: " + focused);
console.log("dismiss all: " + head(s) + " | " + rows(s).join(","));
click(byKey(s, "warnings:show-dismissed"));
s = w.section(items(), { repaint, now: t += 10e3 });
console.log("shown: " + gone(s).join(","));
click(byKey(s, "warnings:restore:agent-drift"));
s = w.section(items(), { repaint, now: t += 10e3 });
console.log("restored: " + rows(s).join(",") + " | " + gone(s).join(","));
click(byKey(s, "warnings:restore-all"));
s = w.section(items(), { repaint, now: t += 10e3 });
await tick();
console.log("focus after restore all: " + focused);
console.log("restore all: " + head(s));

// Collapse keeps the heading, count and summary; remembered.
click(byKey(s, "warnings:toggle"));
s = w.section(items(), { repaint, now: t += 10e3 });
console.log("collapsed: " + byKey(s, "warnings:toggle").attrs["aria-expanded"] + " rows " + rows(s).length + " | " + head(s));
click(byKey(s, "warnings:toggle"));

// Only dismissed rows: the section stays, so they can be restored.
local.delete(w.STORE_KEY);
s = w.section(items().slice(1, 2), { repaint, now: t += 10e3 });
click(byKey(s, "warnings:dismiss:queue:acme/web:self-hosted,linux"));
s = w.section(items().slice(1, 2), { repaint, now: t += 10e3 });
console.log("only dismissed: " + head(s));
console.log("nothing: " + w.section([], { repaint, now: t += 10e3 }));
console.log("corrupt store: " + (local.set(w.STORE_KEY, "{oops"), rows(w.section(items(), { repaint, now: t })).length));
console.log("repaints " + (paints > 0));
`)

	want := strings.Join([]string{
		"head: Warnings (4) 2 critical · 2 warnings Dismiss all",
		"rows: exposed:acme/web,queue:acme/web:self-hosted,linux,agent-drift,github-sync-error",
		"sticky has no dismiss: true",
		"dismiss label: Dismiss: GitHub sync failing",
		"stored: github-sync-error",
		"after dismiss: Warnings (3) 1 critical · 2 warnings 1 dismissed · Show Dismiss all | exposed:acme/web,queue:acme/web:self-hosted,linux,agent-drift",
		"focus after dismiss: warnings:dismiss:agent-drift",
		"poll keeps it: exposed:acme/web,agent-drift",
		"escalated: exposed:acme/web,queue:acme/web:self-hosted,linux,agent-drift",
		"brief absence: exposed:acme/web,queue:acme/web:self-hosted,linux,agent-drift",
		"recurred: exposed:acme/web,queue:acme/web:self-hosted,linux,agent-drift,github-sync-error",
		"focus after dismiss all: warnings:show-dismissed",
		"dismiss all: Warnings (1) 1 critical 3 dismissed · Show | exposed:acme/web",
		"shown: queue:acme/web:self-hosted,linux,agent-drift,github-sync-error",
		"restored: exposed:acme/web,agent-drift | queue:acme/web:self-hosted,linux,github-sync-error",
		"focus after restore all: warnings:toggle",
		"restore all: Warnings (4) 2 critical · 2 warnings Dismiss all",
		"collapsed: false rows 0 | Warnings (4) 2 critical · 2 warnings",
		"only dismissed: Warnings (0) none active 1 dismissed · Show",
		"nothing: null",
		"corrupt store: 4",
		"repaints true",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The runner group inventory notice is a Warnings row on the Overview and
// stays a status line elsewhere.
func TestRunnerGroupNoticeItem(t *testing.T) {
	t.Parallel()
	got := runJS(t, fakeDOM+`
globalThis.localStorage = { getItem: () => null, setItem() {}, removeItem() {} };
const l = await import("./js/runnerlabels.js");
const sel = { groups: ["acme:11"], groupsStatus: "stale", options: ["linux"], loaded: true };
const it = l.groupNoticeItem(sel);
console.log([it.key, it.kind, it.what].join(" | "));
console.log("available: " + l.groupNoticeItem({ ...sel, groupsStatus: "available" }));
console.log("status: " + (l.status({}, sel)?.textContent || "").trim());
console.log("overview status: " + l.status({}, sel, { groupNotice: false }));
`)
	want := strings.Join([]string{
		"runner-groups:stale | warn | Runner group inventory is stale. Showing matches from the last verified membership. Busy and online counts are live, from the agents.",
		"available: null",
		"status: Runner group inventory is stale. Showing matches from the last verified membership. Busy and online counts are live, from the agents.",
		"overview status: null",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// Storage off (private mode, full): dismissing still works for the page load.
func TestWarningsStorageOff(t *testing.T) {
	t.Parallel()
	got := runJS(t, fakeDOM+`
globalThis.localStorage = { getItem() { throw new Error("off"); }, setItem() { throw new Error("off"); }, removeItem() { throw new Error("off"); } };
const w = await import("./js/warnings.js");
const all = n => [n, ...(n.kids || []).flatMap(all)];
const byKey = (root, k) => all(root).find(n => n.attrs && n.attrs["data-key"] === k);
const items = [{ key: "a", kind: "warn", what: "A" }, { key: "b", kind: "fail", what: "B" }];
let s = w.section(items, { repaint() {} });
byKey(s, "warnings:dismiss:a").listeners.click[0]();
s = w.section(items, { repaint() {} });
console.log("dismissed kept: " + !byKey(s, "warnings:dismiss:a") + " " + !!byKey(s, "warnings:show-dismissed"));
`)
	if got != "dismissed kept: true true" {
		t.Fatalf("got %q", got)
	}
}

// Storage full: setItem throws, removeItem works. Restoring the last
// dismissal removes the key and the row comes back; the in-memory copy
// never outlives a successful write.
func TestWarningsStorageFull(t *testing.T) {
	t.Parallel()
	got := runJS(t, fakeDOM+`
const local = new Map();
let full = true;
globalThis.localStorage = { getItem: k => local.get(k) ?? null, setItem(k, v) { if (full) throw new Error("QuotaExceededError"); local.set(k, v); }, removeItem: k => local.delete(k) };
const w = await import("./js/warnings.js");
const all = n => [n, ...(n.kids || []).flatMap(all)];
const byKey = (root, k) => all(root).find(n => n.attrs && n.attrs["data-key"] === k);
const items = [{ key: "a", kind: "warn", what: "A" }, { key: "b", kind: "fail", what: "B" }];
let s = w.section(items, { repaint() {} });
byKey(s, "warnings:dismiss:a").listeners.click[0]();
s = w.section(items, { repaint() {} });
const hidden = !byKey(s, "warnings:dismiss:a");
byKey(s, "warnings:show-dismissed").listeners.click[0]();
s = w.section(items, { repaint() {} });
byKey(s, "warnings:restore:a").listeners.click[0]();
s = w.section(items, { repaint() {} });
console.log("hidden " + hidden + ", restored " + !!byKey(s, "warnings:dismiss:a"));
`)
	if got != "hidden true, restored true" {
		t.Fatalf("got %q", got)
	}
}

func TestExclusionNoticeDismissal(t *testing.T) {
	got := runJS(t, cardHarness+`
const local = new Map();
globalThis.localStorage = { getItem: k => local.get(k), setItem: (k, v) => local.set(k, v), removeItem: k => local.delete(k) };
const ctx = { query: new URLSearchParams("window=24h"), params: {}, reload() {}, repaint() {}, setQuery() {} };
const d = await ov.load(ctx);
const a = { code:"hands_off_new", severity:"warning", machine_id:"m1", machine:"build-1", event_id:"a", since:"2026-01-02T00:00:00Z", text:"Check Settings." };
const active = { ...a, code:"hands_off", event_id:"active-a" };
const end = { ...active, event_id:"a" };
const key = "warnings:dismiss:scaler:";
function show(alerts) {
  ctx.main = new Node("main");
  d.ov.scaler_alerts = alerts;
  ov.view(ctx, d);
  const buttons = [];
  let settings = false;
  walk(ctx.main, n => {
    const id = n.attrs?.["data-key"];
    if (id?.startsWith(key)) buttons.push(n);
    if (n.attrs?.href === "#/settings") settings = true;
  });
  console.log(buttons.map(b=>b.attrs["data-key"].slice(key.length)).sort().join(",") + (settings ? " link" : ""));
  return buttons[0];
}
show([a]).listeners.click[0]();
show([a,active]).listeners.click[0]();
show([a,active,end]);
show([a,active,end,{...a,event_id:"b"},{...active,event_id:"active-b"}]);
process.exit(0);`)
	want := "hands_off_new:m1:a link\nhands_off:m1:active-a\nhands_off:m1:a\nhands_off:m1:a,hands_off:m1:active-b,hands_off_new:m1:b link"
	if got != want {
		t.Errorf("notice identity or settings link: %q", got)
	}
}
