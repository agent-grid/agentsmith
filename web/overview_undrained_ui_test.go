package web

import (
	"strings"
	"testing"
)

// #670: a drain undone on the machine itself holds nothing, on the Overview
// too. Offline, the machine has the normal offline row and no Draining row;
// online it stays under Draining, and its runners that are down are named. A
// machine that really drains is only under Draining, and one stopped on
// purpose has no offline row. No machine is ever in neither.
func TestOverviewLocallyUndrainedMachine(t *testing.T) {
	t.Parallel()
	run := func(scenario, edit string) string {
		return runJS(t, strings.Replace(cardHarness, `const ov = await import`, mockScenario(scenario)+`const ov = await import`, 1)+`
const main = new Node("main"), ctx = { main, query: new URLSearchParams("window=24h"), params: {}, reload() {}, repaint() {}, setQuery() {} };
const d = await ov.load(ctx), m = (d.machines || []).find(x => x.display_name === "build-1"), sum = (d.ov.draining || []).find(x => x.machine_name === "build-1");
`+edit+`
ov.view(ctx, d);
const text = n => n.textContent.replace(/\s+/g, " ").trim(), rows = [];
(function walk(n, draining) {
  const s = (n.attrs && n.attrs["data-scope"]) || "";
  if (s === "draining") draining = true;
  if (n.classList && n.classList.contains("attention-item") && /build-1/.test(text(n)))
    rows.push((draining ? "draining: " : "attention: ") + text(n).replace(/ago.*/, "ago").replace(/\d+[dhms]( \d+[dhms])*/g, "T").replace(/\d\d:\d\d( [AP]M)?( [A-Z]+)?/g, "CLOCK").replace(/ ?(View machine|Dismiss).*/, ""));
  for (const k of n.kids || []) walk(k, draining);
})(main, false);
console.log(rows.join("\n") || "none");
process.exit(0);`)
	}
	const undrained = "draining: build-1 Undrained locally CLOCK"
	for _, c := range []struct{ name, scenario, edit, want string }{
		{"offline", "undraineddown", "", "attention: build-1 offline Last seen T ago"},
		{"online, one runner down", "undrainedsome", "", "attention: build-1-3 not listening on build-1\n" + undrained + " Until I undrain"},
		{"offline, marked stopped", "undraineddown", `m.stopped = { at: new Date().toISOString(), by: "user" };`, undrained + " last known CLOCK Until I undrain"},
		{"offline, agent refused", "undraineddown", `m.agent.rejected = { reason: "agent_too_new" };`, undrained + " last known CLOCK Until I undrain"},
		{"offline, no machine list", "undraineddown", `d.machines = null;`, undrained + " last known CLOCK Until I undrain"},
		{"offline, really draining", "undraineddown", `m.drain.state = sum.state = "draining";`, "draining: build-1 Draining last known CLOCK Until I undrain"},
		{"stopped on purpose, no drain", "heldmachine", "", "none"},
	} {
		if got := run(c.scenario, c.edit); got != c.want {
			t.Errorf("%s:\n%s\nwant:\n%s", c.name, got, c.want)
		}
	}
}
