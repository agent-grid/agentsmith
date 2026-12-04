package web

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func runProjectStateJS(t *testing.T, body string) string {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	dir := t.TempDir()
	if err := os.CopyFS(filepath.Join(dir, "js"), os.DirFS("static/js")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"type": "module"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "check.mjs")
	if err := os.WriteFile(script, []byte(`import { resolve, parse, label, search } from "./js/projectstate.js";`+"\n"+body), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, script).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// The project filter's state (SPEC §7.1): the URL wins and is remembered,
// the remembered filter fills an empty URL, the old ?repo= reads as the
// filter, unwatched and malformed names are dropped, clearing clears both.
func TestProjectFilterState(t *testing.T) {
	out := runProjectStateJS(t, `
const watched = ["acme/web", "acme/api", "acme/docs"];
const show = (name, r) => console.log(name + " repos=" + r.repos.join(",") + " url=" + r.url + " remember=" + (r.remember === null ? "-" : JSON.stringify(r.remember)));
show("url wins", resolve({ urlRepos: "acme/web", stored: "acme/api", watched }));
show("stored fills", resolve({ urlRepos: null, stored: "acme/api,acme/web", watched }));
show("nothing", resolve({ urlRepos: null, stored: "", watched }));
show("legacy repo=", resolve({ urlRepos: null, urlRepo: "Acme/API", stored: "acme/web", watched }));
show("unwatched dropped", resolve({ urlRepos: "acme/web,other/x,../y,bad", stored: "", watched }));
show("stale stored", resolve({ urlRepos: null, stored: "gone/repo", watched }));
show("cleared url", resolve({ urlRepos: "", stored: "acme/web", watched }));
show("settings unknown", resolve({ urlRepos: "other/x", stored: "", watched: null }));
console.log("cap " + parse(Array.from({ length: 25 }, (_, i) => "o/r" + i).join(",")).length);
console.log("labels " + [label([]), label(["acme/web"]), label(["a/b", "c/d", "e/f"])].join("|"));
console.log("search " + search(watched, "AP").join(","));`)
	want := strings.Join([]string{
		`url wins repos=acme/web url=acme/web remember="acme/web"`,
		`stored fills repos=acme/api,acme/web url=acme/api,acme/web remember=-`,
		`nothing repos= url= remember=-`,
		`legacy repo= repos=acme/api url=acme/api remember="acme/api"`,
		`unwatched dropped repos=acme/web url=acme/web remember="acme/web"`,
		`stale stored repos= url= remember=""`,
		`cleared url repos= url= remember=""`,
		`settings unknown repos=other/x url=other/x remember="other/x"`,
		`cap 20`,
		`labels All projects|acme/web|3 projects`,
		`search acme/api`,
	}, "\n")
	if out != want {
		t.Fatalf("got\n%s\nwant\n%s", out, want)
	}
}

// The Jobs page has no Repo dropdown of its own: the global picker
// replaces it, and its old ?repo= links become ?repos=.
func TestJobsPageHasNoRepoDropdown(t *testing.T) {
	src, err := os.ReadFile("static/js/pages/jobs.js")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	if strings.Contains(s, "select('repo'") || strings.Contains(s, "'repo', 'workflow'") {
		t.Fatal("jobs.js still has a Repo filter")
	}
	if !strings.Contains(s, "projects.picker(") || !strings.Contains(s, "selection(ctx, { legacy: true })") {
		t.Fatal("jobs.js does not use the global project picker")
	}
	repos, err := os.ReadFile("static/js/pages/repos.js")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(repos), "#/jobs?repo=") {
		t.Fatal("repos.js still links to Jobs with ?repo=")
	}
}

// Back and Forward restore each history entry's filter, All projects
// included (SPEC §7.1): apply acme/web on Overview, Back is All projects
// again, Forward is acme/web; only a fresh visit uses the remembered one.
func TestProjectFilterBackForward(t *testing.T) {
	got := runJS(t, `
const entries = [{ url: "#/overview", state: null }];
let at = 0;
const store = new Map();
globalThis.window = globalThis;
globalThis.localStorage = { getItem: k => store.get(k) ?? null, setItem: (k, v) => store.set(k, String(v)), removeItem: k => store.delete(k) };
globalThis.sessionStorage = { getItem: () => null, setItem() {}, removeItem() {} };
globalThis.history = {
  get state() { return entries[at].state; },
  replaceState(s, _, url) { entries[at] = { url: url ?? entries[at].url, state: s }; },
  back() { at--; }, forward() { at++; },
};
Object.defineProperty(globalThis, "location", { value: {
  search: "",
  get hash() { return entries[at].url; },
  set hash(v) { entries.splice(at + 1); entries.push({ url: v, state: null }); at++; },
} });
globalThis.fetch = async () => ({ ok: true, status: 200, text: async () => JSON.stringify({ watched_repos: ["acme/web", "acme/api"] }) });
const projects = await import("./js/projects.js");
const ctxOf = () => ({
  query: new URLSearchParams(location.hash.split("?")[1] || ""),
  setQuery(next) {
    const q = new URLSearchParams(location.hash.split("?")[1] || "");
    for (const [k, v] of Object.entries(next)) { if (v === null || v === "") q.delete(k); else q.set(k, v); }
    const qs = q.toString().replace(/%2F/gi, "/").replace(/%2C/gi, ",");
    location.hash = location.hash.split("?")[0] + (qs ? "?" + qs : "");
  },
  reload() {},
});
const show = async step => {
  const sel = await projects.selection(ctxOf());
  console.log(step + ": " + (sel.repos.join(",") || "all") + " " + location.hash);
};
await show("visit");
projects.setRepos(ctxOf(), ["acme/web"]);
await show("apply");
history.back();
await show("back");
history.forward();
await show("forward");
location.hash = "#/jobs";
await show("fresh visit");
history.back(); history.back();
await show("back twice");
location.hash = "#/repos";
await show("fresh visit after all");`)
	want := strings.Join([]string{
		"visit: all #/overview",
		"apply: acme/web #/overview?repos=acme/web",
		"back: all #/overview",
		"forward: acme/web #/overview?repos=acme/web",
		"fresh visit: acme/web #/jobs?repos=acme/web",
		"back twice: all #/overview",
		"fresh visit after all: all #/repos",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The picker (SPEC §7.1): a repo's name applies that repo alone at once;
// ticks batch until Enter or Apply; "Show all projects" is a button; after
// the chip's ✕ the next render puts focus back on the picker button.
func TestProjectFilterPicker(t *testing.T) {
	dir := t.TempDir()
	dom := filepath.Join(dir, "dom.mjs")
	if err := os.WriteFile(dom, []byte(fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
const store = new Map();
globalThis.localStorage = { getItem: k => store.get(k) ?? null, setItem: (k, v) => store.set(k, String(v)), removeItem: k => store.delete(k) };
globalThis.CSS = { escape: s => s };
Node.prototype.replaceChildren = function (...xs) { this.kids = []; this.append(...xs); };
const hashes = [];
const ctx = { paused: false, setQuery(next) { hashes.push(JSON.stringify(next)); }, reload() {} };
const projects = await import("./js/projects.js");
const find = (n, key) => { if (n.attrs && n.attrs["data-key"] === key) return n; for (const k of n.kids || []) { const f = find(k, key); if (f) return f; } return null; };
const fire = (n, type, ev = {}) => (n.listeners[type] || []).forEach(f => f({ preventDefault() {}, target: n, ...ev }));
const sel = { repos: [], watched: ["acme/api", "acme/web"] };

const open = p => { p.kids[1].hidden = true; fire(find(p, "projects:picker"), "click"); };
let p = projects.picker(ctx, sel);
console.log("all: " + find(p, "projects:all").textContent + " " + find(p, "projects:all").className);
open(p);
fire(find(p, "projects:only:acme/web"), "click");
console.log("name: " + hashes.pop());

p = projects.picker(ctx, sel);
open(p);
const boxes = []; const walk = n => { if (n.tag === "input" && n.attrs.type === "checkbox") boxes.push(n); (n.kids || []).forEach(walk); }; walk(p);
for (const b of boxes) { b.checked = true; fire(b, "change"); }
const pop = p.kids[1];
fire(pop, "keydown", { key: "Enter", target: { tagName: "INPUT" } });
console.log("enter: " + hashes.pop());

const chip = projects.chip(ctx, { repos: ["acme/web"], watched: sel.watched });
fire(find(chip, "projects:clear"), "click");
console.log("clear: " + hashes.pop());
p = projects.picker(ctx, sel);
const btn = find(p, "projects:picker");
let focused = false; btn.focus = () => { focused = true; };
await new Promise(r => setTimeout(r, 5));
console.log("focus after clear: " + focused);
const second = projects.picker(ctx, sel);
open(p);
open(second);
console.log("switch: " + p.kids[1].hidden + " " + second.kids[1].hidden + " " + ctx.paused);
ctx.closeHeaderFilter(false);
console.log("teardown: " + second.kids[1].hidden + " " + ctx.paused);

process.exit(0);`)
	want := strings.Join([]string{
		"all: Show all projects btn small",
		`name: {"repos":"acme/web","repo":null}`,
		`enter: {"repos":"acme/api,acme/web","repo":null}`,
		`clear: {"repos":null,"repo":null}`,
		"focus after clear: true",
		"switch: true false true",
		"teardown: true false",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The picker is the first header action on every page that has one, so it
// sits in the same place everywhere (SPEC §7.1).
func TestProjectPickerFirstInHeader(t *testing.T) {
	pages, err := filepath.Glob("static/js/pages/*.js")
	if err != nil {
		t.Fatal(err)
	}
	first := regexp.MustCompile(`pageHead\(ctx, [^,]+, projects\.picker\(`)
	n := 0
	for _, p := range pages {
		src, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(src), "projects.picker(") {
			continue
		}
		n++
		if !first.Match(src) {
			t.Errorf("%s: the project picker is not the first header action", p)
		}
	}
	if n == 0 {
		t.Fatal("no page uses the project picker")
	}
}

// A load the user left writes nothing (Codex slot 1, #157): Settings is slow,
// the user opens Settings → Watch meanwhile, and the abandoned Jobs load must
// not rewrite that entry's URL, state or the remembered filter. And a repo
// unwatched from this dashboard drops out of the filter at once, with a
// notice, instead of a 400 and Retry.
func TestProjectFilterStaleLoads(t *testing.T) {
	dir := t.TempDir()
	dom := filepath.Join(dir, "dom.mjs")
	if err := os.WriteFile(dom, []byte(fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
const entries = [{ url: "#/jobs?window=7d", state: null }];
let at = 0;
const store = new Map([["agentsmith.projects", "acme/web"]]);
globalThis.localStorage = { getItem: k => store.get(k) ?? null, setItem: (k, v) => store.set(k, String(v)), removeItem: k => store.delete(k) };
globalThis.sessionStorage = { getItem: () => null, setItem() {}, removeItem() {} };
globalThis.history = {
  get state() { return entries[at].state; },
  replaceState(s, _, url) { entries[at] = { url: url ?? entries[at].url, state: s }; },
};
const nav = await import("./js/navstate.js");
let navID = nav.nextNavigation();
// A navigation, as the router does it: a new entry and a new navigation id.
Object.defineProperty(location, "hash", { configurable: true,
  get() { return entries[at].url; },
  set(v) { entries.splice(at + 1); entries.push({ url: v, state: null }); at++; navID = nav.nextNavigation(); },
});
let watched = ["acme/web", "acme/api"];
let hold = null;
globalThis.fetch = async (path, init) => {
  // The answer is what the server says when asked; it may arrive late.
  const body = path.startsWith("/api/ui/settings") && (!init || init.method === "GET") ? { watched_repos: watched } : {};
  const wait = hold;
  hold = null;
  if (wait) await wait;
  return { ok: true, status: 200, text: async () => JSON.stringify(body) };
};
const projects = await import("./js/projects.js");
const { api } = await import("./js/api.js");
const ctxOf = () => ({ query: new URLSearchParams(location.hash.split("?")[1] || ""), nav: navID });

// 1. Abandoned load.
let release; hold = new Promise(r => { release = r; });
const slow = projects.selection(ctxOf(), { legacy: true });
location.hash = "#/settings?watch=1";
release();
const left = await slow;
console.log("abandoned: " + location.hash + " state=" + JSON.stringify(history.state) + " stored=" + store.get("agentsmith.projects") + " repos=" + left.repos.join(","));

// 2. Unwatch from this dashboard: the cache goes, the name drops, a notice says so.
location.hash = "#/overview?repos=acme/web";
console.log("before: " + (await projects.selection(ctxOf())).repos.join(","));
watched = ["acme/api"];
await api.patchSettings({ watched_repos: watched });
const sel = await projects.selection(ctxOf());
const chip = projects.chip({}, sel);
console.log("after: repos=" + (sel.repos.join(",") || "all") + " url=" + location.hash + " stored=" + JSON.stringify(store.get("agentsmith.projects") ?? null));
console.log("notice: " + (chip ? chip.textContent.trim() : "none"));

// 3. Codex slot 1, round 3: back to the very same URL. Jobs with
// repos=ACME/API waits on Settings; the user opens Settings, unwatches
// acme/api and opens the same Jobs URL again; the old answer arrives first.
watched = ["acme/web", "acme/api"];
projects.forgetWatched();
store.delete("agentsmith.projects");
location.hash = "#/jobs?repos=ACME/API";
let releaseOld; hold = new Promise(r => { releaseOld = r; });
const old = projects.selection(ctxOf());
location.hash = "#/settings?watch=1";
watched = ["acme/web"];
await api.patchSettings({ watched_repos: watched });
location.hash = "#/jobs?repos=ACME/API";
releaseOld();
await old;
const now = await projects.selection(ctxOf());
console.log("same url: repos=" + (now.repos.join(",") || "all") + " url=" + location.hash + " state=" + JSON.stringify(history.state) +
  " stored=" + JSON.stringify(store.get("agentsmith.projects") ?? null) + " dropped=" + now.dropped.join(","));
process.exit(0);`)
	want := strings.Join([]string{
		"abandoned: #/settings?watch=1 state=null stored=acme/web repos=acme/web",
		"before: acme/web",
		`after: repos=all url=#/overview stored=null`,
		"notice: Not watched, so left out of the filter: acme/web.",
		`same url: repos=all url=#/jobs state={"projects":""} stored=null dropped=acme/api`,
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// A stale filter's 400 is recovered once by the router (refresh the watched
// list, load again), never a Retry loop.
func TestProjectFilterStaleRejectionRecovered(t *testing.T) {
	src, err := os.ReadFile("static/js/app.js")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	for _, want := range []string{"e.code === 'unwatched_repo' && !ctx.filterRetried", "forgetWatched();", "ctx.filterRetried = false;",
		"const nav = nextNavigation();", "    nav,\n"} {
		if !strings.Contains(s, want) {
			t.Errorf("app.js: no %q", want)
		}
	}
}

// A repo watched since the list was cached (another tab) is kept: the
// picker asks again before it drops a name.
func TestProjectFilterNewlyWatchedKept(t *testing.T) {
	got := runJS(t, `
const entries = [{ url: "#/overview", state: null }];
const store = new Map();
globalThis.window = globalThis;
globalThis.addEventListener = () => {};
globalThis.localStorage = { getItem: k => store.get(k) ?? null, setItem: (k, v) => store.set(k, String(v)), removeItem: k => store.delete(k) };
globalThis.sessionStorage = { getItem: () => null, setItem() {}, removeItem() {} };
globalThis.history = { get state() { return entries[0].state; }, replaceState(s, _, url) { entries[0] = { url: url ?? entries[0].url, state: s }; } };
Object.defineProperty(globalThis, "location", { value: { search: "", get hash() { return entries[0].url; } } });
let watched = ["acme/web"];
globalThis.fetch = async () => ({ ok: true, status: 200, text: async () => JSON.stringify({ watched_repos: watched }) });
const projects = await import("./js/projects.js");
await projects.selection({ query: new URLSearchParams() }); // warms the cache
watched = ["acme/web", "acme/new"]; // watched in another tab
entries[0].url = "#/overview?repos=acme/new";
const sel = await projects.selection({ query: new URLSearchParams("repos=acme/new") });
console.log((sel.repos.join(",") || "all") + " dropped=" + sel.dropped.length + " " + location.hash);`)
	if want := "acme/new dropped=0 #/overview?repos=acme/new"; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

// A hash assigned before the router's hashchange is already another page
// (Codex slot 1, #157 round 4): a signed-out filtered Jobs link redirects to
// sign-in with next=, and the filter must not rewrite that URL (main keeps
// the deep link); a pending Settings answer delivered after Settings → Watch
// is assigned, before hashchange, writes nothing either.
func TestProjectFilterPendingNavigation(t *testing.T) {
	got := runJS(t, `
const entries = [{ url: "#/jobs?repos=acme/api&window=7d", state: null }];
const store = new Map();
globalThis.window = globalThis;
const listeners = {};
globalThis.addEventListener = (t, f) => { (listeners[t] ||= []).push(f); };
globalThis.dispatchEvent = e => { (listeners[e.type] || []).forEach(f => f(e)); return true; };
globalThis.CustomEvent = class { constructor(t) { this.type = t; } };
globalThis.localStorage = { getItem: k => store.get(k) ?? null, setItem: (k, v) => store.set(k, String(v)), removeItem: k => store.delete(k) };
globalThis.sessionStorage = { getItem: () => null, setItem() {}, removeItem() {} };
globalThis.history = { get state() { return entries[0].state; }, replaceState(s, _, url) { entries[0] = { url: url ?? entries[0].url, state: s }; } };
// Assigning the hash changes the URL now; the router (hashchange) runs later.
Object.defineProperty(globalThis, "location", { value: { search: "", get hash() { return entries[0].url; }, set hash(v) { entries[0] = { url: v, state: null }; } } });
// The router's 401 handler, as in app.js.
addEventListener("as:unauthorized", () => {
  if (!location.hash.startsWith("#/login")) {
    const back = location.hash && !location.hash.startsWith("#/login") ? location.hash.slice(1) : "/overview";
    location.hash = "#/login?next=" + encodeURIComponent(back);
  }
});
let signedIn = false, hold = null;
globalThis.fetch = async path => {
  const wait = hold; hold = null;
  if (wait) await wait;
  if (!signedIn) return { ok: false, status: 401, text: async () => JSON.stringify({ error: { code: "unauthorized", message: "sign in" } }) };
  return { ok: true, status: 200, text: async () => JSON.stringify(path.startsWith("/api/ui/settings") ? { watched_repos: ["acme/web", "acme/api"] } : { items: [] }) };
};
const nav = await import("./js/navstate.js");
const projects = await import("./js/projects.js");
const page = await import("./js/pages/jobs.js");

// 1. Signed out.
try { await page.load({ query: new URLSearchParams(location.hash.split("?")[1]), nav: nav.nextNavigation() }); } catch { /* the 401 */ }
console.log("signed out: " + location.hash);

// 2. Signed in: Overview waits on Settings; Settings → Watch is assigned and
// the answer arrives before hashchange.
signedIn = true;
projects.forgetWatched();
entries[0] = { url: "#/overview?repos=acme/api", state: null };
let release; hold = new Promise(r => { release = r; });
const pending = projects.selection({ query: new URLSearchParams("repos=acme/api"), nav: nav.nextNavigation() });
location.hash = "#/settings?watch=1";
release();
await pending;
console.log("before hashchange: " + location.hash + " state=" + JSON.stringify(history.state) + " stored=" + JSON.stringify(store.get("agentsmith.projects") ?? null));
process.exit(0);`)
	want := strings.Join([]string{
		"signed out: #/login?next=%2Fjobs%3Frepos%3Dacme%2Fapi%26window%3D7d",
		"before hashchange: #/settings?watch=1 state=null stored=null",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// PR 2: Repos, Benchmarks, Capacity and Machines carry the header picker
// and the chip, send repos=, and Capacity and Machines say what is
// fleet-wide; Machines dims what doesn't serve the filter.
func TestProjectFilterOnEveryPage(t *testing.T) {
	for _, page := range []string{"overview", "jobs", "repos", "benchmarks", "capacity", "machines"} {
		src, err := os.ReadFile("static/js/pages/" + page + ".js")
		if err != nil {
			t.Fatal(err)
		}
		s := string(src)
		for _, want := range []string{"projects.selection(ctx", "projects.picker(ctx", "projects.chip(ctx"} {
			if !strings.Contains(s, want) {
				t.Errorf("%s.js: no %s", page, want)
			}
		}
	}
	for page, want := range map[string]string{"capacity": "projects.fleetWide()", "machines": "keep-contrast"} {
		src, err := os.ReadFile("static/js/pages/" + page + ".js")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(src), want) {
			t.Errorf("%s.js: no %s", page, want)
		}
	}
}

// In the mock, as on the server, Capacity's load, headroom, pools and hints
// don't move with a filter (review of #162: load went 9% to 6%); only the
// queue rows narrow, and project carries the selected repos' share.
func TestProjectFilterMockCapacityFleetWide(t *testing.T) {
	got := runJS(t, `
const store = new Map();
globalThis.window = globalThis;
globalThis.localStorage = { getItem: k => store.get(k) ?? null, setItem: (k, v) => store.set(k, String(v)), removeItem: k => store.delete(k) };
globalThis.sessionStorage = globalThis.localStorage;
Object.defineProperty(globalThis, "location", { value: { search: "?mock=1", hash: "#/capacity" } });
const t0 = Date.now();
Date.now = () => t0; // both answers for the same instant
const { handle } = await import("./js/mock.js");
const all = await handle("GET", "/api/ui/capacity?window=7d", undefined, "1");
const web = await handle("GET", "/api/ui/capacity?window=7d&repos=acme/web", undefined, "1");
const same = k => JSON.stringify(all[k]) === JSON.stringify(web[k]);
const diff = ["fleet", "pools", "hints", "merges_per_day_target"].filter(k => !same(k));
console.log("fleet-wide same: " + (diff.length === 0) + (diff.length ? " " + diff.map(k => k + " " + JSON.stringify(all[k]) + " vs " + JSON.stringify(web[k])).join("; ") : ""));
console.log("project: " + (all.project === undefined) + " " + (web.project.runner_minutes_share_pct > 0 && web.project.runner_minutes_share_pct < 100) +
  " " + (web.project.load_pts < all.fleet.load_pct));
console.log("fleet_wide: " + web.fleet_wide.includes("hints"));
process.exit(0);`)
	want := "fleet-wide same: true\nproject: true true true\nfleet_wide: true"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// Capacity's fleet sections render the same whether or not the filtered
// repos have jobs (Codex slot 1, #162): two machines without samples and one
// started job, then an idle repo selected. Only the project row may be empty.
func TestProjectFilterCapacityIdleRepo(t *testing.T) {
	dir := t.TempDir()
	dom := filepath.Join(dir, "dom.mjs")
	if err := os.WriteFile(dom, []byte(fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
globalThis.setInterval = () => 0;
globalThis.HTMLTableCellElement = class {};
globalThis.localStorage = { getItem: () => null, setItem() {}, removeItem() {} };
const page = await import("./js/pages/capacity.js");
const pool = { name: "fleet", machines: 2, machines_draining: 0, runners_online_avg: 0, merges_per_day_observed: 0, runner_minutes_per_merge: null,
  runner_minutes_per_day_used: 0, runner_minutes_per_day_available: 0, load_pct: null, headroom_merges_per_day: null, utilization_pct: null, peak_hour_utilization_pct: null };
const base = { window: "7d", merges_per_day_target: 0, fleet: pool, pools: [{ ...pool, name: "linux" }], wall_p95_s: null, jobs_started: 1, hints: [] };
const all = { ...base, queue_by_labels: [{ labels: ["self-hosted"], jobs: 1, queue_p50_s: 4, queue_p95_s: 4 }] };
const idle = { ...base, queue_by_labels: [], repos: ["acme/idle"], fleet_wide: ["fleet", "pools", "jobs_started", "hints"],
  project: { merges_per_day_observed: 0, runner_minutes_per_day_used: 0, runner_minutes_share_pct: 0, load_pts: null } };
const settings = { github: { connected: true }, github_app: {}, merges_per_day_target: 0, watched_repos: ["acme/idle"] };
const render = (cap, repos) => {
  const main = document.createElement("main");
  page.view({ main, query: new URLSearchParams(), params: {}, setQuery() {}, reload() {}, page_refresh: false }, { cap, settings, sel: { repos, watched: ["acme/idle", "acme/web"] } });
  const t = main.textContent.replace(/\s+/g, " ");
  const pageEmpty = /No jobs yet|No jobs in the (last|\d)/.test(t);
  return (t.includes("By pool") ? "pools" : "no-pools") + " " + (pageEmpty ? "page-empty" : "jobs") + (t.includes("No acme/idle jobs started") ? " project-queue-empty" : "");
};
console.log("all: " + render(all, []));
console.log("idle repo: " + render(idle, ["acme/idle"]));
process.exit(0);`)
	if want := "all: pools jobs\nidle repo: pools jobs project-queue-empty"; got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// Benchmarks with a remembered filter (Codex slot 1, #162 round 3): opening
// #/benchmarks?repo=acme/web with acme/api remembered, or a link with
// repo=acme/web&repos=ACME/API, drops the incompatible pick from the request
// and the URL instead of sending it and showing Retry.
func TestProjectFilterBenchmarksPick(t *testing.T) {
	got := runJS(t, `
const entries = [{ url: "", state: null }];
const store = new Map();
globalThis.window = globalThis;
globalThis.localStorage = { getItem: k => store.get(k) ?? null, setItem: (k, v) => store.set(k, String(v)), removeItem: k => store.delete(k) };
globalThis.sessionStorage = { getItem: () => null, setItem() {}, removeItem() {} };
globalThis.history = { get state() { return entries[0].state; }, replaceState(s, _, url) { entries[0] = { url: url ?? entries[0].url, state: s }; } };
Object.defineProperty(globalThis, "location", { value: { search: "", get hash() { return entries[0].url; } } });
const asked = [];
globalThis.fetch = async path => {
  if (path.startsWith("/api/ui/benchmarks")) asked.push(path);
  const body = path.startsWith("/api/ui/settings") ? { watched_repos: ["acme/web", "acme/api"] } : { options: [] };
  return { ok: true, status: 200, text: async () => JSON.stringify(body) };
};
const nav = await import("./js/navstate.js");
const page = await import("./js/pages/benchmarks.js");
const open = async (url, remembered) => {
  if (remembered) store.set("agentsmith.projects", remembered); else store.delete("agentsmith.projects");
  entries[0] = { url, state: null };
  asked.length = 0;
  await page.load({ query: new URLSearchParams(url.split("?")[1] || ""), nav: nav.nextNavigation() });
  console.log(decodeURIComponent(asked[0]) + " | " + location.hash);
};
await open("#/benchmarks?repo=acme/web", "acme/api");
await open("#/benchmarks?repo=acme/web&repos=ACME/API", "");
await open("#/benchmarks?repo=acme/api&repos=ACME/API", "");`)
	want := strings.Join([]string{
		"/api/ui/benchmarks?window=7d&repos=acme/api | #/benchmarks?repos=acme/api",
		"/api/ui/benchmarks?window=7d&repos=acme/api | #/benchmarks?repos=acme/api",
		"/api/ui/benchmarks?repo=acme/api&window=7d&repos=acme/api | #/benchmarks?repo=acme/api&repos=acme/api",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

func TestRunnerLabelFilterNavigationAndInventory(t *testing.T) {
	got := runJS(t, `
const store = new Map([["agentsmith.runnerLabels", "linux"]]);
let entry = { hash: "#/overview?runner_labels=linux", state: null };
globalThis.location = { search: "", get hash() { return entry.hash; } };
globalThis.history = { get state() { return entry.state; }, replaceState(state, _, hash) { entry = { state, hash }; } };
globalThis.localStorage = { getItem: k => store.get(k), setItem: (k,v) => store.set(k,v), removeItem: k => store.delete(k) };
let release, timeout;
let requests = 0;
AbortSignal.timeout = () => (timeout = new AbortController()).signal;
globalThis.fetch = (path, { signal }) => {
  if (path.startsWith("/api/ui/settings")) return Promise.resolve(response({ watched_repos: ["acme/web"] }));
  requests++;
  return new Promise((resolve, reject) => {
    signal.addEventListener("abort", () => reject(signal.reason), { once: true });
    release = res => res ? resolve(response(res)) : reject(new Error("offline"));
  });
};
const response = body => ({ ok: true, status: 200, text: async () => JSON.stringify(body) });
const snapshot = { options: ["linux", "macos"], matching: { total: 1 }, by_machine: {} };
const projects = await import("./js/projects.js");
const labels = await import("./js/runnerlabels.js");
const { nextNavigation } = await import("./js/navstate.js");
const flush = () => new Promise(resolve => setTimeout(resolve, 0));
let paints = 0;
const context = () => ({
  nav: nextNavigation(),
  query: new URLSearchParams(location.hash.split("?")[1]),
  repaint() { paints++; },
});
let ctx = context();
const loadingProjects = projects.selection(ctx);
entry = { hash: "#/overview?runner_labels=MACOS", state: null };
const project = await loadingProjects;
labels.selection(ctx, project.repos);
console.log("pending navigation", location.hash, entry.state === null, store.get("agentsmith.runnerLabels"), requests);

ctx = context();
const sel = labels.selection(ctx, []);
console.log("pending", sel.selected.join(), sel.pending, sel.matching === undefined);
release(null);
await flush();
console.log("initial failure", sel.failed, sel.matching === undefined, paints);
sel.refresh();
release(snapshot);
await flush();
console.log("recovered", sel.failed, sel.matching.total, paints);

labels.selection(ctx, []);
release(null);
await flush();
console.log("refresh failure", sel.failed, sel.matching.total, paints);
sel.refresh();
console.log("retry stale", sel.pending, sel.failed, sel.matching.total);
timeout.abort();
await flush();
console.log("timeout", sel.pending, sel.failed, sel.matching.total, paints);
sel.refresh();
release(snapshot);
await flush();
console.log("timeout retry", sel.failed, sel.matching.total, paints);
sel.refresh();
entry = { hash: "#/overview", state: { runnerLabels: "" } };
release(snapshot);
await flush();
const cleared = labels.selection(context(), []);
console.log("history clear", cleared.selected.length, paints, store.has("agentsmith.runnerLabels"));
release(snapshot);
await flush();
`)
	want := strings.Join([]string{
		"pending navigation #/overview?runner_labels=MACOS true linux 0",
		"pending macos true true",
		"initial failure true true 1",
		"recovered false 1 2",
		"refresh failure true 1 3",
		"retry stale true true 1",
		"timeout false true 1 4",
		"timeout retry false 1 5",
		"history clear 0 5 false",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
