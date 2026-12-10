package web

import "testing"

// Benchmarks compares fleet machines with external runners on the same
// job: one column per GitHub-hosted image and per unmanaged self-hosted
// runner, tagged External, after the fleet with a divider (#357).
func TestBenchmarksExternalColumns(t *testing.T) {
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
		"provider:github:ubuntu-24.04-arm,provider:github:ubuntu-latest,provider:depot:depot-ubuntu-24.04-4,provider:other:staging-runner-1,provider:other:staging-runner-2 true 0"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
