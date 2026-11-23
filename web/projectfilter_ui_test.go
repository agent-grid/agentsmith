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
process.exit(0);`)
	want := strings.Join([]string{
		"all: Show all projects btn small",
		`name: {"repos":"acme/web","repo":null}`,
		`enter: {"repos":"acme/api,acme/web","repo":null}`,
		`clear: {"repos":null,"repo":null}`,
		"focus after clear: true",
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
