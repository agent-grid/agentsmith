package web

import (
	"strings"
	"testing"
)

// The runner filter's line says runners and what the filter picks, never
// "matching", and splits those that are not online into held on purpose and
// offline: only offline has the warning colour (#649).
func TestRunnersLineWording(t *testing.T) {
	t.Parallel()
	got := runJS(t, cardHarness+`
const labels = await import("./js/runnerlabels.js");
const walk2 = (n, f) => { f(n); for (const k of n.kids || []) walk2(k, f); };
const text = n => n.textContent.replace(/\s+/g, " ").trim();
function line(name, sel, counts, machines) {
  const s = { selected: [], groups: [], groupsStatus: "available", loaded: true, matching: counts, byMachine: {}, ...sel };
  const node = labels.summary(s, { groups: [] }, "", machines);
  let l = null, warn = [];
  walk2(node, n => { if (n.attrs && n.attrs["data-scope"] === "runners-line") l = n; });
  walk2(l, n => { if (n.classList && n.classList.contains("warn")) warn.push(text(n)); });
  const all = text(node);
  console.log(name + ": " + text(l) + " | warn: " + warn.join(",") + (/matching/i.test(all) ? " | SAYS MATCHING: " + all : ""));
}
const group = { groups: ["acme:11"] };
line("group", group, { total: 65, online: 60, busy: 47, reserved: 0 });
line("labels", { selected: ["linux", "x64"] }, { total: 3, online: 3, busy: 1, reserved: 1 });
line("one label", { selected: ["linux"] }, { total: 1, online: 1, busy: 0, reserved: 0 });
line("both", { groups: ["acme:11", "acme:12"], selected: ["linux"] }, { total: 2, online: 2, busy: 0, reserved: 0 });
line("all held", group, { total: 65, online: 60, busy: 47, reserved: 0, stopped: 5 });
line("mixed", group, { total: 8, online: 5, busy: 1, reserved: 0, stopped: 2 });
line("drained too", group, { total: 9, online: 5, busy: 1, reserved: 0, stopped: 2, draining: 1, unknown: 1 });
line("machine stopped", { ...group, byMachine: { "m-1": { total: 3, online: 0, busy: 0 }, "m-2": { total: 2, online: 1, busy: 0 } } },
  { total: 5, online: 1, busy: 0, reserved: 0 }, [{ id: "m-1", stopped: { at: "2026-01-01T00:00:00Z", by: "dashboard" } }, { id: "m-2" }]);
process.exit(0);`)
	want := `group: 65 runners in this group · 60 online · 47 busy · 5 offline | warn: 5 offline
labels: 3 runners with these labels · 3 online · 1 busy · 1 reserved | warn: 
one label: 1 runner with this label · 1 online · 0 busy | warn: 
both: 2 runners in these groups with this label · 2 online · 0 busy | warn: 
all held: 65 runners in this group · 60 online · 47 busy · 5 held on purpose (service stopped) · 0 offline | warn: 
mixed: 8 runners in this group · 5 online · 1 busy · 2 held on purpose (service stopped) · 1 offline | warn: 1 offline
drained too: 9 runners in this group · 5 online · 1 busy · 3 held on purpose (2 service stopped, 1 machine draining) · 0 offline · 1 status unknown | warn: 
machine stopped: 5 runners in this group · 1 online · 0 busy · 3 held on purpose (machine stopped) · 1 offline | warn: 1 offline`
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// Machines in the mock states: a machine whose runners are all stopped on
// purpose says so, with their number, never "0 of 0"; and under a runner
// filter no cell says "matching".
func TestMachinesHeldRunners(t *testing.T) {
	t.Parallel()
	for scenario, want := range map[string][2]string{
		"heldall":   {"5 runners, all stopped on purpose", "5 runners with this label, all stopped on purpose"},
		"heldmixed": {"N of 2 2 online · 2 stopped on purpose · 1 offline", "5 runners with this label N busy of 2 online 2 stopped on purpose 1 offline"},
		"stopped":   {"N of 4 4 online · 1 stopped on purpose", "5 runners with this label N busy of 4 online 1 stopped on purpose"},
	} {
		got := runJS(t, strings.Replace(cardHarness, `const ov = await import`, mockScenario(scenario)+`const ov = await import`, 1)+`
const page = await import("./js/pages/machines.js");
// How many runners are busy moves with the mock's clock: the test reads the
// words and the other numbers, and writes N for that one.
const text = n => n.textContent.replace(/\s+/g, " ").trim().replace(/\b\d+ (of|busy of) (?=[1-9])/g, "N $1 ");
for (const filter of ["", "runner_labels=linux"]) {
  const main = new Node("main"), ctx = { main, query: new URLSearchParams(filter), params: {}, reload() {}, repaint() {}, setQuery() {} };
  // The runner filter's counts come in the background: render once they are in.
  await page.load(ctx);
  await new Promise(r => setTimeout(r, 150));
  page.view(ctx, await page.load(ctx));
  let row = null;
  walk(main, n => { if (n.tag === "tr" && text(n).startsWith("build-1")) row = n; });
  console.log((filter ? "filtered: " : "all: ") + text(row) + (/matching/i.test(text(main)) ? " SAYS MATCHING: " + text(main) : ""));
}
process.exit(0);`)
		all, filtered, _ := strings.Cut(got, "\n")
		// Under the filter the cell says each thing once.
		if !strings.Contains(all, want[0]) || strings.Contains(got, "0 of 0") || strings.Contains(got, "MATCHING") || !strings.Contains(filtered, want[1]) ||
			strings.Count(filtered, "stopped on purpose") > 1 || strings.Count(filtered, " busy of ") > 1 || strings.Count(filtered, " offline") > 1 {
			t.Errorf("?mock=%s: want %q, and filtered %q once each, and no \"0 of 0\" or \"matching\".\nThe page said:\n%s", scenario, want[0], want[1], got)
		}
	}
}

// The Running card's two figures each open their own list, and the mock's
// lists have as many rows as the figures say.
func TestRunningFiguresMatchTheirLists(t *testing.T) {
	t.Parallel()
	got := runJS(t, strings.Replace(cardHarness, `const ov = await import`, mockScenario("finished")+`const ov = await import`, 1)+`
const { handle } = await import("./js/mock.js");
const o = await handle("GET", "/api/ui/overview?window=24h", null, "finished");
const rows = async status => (await handle("GET", "/api/ui/jobs?window=7d&limit=200&status=" + status, null, "finished")).items.length;
console.log(o.live.running, await rows("running"), o.live.probably_finished, await rows("likely_done"), await rows("in_progress"));
process.exit(0);`)
	f := strings.Fields(got)
	if len(f) != 5 || f[0] != f[1] || f[2] != f[3] || f[2] == "0" || f[4] == f[1] {
		t.Errorf("running, its rows, likely done, its rows, all in progress: %s", got)
	}
}
