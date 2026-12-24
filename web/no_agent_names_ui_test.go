package web

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// #582: the Machines page names the runners without an agent under its table,
// as the filters select, and has no panel when there are none and every
// runner list is known.
func TestMachinesNamesRunnersWithoutAgent(t *testing.T) {
	t.Parallel()
	dom := filepath.Join(t.TempDir(), "dom.mjs")
	if err := os.WriteFile(dom, []byte(fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
sessionStorage.setItem("agentsmith.mock.authed", "1");
sessionStorage.setItem("agentsmith.mock", "noagent");
Node.prototype.replaceChildren = function (...xs) { this.kids = []; this.append(...xs.filter(x => x !== null && x !== undefined)); };
globalThis.HTMLTableCellElement = class extends Node {};
globalThis.HTMLElement = Node;
globalThis.matchMedia = () => ({ matches: false, addEventListener() {}, removeEventListener() {} });
globalThis.ResizeObserver = class { observe() {} disconnect() {} };
globalThis.history = { state: null, replaceState() {}, pushState() {} };
globalThis.localStorage = { getItem: () => null, setItem() {}, removeItem() {} };
globalThis.addEventListener = () => {}; globalThis.removeEventListener = () => {};
const all = n => [n, ...(n.kids || []).flatMap(all)];
const text = n => n.textContent.replace(/\s+/g, " ").trim();
const page = await import("./js/pages/machines.js");
async function show(name, query, tweak = () => {}) {
  const main = new Node("main"), ctx = { main, params: {}, query: new URLSearchParams(query), setQuery() {}, setFilter() {}, reload() {} };
  const data = await page.load(ctx);
  tweak(data);
  page.view(ctx, data);
  const panels = all(main).filter(n => n.attrs && (n.attrs["data-scope"] || "").startsWith("panel:"));
  const p = panels.find(n => n.attrs["data-scope"] === "panel:Runners without an agent");
  console.log("# " + name + (p && data.items.length && panels.at(-1) !== p ? " (not last)" : ""));
  if (!p) { console.log("no panel"); return; }
  for (const tr of all(p).filter(n => n.tag === "tr").slice(1)) console.log(tr.kids.map(text).join(" | "));
  for (const n of all(p).filter(n => n.attrs && n.attrs["data-scope"] === "no-agent-note")) console.log("- " + text(n));
}
await show("all", "");
await show("label", "runner_labels=bench");
await show("project", "repos=acme/web");
await show("project whose list is not known", "repos=acme/api");
await show("group", "runner_groups=acme:21");
await show("label none has", "repos=acme/web&runner_labels=size-m");
await show("none", "", d => { d.no_agent = { items: [], no_agent_as_of: new Date().toISOString() }; });
await show("older server", "", d => { delete d.no_agent; });
await show("old list, more than shown, free text", "", d => {
  const at = new Date(Date.now() - 40 * 60e3).toISOString();
  d.no_agent = { items: [{ name: "<img src=x>", scope: "acme/web", labels: [], busy: false }], more: 1, no_agent_as_of: at, no_agent_stale: true };
});
await show("no machine yet", "", d => { d.items = []; d.no_agent.items.length = 1; delete d.no_agent.no_agent_unknown; });
process.exit(0);`)
	const (
		rule    = "- Online runners that GitHub lists and no AgentSmith agent reports, such as temporary VMs."
		asOf    = rule + " Status as of T."
		refused = "- Runners without an agent may be missing: GitHub refuses AgentSmith the runner list of acme/api: its credential needs admin access to the repo (for a GitHub App, Administration: read)."
		one     = "tmp-1-1 Registered to acme | busy | self-hosted Linux X64 size-s"
		bench   = "tmp-bench-1 Registered to acme | idle | self-hosted Linux X64 bench"
	)
	four := []string{one, strings.Replace(one, "1-1", "1-2", 1), strings.Replace(one, "1-1", "1-3", 1), bench}
	var want []string
	add := func(name string, lines ...string) { want = append(append(want, "# "+name), lines...) }
	add("all", append(four, asOf, refused)...)
	add("label", bench, asOf, refused)
	add("project", append(four, asOf)...)
	add("project whose list is not known", refused)
	add("group", append(four, asOf)...)
	add("label none has", "no panel")
	add("none", "no panel")
	add("older server", "no panel")
	add("old list, more than shown, free text", "<img src=x> Registered to acme/web | idle | No labels", rule, "- 1 more is not shown.",
		"- GitHub's runner list was last read at T: runners without an agent that started since may be missing.")
	add("no machine yet", one, asOf)
	got = regexp.MustCompile(`(\d+ \w+, )?\d\d:\d\d [A-Z]+`).ReplaceAllString(got, "T")
	if w := strings.Join(want, "\n"); got != w {
		t.Fatalf("got\n%s\nwant\n%s", got, w)
	}
}
