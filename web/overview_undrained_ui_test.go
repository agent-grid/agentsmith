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

// #678: the cards count a machine undrained locally by what it is, so they
// never contradict the lists above them. The machines card says "draining" only
// for a drain that holds, and never without a Draining section; the section's
// heading counts the two kinds apart; and without a machine list the "N
// machines offline" line counts such a machine too.
func TestOverviewLocallyUndrainedCounts(t *testing.T) {
	t.Parallel()
	run := func(scenario, edit string) string {
		return runJS(t, strings.Replace(cardHarness, `const ov = await import`, mockScenario(scenario)+`const ov = await import`, 1)+`
const main = new Node("main"), ctx = { main, query: new URLSearchParams("window=24h"), params: {}, reload() {}, repaint() {}, setQuery() {} };
const d = await ov.load(ctx);
`+edit+`
ov.view(ctx, d);
const text = n => n.textContent.replace(/\s+/g, " ").trim(), out = { machines: "", held: "0 held on purpose", head: "no section", line: "no line" };
walk(main, n => {
  const s = (n.attrs && n.attrs["data-scope"]) || "";
  if (s === "tile:Machines online") out.machines = (text(n).match(/\d+ of \d+|\d+ (offline|draining)/g) || []).join(", ");
  if (s === "tile:Busy runners") out.held = (text(n).match(/\d+ ?offline|\d+ ?held on purpose/g) || []).join(", ");
  if (n.classList && n.classList.contains("draining-head")) out.head = text(n);
  if (n.classList && n.classList.contains("attention-item") && /\d machines? offline/.test(text(n))) out.line = text(n).match(/\d+ machines? offline/)[0];
});
console.log([out.machines, out.held, out.head, out.line].join(" | "));
process.exit(0);`)
	}
	for _, c := range []struct{ name, scenario, edit, want string }{
		{"offline", "undraineddown", "", "7 of 8, 1 offline | 5 offline | no section | no line"},
		{"offline, no machine list", "undraineddown", "d.machines = null;", "7 of 8, 1 offline | 5 offline | Undrained locally · 1 | 1 machine offline"},
		{"online, one runner down", "undrainedsome", "", "8 of 8 | 1 offline | Undrained locally · 1 | no line"},
		{"some drain, one undrained", "1", "", "2 of 7, 5 draining | 0 offline, 10 held on purpose | Draining · 5 · Undrained locally · 1 | no line"},
	} {
		if got := run(c.scenario, c.edit); got != c.want {
			t.Errorf("%s:\n%s\nwant:\n%s", c.name, got, c.want)
		}
	}
}

// #682: the waiting rows, their Why lines, the cards and "Runners by what jobs
// ask for" count the runners of a machine undrained locally, as the machine and
// runner counts do. One that drains is left out. The mock has no runner filter
// for the waiting jobs: the server's test has it.
func TestOverviewLocallyUndrainedWaiting(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, first, want string }{
		{"undrained locally", "", `match: 5 match, 1 idle, on build-1
row: A runner that can take them is free: GitHub should start one soon.
card: Idle, fits a waiting job 1 / 0 jobs no runner
labels: Runner idle: should start soon 5 4 1 2`},
		{"draining", `await api.drainMachine("m-1c5e9a37", "undrain");`, `match: none
row: No online runner can take them.
card: none / 2 jobs no runner
labels: No online runner can take these 0 0 0 2`},
	} {
		got := runJS(t, strings.Replace(cardHarness, `const ov = await import`, mockScenario("undrainedwaiting")+`const ov = await import`, 1)+`
const { api } = await import("./js/api.js");
`+c.first+`
const text = n => n.textContent.replace(/\s+/g, " ").trim(), out = { match: "none", row: "none", card: "none", labels: "none" };
const main = new Node("main"), ctx = { main, query: new URLSearchParams("window=24h"), params: {}, reload() {}, repaint() {}, setQuery() {} };
ov.view(ctx, await ov.load(ctx));
walk(main, n => {
  const s = text(n);
  if (n.classList && n.classList.contains("attention-item") && /jobs waiting/.test(s)) {
    out.match = (s.match(/\d+ match, [^;]*/) || ["none"])[0];
    out.row = (s.match(/(A runner that can|No online runner can)[^.]*\./) || [s])[0];
  }
  if (n.tag === "tr" && /size-l/.test(s)) out.labels = s.replace(/^.*?size-l /, "").replace(/ \d+m.*/, "");
  if (((n.attrs && n.attrs["data-scope"]) || "") === "tile:Busy runners") out.card = (s.match(/Idle, fits a waiting job \d+/) || ["none"])[0] + " / " + (s.match(/\d+ jobs? no runner/) || ["none"])[0];
});
console.log(Object.entries(out).map(([k, v]) => k + ": " + v).join("\n"));
process.exit(0);`)
		if got != c.want {
			t.Errorf("%s:\n%s\nwant:\n%s", c.name, got, c.want)
		}
	}
}
