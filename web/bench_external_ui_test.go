package web

import "testing"

func TestBenchmarksScheduledPickerAndSampleSizes(t *testing.T) {
	t.Parallel()
	got := runJS(t, cardHarness+`
const bm = await import("./js/pages/benchmarks.js");
async function renderBench(qs, override = {}) {
  const main = new Node("main"), buttons = {}, cells = [];
  let change, pick;
  const ctx = { main, query: new URLSearchParams(qs), setQuery(q) { change = q; }, nav: 0 };
  const b = await bm.load(ctx);
  bm.view(ctx, { ...b, ...override });
  walk(main, n => {
    if (n.tag === "button") buttons[n.textContent] = n;
    if (n.tag === "td" && n.classList.contains("num")) cells.push(n.textContent);
    if (n.attrs.id === "bench-pick") pick = n;
  });
  return { b, pick, buttons, cells, click(label) { buttons[label].listeners.click[0](); return change; } };
}
const all = await renderBench("repo=acme/web&workflow=CI&window=30d");
const only = await renderBench("repo=acme/web&scheduled=1&window=30d");
const jobs = b => b.options.find(o => o.repo === b.repo && o.workflow === b.workflow).jobs;
console.log(all.click("Scheduled runs only").scheduled, only.buttons["Scheduled runs only"].attrs["aria-pressed"],
  only.b.repo, only.b.workflow, jobs(only.b) < jobs(all.b), only.b.rows.length > 0);
const missing = await renderBench("repo=acme/web&workflow=Deploy&scheduled=1&window=30d");
console.log(missing.b.rows.length, missing.pick.kids[0].selected, missing.pick.kids[0].textContent,
  missing.click("All runs").scheduled === null);
const empty = await renderBench("window=1h&scheduled=1");
console.log(empty.b.options.length, empty.click("All runs").scheduled === null);
const matrix = await renderBench("window=30d", {
  machines: ["a", "b", "c", "d"].map(id => ({ id, display_name: id })),
  rows: [{ job: "check", under_threshold: { b: 1, c: 2 }, cells: { d: { n: 3, p50_s: 15, p90_s: 17 } }, fastest: "d" }],
});
console.log(...matrix.cells.slice(0, 3), matrix.cells[3].includes("3 runs"), matrix.cells[3].includes("15s"));
process.exit(0);`)
	want := "1 true acme/web CI true true\n0 true acme/web · Deploy (no results) true\n0 true\n0 runs 1 run 2 runs true true"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// Benchmarks compares fleet machines with external runners on the same
// job: one column per GitHub-hosted image and per self-hosted
// runner without an agent, after the fleet with a divider (#357).
func TestBenchmarksExternalColumns(t *testing.T) {
	t.Parallel()
	got := runJS(t, cardHarness+`
const bm = await import("./js/pages/benchmarks.js");
const run = async (qs) => {
  const main = new Node("main");
  const ctx = { main, query: new URLSearchParams(qs), reload() {}, setQuery() {}, nav: 0 };
  const b = await bm.load(ctx);
  bm.view(ctx, b);
  const heads = [], ext = [];
  let edges = 0, fastest = 0;
  walk(main, n => {
    if (n.tag === "th" && n.classList.contains("num")) heads.push(n.textContent);
    if (n.classList && n.classList.contains("ext")) ext.push(n.textContent);
    if (n.classList && n.classList.contains("bench-ext-start")) edges++;
    if (n.classList && n.classList.contains("fast")) fastest++;
  });
  return { b, heads, ext, edges, fastest };
};
const ci = await run("window=30d&repo=acme/web&workflow=CI");
const build = ci.b.rows.find(r => r.job === "build");
const fleetFirst = ci.b.machines[0].provider === "fleet";
const gh = ci.b.machines.find(m => m.id === "provider:github:ubuntu-latest");
console.log(fleetFirst, !!gh && gh.provider_name, !!build.cells["provider:github:ubuntu-latest"],
  ci.heads.some(t => t.includes("ubuntu-latest") && t.includes("External") && t.includes("GitHub-hosted")),
  ci.edges === ci.b.rows.length + 1, ci.fastest === ci.b.rows.length);
const dep = await run("window=30d&repo=acme/web&workflow=Deploy");
console.log(dep.b.machines.map(m => m.id).join(","), dep.ext.length === dep.b.machines.length, dep.edges);
process.exit(0);`)
	want := "true GitHub-hosted true true true true\n" +
		"provider:own-no-agent:staging-runner-1,provider:own-no-agent:staging-runner-2,provider:github:ubuntu-24.04-arm,provider:github:ubuntu-latest,provider:depot:depot-ubuntu-24.04-4 true 0"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
