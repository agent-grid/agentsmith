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
// The server's count of a marked machine's runners: no machine list is needed.
line("machine stopped", group, { total: 5, online: 1, busy: 0, reserved: 0, machine_stopped: 3 });
line("every reason", group, { total: 9, online: 2, busy: 0, reserved: 0, stopped: 1, draining: 2, machine_stopped: 3 });
process.exit(0);`)
	want := `group: 65 runners in this group · 60 online · 47 busy · 5 offline | warn: 5 offline
labels: 3 runners with these labels · 3 online · 1 busy · 1 reserved | warn: 
one label: 1 runner with this label · 1 online · 0 busy | warn: 
both: 2 runners in these groups with this label · 2 online · 0 busy | warn: 
all held: 65 runners in this group · 60 online · 47 busy · 5 held on purpose (service stopped) · 0 offline | warn: 
mixed: 8 runners in this group · 5 online · 1 busy · 2 held on purpose (service stopped) · 1 offline | warn: 1 offline
drained too: 9 runners in this group · 5 online · 1 busy · 3 held on purpose (2 service stopped, 1 machine draining) · 0 offline · 1 status unknown | warn: 
machine stopped: 5 runners in this group · 1 online · 0 busy · 3 held on purpose (machine stopped) · 1 offline | warn: 1 offline
every reason: 9 runners in this group · 2 online · 0 busy · 6 held on purpose (1 service stopped, 2 machine draining, 3 machine stopped) · 1 offline | warn: 1 offline`
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// Machines in the mock states: a machine whose runners are all held on
// purpose says so, with their number, never "0 of 0"; a cell says each thing
// once, and under a runner filter no cell says "matching". The row is the
// named machine's, without a filter and with the label filter.
func TestMachinesHeldRunners(t *testing.T) {
	t.Parallel()
	for scenario, want := range map[string][3]string{
		"heldall":   {"build-1", "5 runners all stopped on purpose", "5 runners with this label all stopped on purpose"},
		"heldmixed": {"build-1", "N of 2 2 online · 2 stopped on purpose · 1 offline", "5 runners with this label N busy of 2 online 2 stopped on purpose 1 offline"},
		"stopped":   {"build-1", "N of 4 4 online · 1 stopped on purpose", "5 runners with this label N busy of 4 online 1 stopped on purpose"},
		// None online, some stopped on purpose and the rest down: both numbers.
		"helddown": {"build-1", "5 runners 2 stopped on purpose 3 offline", "5 runners with this label none online 2 stopped on purpose 3 offline"},
		// The machine is marked stopped: held with and without the filter.
		"heldmachine": {"build-1", "5 runners machine stopped on purpose", "5 runners with this label machine stopped on purpose"},
		// A draining machine with nothing left running.
		"1": {"mini-3", "1 runner held: machine draining", "1 runner with this label held: machine draining"},
	} {
		label := "linux"
		if want[0] == "mini-3" {
			label = "macos"
		}
		got := runJS(t, strings.Replace(cardHarness, `const ov = await import`, mockScenario(scenario)+`const ov = await import`, 1)+waitForJS+`
const page = await import("./js/pages/machines.js");
// How many runners are busy moves with the mock's clock: the test reads the
// words and the other numbers, and writes N for that one.
const text = n => n.textContent.replace(/\s+/g, " ").trim().replace(/\b\d+ (of|busy of) (?=[1-9])/g, "N $1 ");
for (const filter of ["", "runner_labels=`+label+`"]) {
  const main = new Node("main"), ctx = { main, query: new URLSearchParams(filter), params: {}, reload() {}, repaint() {}, setQuery() {} };
  // The runner filter's counts come in the background: render once they are in.
  await page.load(ctx);
  await waitFor(() => ctx.runnerLabels.loaded, "runner filter counts");
  page.view(ctx, await page.load(ctx));
  let row = null;
  walk(main, n => { if (n.tag === "tr" && text(n).startsWith("`+want[0]+`")) row = n; });
  console.log((filter ? "filtered: " : "all: ") + text(row) + (/matching|\b0 of 0\b|with runners| 1 runners/i.test(text(main)) ? " BAD WORDS: " + text(main) : ""));
}
process.exit(0);`)
		all, filtered, _ := strings.Cut(got, "\n")
		// The row's status column says "online" too: count the cell's own words.
		if !strings.Contains(all, want[1]) || strings.Contains(got, "BAD WORDS") || !strings.Contains(filtered, want[2]) ||
			strings.Count(filtered, "stopped on purpose") > 1 || strings.Count(filtered, " busy of ") > 1 || strings.Count(filtered, " offline") > 1 {
			t.Errorf("?mock=%s: want %q, and filtered %q once each, and no \"0 of 0\" or \"matching\".\nThe page said:\n%s", scenario, want[1], want[2], got)
		}
	}
}

// #655: runners that are down on a machine that is up are a fault, and the
// Machines cell says so in the warning colour, without a filter too: one of
// five down, all five down, and one down beside two stopped on purpose. A
// machine undrained on the machine itself (box-3 in the default mock) is not
// held by its drain, with a filter or without, also once it is offline.
func TestMachinesOfflineRunnersWarn(t *testing.T) {
	t.Parallel()
	for scenario, want := range map[string][3]string{
		"downsome":  {"build-1", "N of 4 1 offline | warn: 1 offline", "5 runners with this label N busy of 4 online 1 offline | warn: 1 offline"},
		"downall":   {"build-1", "5 runners none online | warn: none online", "5 runners with this label none online 5 offline | warn: 5 offline"},
		"heldmixed": {"build-1", "N of 2 2 online · 2 stopped on purpose · 1 offline | warn: 1 offline", "5 runners with this label N busy of 2 online 2 stopped on purpose 1 offline | warn: 1 offline"},
		// Undrained locally: its runner serves, so nothing is held or down.
		"1": {"box-3", "N of 1 | warn: none", "1 runner with this label N busy of 1 online | warn: none"},
		// The same with a runner down, or all: a fault, never held by the drain.
		"undrainedsome": {"build-1", "N of 4 1 offline | warn: 1 offline", "5 runners with this label N busy of 4 online 1 offline | warn: 1 offline"},
		"undrainedall":  {"build-1", "5 runners none online | warn: none online", "5 runners with this label none online 5 offline | warn: 5 offline"},
		// Then the machine itself went down: offline, never held.
		"undraineddown": {"build-1", "– not available | warn: none", "5 runners with this label none online 5 offline | warn: none"},
	} {
		got := runJS(t, strings.Replace(cardHarness, `const ov = await import`, mockScenario(scenario)+`const ov = await import`, 1)+waitForJS+`
const page = await import("./js/pages/machines.js");
const text = n => n.textContent.replace(/\s+/g, " ").trim().replace(/\b\d+ (of|busy of) (?=[1-9])/g, "N $1 ");
for (const filter of ["", "runner_labels=linux"]) {
  const main = new Node("main"), ctx = { main, query: new URLSearchParams(filter), params: {}, reload() {}, repaint() {}, setQuery() {} };
  await page.load(ctx);
  await waitFor(() => ctx.runnerLabels.loaded, "runner filter counts");
  page.view(ctx, await page.load(ctx));
  let row = null, warn = [];
  walk(main, n => { if (n.tag === "tr" && text(n).startsWith("`+want[0]+`")) row = n; });
  const cell = row.kids.filter(k => k && k.tag === "td")[3];
  walk(cell, n => { if (n.classList && n.classList.contains("warn") && n.classList.contains("flag")) warn.push(text(n)); });
  // Its part in the jobs waiting now, last in the cell, hangs on the simulated
  // jobs (TestOverviewLocallyUndrainedWaiting has that).
  console.log(text(cell).replace(/ (Whole machine: )?\d+ idle can't take the waiting jobs.*$/, "") + " | warn: " + (warn.join(",") || "none"));
}
process.exit(0);`)
		if got != want[1]+"\n"+want[2] {
			t.Errorf("?mock=%s: the Busy runners cell without and with the filter:\n%s\nwant:\n%s\n%s", scenario, got, want[1], want[2])
		}
	}
}

// A machine marked as stopped on purpose (?mock=heldmachine) holds its five
// runners on every page: the server counts them, so the Overview's line and
// card, Capacity and Machines say the same, and none calls them offline.
func TestStopMarkedMachineIsHeldEverywhere(t *testing.T) {
	t.Parallel()
	got := runJS(t, strings.Replace(cardHarness, `const ov = await import`, mockScenario("heldmachine")+`const ov = await import`, 1)+liveCards+waitForJS+`
const cap = await import("./js/pages/capacity.js");
async function draw(page, q) {
  const main = new Node("main"), ctx = { main, query: new URLSearchParams(q), params: {}, reload() {}, repaint() {}, setQuery() {} };
  await page.load(ctx);
  await waitFor(() => ctx.runnerLabels.loaded, "runner filter counts");
  page.view(ctx, await page.load(ctx));
  return main;
}
function line(main) {
  let l = null, warn = [];
  walk(main, n => { if (n.attrs && n.attrs["data-scope"] === "runners-line") l = n; });
  walk(l, n => { if (has(n, "warn")) warn.push(text(n)); });
  return text(l).replace(/\d+ busy/, "N busy") + " | warn: " + (warn.join(",") || "none");
}
const busyCard = main => read(main, "Busy runners").face.filter(f => /offline|held/.test(f)).join(" | ");
console.log("card: " + busyCard(await draw(ov, "window=24h")));
console.log("card, filtered: " + busyCard(await draw(ov, "window=24h&runner_labels=linux")));
console.log("overview: " + line(await draw(ov, "window=24h&runner_labels=linux")));
console.log("capacity: " + line(await draw(cap, "runner_labels=linux")));
process.exit(0);`)
	want := `card: 0 offline | 5 held on purpose [muted]
card, filtered: 0 offline | 5 held on purpose [muted]
overview: 12 runners with this label · 7 online · N busy · 5 held on purpose (machine stopped) · 0 offline | warn: none
capacity: 12 runners with this label · 7 online · N busy · 5 held on purpose (machine stopped) · 0 offline | warn: none`
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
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
