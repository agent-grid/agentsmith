package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

// filterDOM is a document with what the open filter menu depends on: taking a
// node out loses its focus and its scroll offset, as in a browser, and events
// go down and up the tree.
const filterDOM = `
const SEL = /^([a-z0-9]+)?((?:[.#][\w-]+|\[[^\]]+\]|:not\([^)]+\))*)$/i;
function matchOne(el, sel) {
  const m = SEL.exec(sel);
  if (!m) throw new Error("selector " + sel);
  if (m[1] && el.localName !== m[1]) return false;
  return (m[2].match(/[.#][\w-]+|\[[^\]]+\]|:not\([^)]+\)/g) || []).every(p => {
    if (p[0] === ".") return el.classList.contains(p.slice(1));
    if (p[0] === "#") return el.getAttribute("id") === p.slice(1);
    if (p[0] === ":") return !matchOne(el, p.slice(5, -1));
    const [, k, v] = /^\[([\w-]+)(?:="?([^"]*)"?)?\]$/.exec(p);
    return v === undefined ? el.hasAttribute(k) : el.getAttribute(k) === v;
  });
}
const matches = (el, sel) => sel.split(",").some(one => {
  const parts = one.trim().split(/\s+/).filter(x => x !== ">");
  if (!matchOne(el, parts.pop())) return false;
  let up = el.parentNode;
  while (parts.length) {
    while (up && !(up.localName && matchOne(up, parts.at(-1)))) up = up.parentNode;
    if (!up) return false;
    parts.pop(); up = up.parentNode;
  }
  return true;
});
class Node {
  constructor() { this.childNodes = []; this.parentNode = null; this.on = []; }
  get firstChild() { return this.childNodes[0] || null; }
  get nextSibling() { const k = this.parentNode?.childNodes; return k ? k[k.indexOf(this) + 1] || null : null; }
  get isConnected() { let n = this; while (n.parentNode) n = n.parentNode; return n === document; }
  contains(n) { for (; n; n = n.parentNode) if (n === this) return true; return false; }
  insertBefore(n, ref) {
    n.remove(); n.parentNode = this;
    if (ref) this.childNodes.splice(this.childNodes.indexOf(ref), 0, n); else this.childNodes.push(n);
    return n;
  }
  appendChild(n) { return this.insertBefore(n, null); }
  removeChild(n) { n.remove(); return n; }
  remove() {
    if (!this.parentNode) return;
    if (this.contains(document.activeElement)) document.activeElement = document.body;
    const all = [this];
    while (all.length) { const n = all.pop(); if (n.scrollTop) n.scrollTop = 0; all.push(...n.childNodes); }
    this.parentNode.childNodes.splice(this.parentNode.childNodes.indexOf(this), 1);
    this.parentNode = null;
  }
  addEventListener(type, f, o) { this.on.push({ type, f, capture: o === true || !!o?.capture }); }
  removeEventListener(type, f, o) { this.on = this.on.filter(l => !(l.type === type && l.f === f && l.capture === (o === true || !!o?.capture))); }
  get textContent() { return this.childNodes.map(c => c.textContent).join(""); }
  set textContent(v) { while (this.firstChild) this.firstChild.remove(); if (v !== "") this.appendChild(new Text(String(v))); }
}
class Text extends Node { constructor(s) { super(); this.s = s; } get textContent() { return this.s; } }
class Element extends Node {
  constructor(tag) { super(); this.localName = tag; this.tagName = tag.toUpperCase(); this.attrs = {}; this.style = {}; this.scrollTop = 0; this.scrollLeft = 0; this.value = ""; this.checked = this.disabled = false;
    const el = this, list = () => (el.attrs.class || "").split(/\s+/).filter(Boolean);
    this.classList = { contains: c => list().includes(c), toggle(c, on) { const l = list().filter(x => x !== c); if (on ?? !list().includes(c)) l.push(c); el.attrs.class = l.join(" "); },
      add(...c) { c.forEach(x => this.toggle(x, true)); }, remove(...c) { c.forEach(x => this.toggle(x, false)); } };
    this.dataset = new Proxy({}, { get: (_, k) => el.attrs["data-" + String(k).replace(/[A-Z]/g, c => "-" + c.toLowerCase())], set: (_, k, v) => { el.attrs["data-" + k.replace(/[A-Z]/g, c => "-" + c.toLowerCase())] = String(v); return true; } });
  }
  get children() { return this.childNodes.filter(n => n instanceof Element); }
  get hidden() { return "hidden" in this.attrs; } set hidden(v) { if (v) this.attrs.hidden = ""; else delete this.attrs.hidden; }
  setAttribute(k, v) { this.attrs[k] = String(v); } getAttribute(k) { return this.attrs[k] ?? null; }
  hasAttribute(k) { return k in this.attrs; } removeAttribute(k) { delete this.attrs[k]; }
  matches(s) { return matches(this, s); }
  closest(s) { for (let n = this; n instanceof Element; n = n.parentNode) if (n.matches(s)) return n; return null; }
  querySelectorAll(s) { const out = []; const walk = n => n.children.forEach(c => { if (c.matches(s)) out.push(c); walk(c); }); walk(this); return out; }
  querySelector(s) { return this.querySelectorAll(s)[0] || null; }
  append(...xs) { xs.forEach(x => this.appendChild(x instanceof Node ? x : new Text(String(x)))); }
  prepend(...xs) { const ref = this.firstChild; xs.forEach(x => this.insertBefore(x, ref)); }
  before(...xs) { xs.forEach(x => this.parentNode.insertBefore(x, this)); }
  after(...xs) { const ref = this.nextSibling; xs.forEach(x => this.parentNode.insertBefore(x, ref)); }
  focus() {
    const from = document.activeElement;
    if (from === this || !this.isConnected || this.disabled) return;
    document.activeElement = this;
    if (from) fire(from, "focusout", { relatedTarget: this });
  }
}
globalThis.Node = Node;
globalThis.fire = (target, type, more = {}) => {
  const e = { type, target, defaultPrevented: false, preventDefault() { this.defaultPrevented = true; }, stopPropagation() {}, ...more };
  const path = []; for (let n = target; n; n = n.parentNode) path.push(n);
  for (const n of [...path].reverse()) n.on.filter(l => l.type === type && l.capture).forEach(l => l.f(e));
  for (const n of path) n.on.filter(l => l.type === type && !l.capture).forEach(l => l.f(e));
  return e;
};
globalThis.document = new Element("#document");
Object.assign(document, { createElement: t => new Element(t), createElementNS: (_, t) => new Element(t), createTextNode: s => new Text(s), title: "", hidden: false, activeElement: null });
document.documentElement = new Element("html"); document.body = new Element("body");
document.appendChild(document.documentElement).appendChild(document.body);
document.getElementById = id => document.querySelector("#" + id);
document.activeElement = document.body;
const app = new Element("div"); app.setAttribute("id", "app"); document.body.appendChild(app);
globalThis.window = globalThis;
globalThis.CSS = { escape: s => s };
globalThis.scrollY = 0; globalThis.scrollTo = () => {};
globalThis.matchMedia = () => ({ matches: false, addEventListener() {} });
const heard = {};
globalThis.addEventListener = (type, f) => (heard[type] ||= []).push(f);
globalThis.removeEventListener = () => {};
globalThis.dispatchEvent = e => (heard[e.type] || []).forEach(f => f(e));
const entries = [{ url: "#/overview", state: null }];
let at = 0;
// As in a browser: hashchange only when the URL differs.
const go = to => { if (!entries[to]) return; const from = entries[at].url; at = to; setTimeout(() => { dispatchEvent({ type: "popstate" }); if (entries[at].url !== from) dispatchEvent({ type: "hashchange" }); }, 0); };
globalThis.entries = entries;
globalThis.history = {
  get state() { return entries[at].state; },
  pushState(state, _, url) { entries.splice(at + 1); entries.push({ url, state }); at++; },
  replaceState(state, _, url) { entries[at] = { url: url ?? entries[at].url, state }; },
  back() { go(at - 1); }, forward() { go(at + 1); },
};
Object.defineProperty(globalThis, "location", { value: { search: "", host: "example.com",
  get hash() { return entries[at].url; },
  set hash(v) { if (v === entries[at].url) return; entries.splice(at + 1); entries.push({ url: v, state: null }); go(entries.length - 1); } } });
const boxOf = map => ({ getItem: k => map.get(k) ?? null, setItem: (k, v) => map.set(k, String(v)), removeItem: k => map.delete(k) });
globalThis.stored = new Map();
globalThis.localStorage = boxOf(stored);
globalThis.sessionStorage = boxOf(new Map());
`

// filterPage stands in for the Overview: the real filters on a page whose data
// arrives when the test says so. It shows what it was loaded with.
const filterPage = `
import { h } from '../dom.js';
import * as ui from '../ui.js';
import * as projects from '../projects.js';
import * as labels from '../runnerlabels.js';
export const refreshMs = 10000;
export const title = () => 'Overview';
export async function load(ctx) {
  globalThis.pageCtx = ctx;
  const sel = await projects.selection(ctx);
  const labelSel = labels.selection(ctx, sel.repos);
  const asked = [sel.repos, labelSel.selected, labelSel.groups].map(x => x.join(',') || 'all').join(' ');
  const wait = globalThis.hold && globalThis.hold(asked);
  if (wait) await wait;
  return { sel, labelSel, asked };
}
export function view(ctx, d) {
  ctx.main.appendChild(ui.pageHead(ctx, 'Overview', projects.picker(ctx, d.sel), labels.picker(ctx, d.labelSel), labels.groupPicker(ctx, d.labelSel)));
  const chips = labels.chips(ctx, projects.chip(ctx, d.sel), d.labelSel);
  if (chips) ctx.main.appendChild(chips);
  ctx.main.appendChild(h('p', { id: 'data' }, d.asked));
}
`

// runFilterJS runs body against the real app shell, router and filters.
func runFilterJS(t *testing.T, body string) string {
	t.Helper()
	node := testutil.NodePath(t)
	dir := t.TempDir()
	if err := os.CopyFS(filepath.Join(dir, "js"), os.DirFS("static/js")); err != nil {
		t.Fatal(err)
	}
	for name, src := range map[string]string{
		"package.json": `{"type": "module"}`, "dom.mjs": filterDOM, "js/pages/overview.js": filterPage,
		"check.mjs": `import assert from "node:assert/strict";
import "./dom.mjs";
const repos = ["acme/api", "acme/docs", "acme/web"];
globalThis.reported = ["arm64", "linux", "macos"];
globalThis.fetch = async path => ({ ok: true, status: 200, text: async () => JSON.stringify(path.includes("runner-labels")
  ? { options: globalThis.reported, matching: {}, by_machine: {}, groups_status: "available",
      group_options: [{ key: "acme:11", owner: "acme", id: 11, name: "Linux pool" }, { key: "acme:12", owner: "acme", id: 12, name: "Mac pool" }] }
  : { watched_repos: repos }) });
await import("./js/app.js");
const $ = s => document.querySelector(s), $$ = s => document.querySelectorAll(s);
const settle = async () => { for (let i = 0; i < 12; i++) await new Promise(r => setTimeout(r, 0)); };
const click = el => { fire(el, "pointerdown"); fire(el, "pointerup"); fire(el, "click"); };
const boxes = key => $$("#filter-" + key + " input").filter(b => b.getAttribute("value") ?? b.value);
const box = (key, v) => $$("#filter-" + key + " input").find(b => b.value === v);
const tick = el => { el.focus(); fire(el, "pointerdown"); fire(el, "pointerup"); fire(el, "click"); el.checked = !el.checked; fire(el, "change"); };
// A mouse click as WebKit does it: the focus goes to the nearest ancestor that
// takes it (tabindex), never to the checkbox or button itself, else to body.
const blur = el => {
  const to = el.closest("[tabindex]") || document.body, from = document.activeElement;
  document.activeElement = to;
  if (from !== to) fire(from, "focusout", { relatedTarget: to === document.body ? null : to });
};
const mouse = el => { fire(el, "pointerdown"); blur(el); fire(el, "pointerup"); fire(el, "click"); if (el.getAttribute("type") === "checkbox") { el.checked = !el.checked; fire(el, "change"); } };
const press = key => fire(document.activeElement, "keydown", { key });
const button = key => $('[data-key="' + key + ':picker"]');
const data = () => $("#data")?.textContent;
const said = () => $('[data-scope="filter-live"]')?.textContent;
await settle();
` + body + `
process.exit(0);`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	out, err := nodeCommand(node, filepath.Join(dir, "check.mjs")).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// #555: each of the three filters applies a tick at once, and its menu stays
// open, mounted, focused and scrolled where it was while the page reloads.
func TestFilterAppliesAtOnce(t *testing.T) {
	t.Parallel()
	runFilterJS(t, `
for (const [key, param, first, second, all, both, name] of [
  ["projects", "repos", "acme/web", "acme/api", "Show all projects", "acme/api,acme/web", "2 projects"],
  ["runner-labels", "runner_labels", "macos", "arm64", "Show all labels", "arm64,macos", "2 labels"],
  ["runner-groups", "runner_groups", "acme:12", "acme:11", "Show all runner groups", "acme:11,acme:12", "2 runner groups"],
]) {
  const btn = button(key), menu = $("#filter-" + key);
  assert.equal(btn.getAttribute("aria-expanded"), "false");
  assert.equal(btn.getAttribute("aria-controls"), menu.getAttribute("id"));
  assert.equal(menu.getAttribute("role"), "group");
  assert.match(menu.getAttribute("aria-label"), /^Filter by /);
  assert.equal(menu.hidden, true);
  click(btn);
  assert.equal(btn.getAttribute("aria-expanded"), "true");
  assert.doesNotMatch(menu.textContent, /Apply|Cancel/);

  menu.scrollTop = $("#filter-" + key + " .proj-list").scrollTop = 40;
  tick(box(key, first));
  assert.equal(decodeURIComponent(location.hash), "#/overview?" + param + "=" + first, "at once, before any data");
  assert.equal($("#main").getAttribute("aria-busy"), "true");
  await settle();
  assert.equal($("#main").getAttribute("aria-busy"), null);
  assert.ok(data().split(" ").includes(first), data());
  tick(box(key, second));
  await settle();
  assert.equal(decodeURIComponent(location.hash), "#/overview?" + param + "=" + both);
  assert.ok(data().split(" ").includes(both), data());

  assert.ok($("#filter-" + key) === menu && button(key) === btn && $$(".page-head").length === 1, "the same menu, in the page's one header");
  assert.equal(menu.hidden, false);
  assert.equal(document.activeElement, box(key, second));
  assert.equal($("#filter-" + key + " .proj-list").scrollTop, 40);
  assert.deepEqual([box(key, first).checked, box(key, second).checked], [true, true]);
  assert.equal(btn.querySelector(".lbl").textContent, name);
  assert.match(btn.getAttribute("aria-label"), /: .*, /);
  assert.equal(said(), "Filtered by " + name + ".");
  assert.equal($('[data-scope="filter-live"]').getAttribute("aria-live"), "polite");
  assert.equal(stored.get("agentsmith." + { repos: "projects", runner_labels: "runnerLabels", runner_groups: "runnerGroups" }[param]), both);

  // One click back to all, still open; the whole visit is one history entry,
  // which the next filter's visit takes over, as nothing changed.
  const showAll = $('[data-key="' + key + ':all"]');
  assert.equal(showAll.textContent, all);
  showAll.focus();
  click(showAll);
  await settle();
  assert.equal(location.hash, "#/overview");
  assert.equal(data(), "all all all");
  assert.equal(said(), "Showing " + all.slice(5) + ".");
  assert.ok(!menu.hidden && document.activeElement === showAll && boxes(key).every(b => !b.checked));
  assert.equal(entries.length, 2, "a visit that changed nothing leaves its entry to the next");
  press("Escape");
  assert.ok(menu.hidden && document.activeElement === btn && btn.getAttribute("aria-expanded") === "false");
}
`)
}

// Escape and a click outside close the menu and give the focus back to the
// button, also when the page was drawn again meanwhile; a click on something
// that takes the focus itself keeps it there, and Tab past the end closes.
func TestFilterMenuCloses(t *testing.T) {
	t.Parallel()
	runFilterJS(t, `
const menu = () => $("#filter-projects");
click(button("projects"));
click($("#data"));
await settle();
assert.ok(menu().hidden && document.activeElement === button("projects"), "click outside");

click(button("projects"));
let go; globalThis.hold = () => new Promise(r => { go = r; });
tick(box("projects", "acme/web"));
await settle();
press("Escape");
go(); globalThis.hold = null;
await settle();
assert.equal(data(), "acme/web all all");
assert.ok(menu().hidden && document.activeElement === button("projects"), "Escape, then the data");

click(button("projects"));
click(button("runner-labels"));
await settle();
assert.ok(menu().hidden && !$("#filter-runner-labels").hidden && $("#filter-runner-labels").contains(document.activeElement), "another filter");
button("runner-groups").focus();
await settle();
assert.ok($("#filter-runner-labels").hidden && document.activeElement === button("runner-groups"), "Tab away");

// The chip clears its filter in one click; the focus goes to the button.
click($('[data-key="projects:clear"]'));
await settle();
assert.ok(data() === "all all all" && document.activeElement === button("projects"), "chip");
assert.equal(said(), "Showing all projects.");
`)
}

// The keyboard: arrows walk the search box, the options and Show all, and go
// round; an option that cannot be ticked is passed over.
func TestFilterKeyboard(t *testing.T) {
	t.Parallel()
	runFilterJS(t, `
const key = "projects";
button(key).focus();
assert.ok(press("ArrowDown").defaultPrevented && !$("#filter-projects").hidden);
const seen = [];
for (let i = 0; i < 5; i++) { seen.push(document.activeElement.value || document.activeElement.textContent); press("ArrowDown"); }
assert.deepEqual(seen, ["acme/api", "acme/docs", "acme/web", "Show all projects", "acme/api"]);
press("ArrowUp"); press("ArrowUp");
assert.equal(document.activeElement.textContent, "Show all projects");
// The options are native checkboxes named by their text: Space is theirs.
assert.ok(boxes(key).every(b => b.getAttribute("type") === "checkbox" && b.closest("label").textContent === b.value));
assert.ok(!press(" ").defaultPrevented && !press("Tab").defaultPrevented && !press("Enter").defaultPrevented);
`)
}

// Slow loads: every tick counts, the last selection wins whatever order the
// answers come in, and old data is not drawn as if it were the new filter's.
func TestFilterSlowReloads(t *testing.T) {
	t.Parallel()
	runFilterJS(t, `
const answers = [];
globalThis.hold = asked => new Promise(done => answers.push({ asked, done }));
click(button("projects"));
for (const repo of ["acme/web", "acme/api", "acme/docs"]) { tick(box("projects", repo)); await settle(); }
tick(box("projects", "acme/api"));
await settle();
assert.deepEqual(answers.map(a => a.asked), ["acme/web all all", "acme/api,acme/web all all", "acme/api,acme/docs,acme/web all all", "acme/docs,acme/web all all"]);
assert.equal(location.hash, "#/overview?repos=acme/docs,acme/web");
assert.equal(data(), "all all all");
assert.equal(said(), undefined);
answers[3].done();
await settle();
assert.equal(data(), "acme/docs,acme/web all all");
for (const i of [1, 0, 2]) { answers[i].done(); await settle(); }
assert.equal(data(), "acme/docs,acme/web all all");
assert.equal(location.hash, "#/overview?repos=acme/docs,acme/web");
assert.equal(stored.get("agentsmith.projects"), "acme/docs,acme/web");
assert.deepEqual(boxes("projects").filter(b => b.checked).map(b => b.value), ["acme/docs", "acme/web"]);
assert.equal(said(), "Filtered by 2 projects.");

// A load that fails says so and keeps the menu, so the tick can be undone.
globalThis.hold = () => Promise.reject(new Error("offline"));
tick(box("projects", "acme/web"));
await settle();
assert.ok(!$("#data") && !$("#filter-projects").hidden && document.activeElement === box("projects", "acme/web"));
globalThis.hold = null;
tick(box("projects", "acme/web"));
await settle();
assert.equal(data(), "acme/docs,acme/web all all");
assert.equal($$(".page-head").length, 1);
`)
}

// Data that lands while a control is pressed waits for its click.
func TestFilterWaitsForPressedControl(t *testing.T) {
	t.Parallel()
	runFilterJS(t, `
let go; globalThis.hold = () => new Promise(r => { go = r; });
click(button("projects"));
tick(box("projects", "acme/web"));
await settle();
const old = $("#data");
fire(old, "pointerdown");
go();
await settle();
assert.equal($("#data"), old);
fire(old, "pointerup");
await settle();
assert.equal(data(), "acme/web all all");
`)
}

// Back returns to the filter from before the menu was opened, Forward to the
// last one picked in it; a remembered filter still fills a fresh visit.
func TestFilterHistory(t *testing.T) {
	t.Parallel()
	runFilterJS(t, `
click(button("projects"));
tick(box("projects", "acme/web")); await settle();
tick(box("projects", "acme/api")); await settle();
click(button("runner-groups")); await settle();
tick(box("runner-groups", "acme:12")); await settle();
assert.equal(entries.length, 3);
const urls = [];
for (const step of ["back", "back", "forward"]) { history[step](); await settle(); urls.push(location.hash + " = " + data()); }
assert.deepEqual(urls, [
  "#/overview?repos=acme/api,acme/web = acme/api,acme/web all all",
  "#/overview = all all all",
  "#/overview?repos=acme/api,acme/web = acme/api,acme/web all all",
]);
assert.ok($$(".proj-pop").every(p => p.hidden), "Back closes the menu");
location.hash = "#/overview?window=7d";
await settle();
assert.equal(location.hash, "#/overview?window=7d&repos=acme/api,acme/web");
`)
}

// Many options: a search box that narrows them without losing ticks, and at
// most 20 picked. New choices come into an open menu without rebuilding it.
func TestFilterSearchAndLimit(t *testing.T) {
	t.Parallel()
	runFilterJS(t, `
const key = "runner-labels", labels = Array.from({ length: 24 }, (_, i) => "pool-" + String(i + 1).padStart(2, "0"));
reported = labels;
click(button("projects")); tick(box("projects", "acme/web")); await settle(); press("Escape");
click(button(key));
const find = document.activeElement;
assert.equal(find.getAttribute("type"), "search");
find.value = "POOL-2";
fire(find, "input");
const shown = () => $$("#filter-" + key + " li").filter(li => !li.hidden).map(li => li.textContent);
assert.deepEqual(shown(), ["pool-20", "pool-21", "pool-22", "pool-23", "pool-24"]);
tick(box(key, "pool-22")); await settle();
assert.equal(shown().length, 5);
assert.ok($("#filter-" + key).contains(find) && find.value === "POOL-2");
find.value = ""; fire(find, "input");
for (const l of labels.slice(0, 19)) { tick(box(key, l)); await settle(); }
assert.deepEqual(boxes(key).filter(b => b.disabled).map(b => b.value), ["pool-20", "pool-21", "pool-23", "pool-24"]);
assert.match($("#filter-" + key).textContent, /At most 20 labels/);
const kept = box(key, "pool-19");
reported = ["a-new-one", ...labels.slice(0, 23)];
tick(kept); await settle();
assert.equal(shown()[0], "a-new-one");
assert.ok(box(key, "pool-19") === kept && document.activeElement === kept && !box(key, "pool-24").disabled);
`)
}

// Clicks that do not focus what they hit, as in WebKit: the focus stays in the
// menu, so the arrows and Escape go on working (#557).
func TestFilterMouseKeepsKeys(t *testing.T) {
	t.Parallel()
	runFilterJS(t, `
for (const [key, first, second] of [["projects", "acme/api", "acme/docs"], ["runner-labels", "arm64", "linux"], ["runner-groups", "acme:11", "acme:12"]]) {
  const menu = () => $("#filter-" + key), all = () => $('[data-key="' + key + ':all"]');
  const closed = why => assert.ok(menu().hidden && document.activeElement === button(key), key + ": " + why);
  mouse(button(key));
  mouse(box(key, first));
  assert.equal(document.activeElement, box(key, first), "the row that was clicked");
  await settle();
  press("ArrowDown");
  assert.equal(document.activeElement, box(key, second));
  press("Escape");
  closed("Escape after a click on a row");

  mouse(button(key));
  mouse($$("#filter-" + key + " .proj-note").at(-1));
  assert.ok(menu().contains(document.activeElement) && !menu().hidden, "a click on text");
  press("ArrowDown");
  assert.equal(document.activeElement, box(key, first));
  mouse($$("#filter-" + key + " .proj-note").at(-1));
  press("ArrowUp");
  assert.equal(document.activeElement, all());
  mouse($$("#filter-" + key + " .proj-note").at(-1));
  press("Escape");
  closed("Escape after a click on text");

  mouse(button(key));
  mouse(all());
  assert.equal(document.activeElement, all());
  await settle();
  mouse(all()); // nothing left to clear
  press("Escape");
  closed("Escape after Show all");

  mouse(button(key));
  button(key).focus();
  press("Escape");
  closed("Escape on the button");
}
`)
}

// A visit to the menu that ends where it began leaves no Back step that seems
// to do nothing, and what the live message said goes with its page.
func TestFilterUnchangedVisit(t *testing.T) {
	t.Parallel()
	runFilterJS(t, `
location.hash = "#/overview?window=7d"; await settle();
const back = async () => { history.back(); await settle(); return location.hash; };
const visit = async (...repos) => { click(button("projects")); for (const r of repos) { tick(box("projects", r)); await settle(); } press("Escape"); };
await visit("acme/web", "acme/web");
assert.equal(entries.length, 3);
assert.equal(await back(), "#/overview", "one Back leaves the page it was opened on");
history.forward(); await settle();
assert.equal(location.hash, "#/overview?window=7d");
history.forward(); await settle();
assert.equal(location.hash, "#/overview?window=7d", "Forward is not turned round");

// The next visit takes over the entry that changed nothing.
await visit("acme/api");
assert.equal(entries.length, 3);
assert.equal(said(), "Filtered by project acme/api.");
assert.equal(await back(), "#/overview?window=7d");
assert.equal(data(), "all all all");
assert.equal(said(), "", "the old message is gone");
assert.equal(await back(), "#/overview");
`)
}

// A tick made while an earlier tick's data waited for the pointer: once its
// own data is drawn, a repaint waits for a busy user again.
func TestFilterDueIsCleared(t *testing.T) {
	t.Parallel()
	runFilterJS(t, `
const answers = [];
globalThis.hold = () => new Promise(r => answers.push(r));
click(button("projects"));
tick(box("projects", "acme/web")); await settle();
const next = box("projects", "acme/api");
fire(next, "pointerdown");
answers[0](); await settle();
assert.equal(data(), "all all all", "waits for the pointer");
fire(next, "pointerup"); next.checked = true; fire(next, "change"); // before the release is handled
await settle();
answers[1](); await settle();
assert.equal(data(), "acme/api,acme/web all all");
const drawn = $("#data");
pageCtx.paused = true;
pageCtx.repaint();
assert.equal($("#data"), drawn, "a paused page is not drawn");
pageCtx.paused = false;
pageCtx.repaint();
assert.notEqual($("#data"), drawn);
`)
}

// A long list that arrives in an open menu brings its search box; the focus
// stays where it was.
func TestFilterLateSearchBox(t *testing.T) {
	t.Parallel()
	runFilterJS(t, `
const key = "runner-labels", find = () => $("#filter-" + key + " .proj-search");
click(button(key));
assert.ok(find().hidden && document.activeElement === box(key, "arm64"));
reported = Array.from({ length: 12 }, (_, i) => "pool-" + (i + 10)).concat("arm64");
tick(box(key, "arm64")); await settle();
assert.ok(!find().hidden && document.activeElement === box(key, "arm64"));
press("ArrowUp");
assert.equal(document.activeElement, find());
find().value = "pool-1"; fire(find(), "input");
assert.equal($$("#filter-" + key + " li").filter(li => !li.hidden).length, 10);
`)
}
