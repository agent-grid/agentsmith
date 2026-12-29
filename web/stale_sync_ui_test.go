package web

import (
	"slices"
	"strings"
	"testing"
)

// Renders the Overview of a mock mode and reads it part by part.
const staleHarness = `
const { handle } = await import("./js/mock.js");
const squash = n => n.textContent.replace(/\s+/g, " ").trim();
const scopeText = (main, scope) => { const out = []; walk(main, n => { if (n.attrs && n.attrs["data-scope"] === scope) out.push(squash(n)); }); return out.join(" | "); };
async function overview(mode, tweak = () => {}) {
  const main = new Node("main");
  const ctx = { main, query: new URLSearchParams("window=1h"), reload() {}, repaint() {} };
  const d = await ov.load(ctx);
  d.ov = await handle("GET", "/api/ui/overview?window=1h", null, mode);
  d.machines = (await handle("GET", "/api/ui/machines", null, mode)).items;
  d.details = [];
  tweak(d.ov, d);
  ov.view(ctx, d);
  return main;
}
const livePanel = main => { let out = ""; walk(main, n => { if (n.tag === "section" && squash(n).startsWith("Live jobs")) out = squash(n); }); return out; };
const parts = main => ["tile:Waiting for a runner", "tile:Running", "tile:Busy runners", "github-paused", "capability-stale", "waiting-stale", "panel:Live jobs"]
  .map(k => k + ": " + (k.startsWith("panel:") ? livePanel(main) : scopeText(main, k))).join("\n");
`

// Words only a current sync may say.
var currentOnly = []string{"jobs no runner", "Nothing running or waiting", "should start", "waiting now"}

// #507: while GitHub sync is paused, the Overview keeps the last sync's 133
// waiting and 16 running, each said with its time, age and why, and says what
// is live. It never states a zero.
func TestPausedSyncOverview(t *testing.T) {
	t.Parallel()
	got := runJS(t, `globalThis.GH_STATE = "connected";`+cardHarness+staleHarness+`
console.log(parts(await overview("paused")));
process.exit(0);`)
	for _, want := range []string{
		"tile:Waiting for a runner: Jobs waiting", " 133 As of ", "; GitHub sync paused until ", "Oldest far too long: 57m 00s",
		"Had waited 2m 00s , as of ", "Had run ",
		"tile:Running: Jobs running", " 16 As of ",
		"1 idle 0 offline 0 jobs had no runner",
		"The limit is that user's, shared with every other tool",
		"capability-stale: Waiting jobs: As of ", "Runners and machines are live: the agents report them.",
		"waiting-stale: As of ", "Some may have started since.",
		"16 running · 133 waiting",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q", want)
		}
	}
	for _, bad := range append(currentOnly, "not confirmed", "runner 0 ", "Jobs running 0 ") {
		if strings.Contains(got, bad) {
			t.Errorf("a paused sync says %q", bad)
		}
	}
	if t.Failed() {
		t.Log(got)
	}
}

// Every way for a sync not to be current is said, also with no open job
// known, and without any sync there is no number at all.
func TestStaleSyncWithoutOpenJobs(t *testing.T) {
	t.Parallel()
	got := runJS(t, `globalThis.GH_STATE = "connected";`+cardHarness+staleHarness+`
const none = o => { o.running = []; o.live = { total: 0, waiting: 0, queued: 0, oldest_created_at: null, running: 0, running_fleet: 0, unconfirmed: 0 }; Object.assign(o.waiting, { jobs: 0, groups: [], idle_can_take: 0, idle_possible: 0, idle_cant_take: 0 }); o.capability = []; };
console.log(parts(await overview("paused", none)));
console.log("--");
console.log(parts(await overview("paused", o => { none(o); o.github = { configured: true, stale: true, last_error: "acme/web: list workflow runs: transport failure", last_success_at: o.github.last_success_at }; })));
console.log("--");
console.log(parts(await overview("paused", o => { none(o); o.github = { configured: false, stale: true }; delete o.waiting.as_of; })));
console.log("--");
console.log(parts(await overview("paused", o => { none(o); o.github = { configured: true, last_success_at: new Date().toISOString() }; delete o.waiting.stale; o.runners.busy = 0; delete o.live_runners; })));
process.exit(0);`)
	p := strings.Split(got, "\n--\n")
	if len(p) != 4 {
		t.Fatalf("output:\n%s", got)
	}
	for i, wants := range [][]string{
		{" 0 As of ", "GitHub sync paused until", "Nothing was running or waiting as of "},
		{"GitHub sync is failing", " 0 As of "},
		{"Not known: GitHub is not connected, and no sync has succeeded yet.", "– not available jobs had no runner", "Running and waiting jobs are not known"},
	} {
		for _, want := range wants {
			if !strings.Contains(p[i], want) {
				t.Errorf("state %d lacks %q in\n%s", i, want, p[i])
			}
		}
		for _, bad := range currentOnly {
			if strings.Contains(p[i], bad) {
				t.Errorf("state %d says %q in\n%s", i, bad, p[i])
			}
		}
	}
	if strings.Contains(p[2], "runner 0") || strings.Contains(p[2], "Jobs running 0") {
		t.Errorf("never synced shows a number:\n%s", p[2])
	}
	// A current sync still says it plainly.
	for _, want := range []string{" 0 jobs no runner", "Nothing running or waiting."} {
		if !strings.Contains(p[3], want) {
			t.Errorf("a current sync lacks %q in\n%s", want, p[3])
		}
	}
}

// Jobs, Machines and "Runners in this group now" mark last known jobs too; the
// runner counts are the agents' and never turn unknown with GitHub's groups.
func TestStaleSyncOtherPages(t *testing.T) {
	t.Parallel()
	got := runJS(t, `globalThis.GH_STATE = "connected";`+cardHarness+staleHarness+`
const jobs = await import("./js/pages/jobs.js");
const labels = await import("./js/runnerlabels.js");
const page = async (q, tweak = () => {}) => {
  const main = new Node("main");
  const res = await handle("GET", "/api/ui/jobs?" + q, null, "paused");
  const d = { window: "24h", filters: Object.fromEntries(new URLSearchParams(q)), sel: { repos: [], all: [], options: [] }, reposParam: "", items: res.items, next: "", stale: null, repos: [], machines: [], providers: [] };
  d.stale = (await import("./js/stale.js")).staleSync(res.github);
  tweak(d);
  jobs.view({ main, query: new URLSearchParams(q), setQuery() {}, reload() {} }, d);
  return main;
};
console.log("jobs: " + scopeText(await page("status=queued&limit=200"), "jobs-stale"));
console.log("empty: " + squash(await page("status=queued&branch=none")));
for (const n of [1, 2]) console.log("not confirmed: " + scopeText(await page("status=queued&limit=200", d => { d.stale = null; d.items = d.items.slice(0, n).map(j => ({ ...j, unconfirmed: true, last_known: false })); }), "jobs-unconfirmed"));
const o = await handle("GET", "/api/ui/overview?window=1h", null, "paused");
const inv = await handle("GET", "/api/ui/runner-labels?runner_groups=acme:41&runner_labels=size-s", null, "paused");
const sel = { selected: ["size-s"], groups: ["acme:41"], groupsStatus: inv.groups_status, matching: inv.matching, loaded: true, unreported: [], groupOptions: new Map() };
console.log("labels: " + squash(labels.summary(sel, o.waiting)));
// The page passes the overview the same filter scopes.
const scoped = await handle("GET", "/api/ui/overview?window=1h&runner_labels=size-s", null, "paused");
console.log("scoped: " + scoped.waiting.scoped + " " + squash(labels.summary({ ...sel, groups: [] }, scoped.waiting)));
const ms = (await handle("GET", "/api/ui/machines", null, "paused")).items;
console.log("machines: " + ms.every(m => m.waiting.stale && m.waiting.as_of));
// #538: the mock marks what the server marks, first and on each row.
const list = await handle("GET", "/api/ui/jobs?status=queued", null, "paused");
for (const [k, r] of [["overview", o], ["scoped overview", scoped], ["jobs", list]]) console.log("frozen " + k + ": " + (Object.keys(r)[0] === "jobs_frozen_since" && r.jobs_frozen_since === r.github.last_success_at));
const rows = [o, scoped].flatMap(r => [...r.waiting.groups, ...r.capability]);
console.log("rows: " + (rows.length > 0 && rows.every(r => r.stale === true)));
const cur = await handle("GET", "/api/ui/overview?window=1h", null, "waiting");
console.log("current: " + ("jobs_frozen_since" in cur || [...cur.waiting.groups, ...cur.capability].some(r => "stale" in r)));
process.exit(0);`)
	for _, want := range []string{
		"jobs: 133 open jobs below last known As of ", "They may have started or finished since.",
		"No matching jobs. Open jobs are last known, as of ",
		"it may have finished. Either its run is over and was not read again yet, or the last syncs did not see the job.\n",
		"they may have finished. Either their run is over and was not read again yet, or the last syncs did not see the jobs.\n",
		"12 runners in this group with this label · 12 online · 12 busy Runner states are live, from the agents. Runner group membership is as GitHub last verified it.",
		"106 jobs waiting as of ", "GitHub sync is not current.",
		"scoped: true Runners with this label now ",
		"machines: true",
		"frozen overview: true", "frozen scoped overview: true", "frozen jobs: true", "rows: true", "current: false",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q", want)
		}
	}
	if n := strings.Count(got, "106 jobs waiting as of "); n != 2 || strings.Contains(got, "not synced yet") {
		t.Errorf("the scoped overview lost the last sync's time (%d of 2 say it)", n)
	}
	if strings.Contains(got, "status unknown") {
		t.Error("a runner the agent reports reads as unknown")
	}
	if t.Failed() {
		t.Log(got)
	}
}

// #507: a runner group filter while GitHub is stale. Which runners belong to
// the group is last known, their states are the agents': the Machines rows
// keep the live busy and online counts and say when membership was verified.
// "status unknown" is only for a machine whose own agent did not report.
func TestStaleGroupMembershipKeepsLiveCountsOnMachines(t *testing.T) {
	t.Parallel()
	got := runJS(t, `globalThis.GH_STATE = "connected";`+cardHarness+staleHarness+`
const machines = await import("./js/pages/machines.js");
const labels = await import("./js/runnerlabels.js");
const items = (await handle("GET", "/api/ui/machines", null, "paused")).items;
const show = async (name, edit = () => {}) => {
  const inv = await handle("GET", "/api/ui/runner-labels?runner_groups=acme:41", null, "paused");
  edit(inv);
  const labelSel = { selected: [], groups: ["acme:41"], options: inv.options, groupsStatus: inv.groups_status, matching: inv.matching, byMachine: inv.by_machine, membershipAsOf: inv.membership_as_of || "", loaded: true, unreported: [], groupOptions: new Map() };
  const main = new Node("main");
  machines.view({ main, query: new URLSearchParams(), setQuery() {}, reload() {}, repaint() {} }, { items, sel: { repos: [], all: [], options: [] }, labelSel });
  const rows = [];
  walk(main, n => { if (n.classList && n.classList.contains("machine-label-match")) rows.push(squash(n)); });
  console.log(name + ": " + rows.join(" | "));
  if (name === "stale") console.log("notice: " + squash(labels.status({}, labelSel)));
};
await show("stale");
await show("no time", inv => { delete inv.membership_as_of; });
await show("agent silent", inv => { inv.by_machine[items[0].id] = { total: 6, online: 0, busy: 0, reserved: 0, unknown: 6, membership_last_known: 6 }; });
process.exit(0);`)
	lines := strings.Split(got, "\n")
	if len(lines) != 4 {
		t.Fatalf("output:\n%s", got)
	}
	// One cell has the live count first and, after it, when the membership
	// was verified; the machine's own note may stand between the two.
	cells := strings.Split(strings.TrimPrefix(lines[0], "stale: "), " | ")
	for _, want := range []string{"6 busy of 6 online", "4 busy of 5 online"} {
		if !slices.ContainsFunc(cells, func(cell string) bool {
			rest, live := strings.CutPrefix(cell, want+" ")
			return live && strings.Contains(rest, "group membership as of ") && !strings.Contains(cell, "status unknown")
		}) {
			t.Errorf("no cell starts with %q and then says \"group membership as of \": %q", want, lines[0])
		}
	}
	if strings.Contains(lines[0], "status unknown") || !strings.Contains(lines[1], "Busy and online counts are live, from the agents.") {
		t.Errorf("stale membership hides the agents' counts:\n%s\n%s", lines[0], lines[1])
	}
	if !strings.Contains(lines[2], "group membership as last verified") {
		t.Errorf("no time known: %s", lines[2])
	}
	if strings.Count(lines[3], "status unknown") != 1 || !strings.Contains(lines[3], "6 status unknown") {
		t.Errorf("a machine whose agent did not report: %s", lines[3])
	}
}

// #507: while sync is paused no wait grows into a warning. The same answer
// drawn five hours later has the same waits, tones and rows; only the age of
// the sync changes. Jobs that had waited a short time then never look late.
func TestPausedWaitsDoNotGrow(t *testing.T) {
	t.Parallel()
	got := runJS(t, `globalThis.GH_STATE = "connected";`+cardHarness+staleHarness+`
const real = Date.now;
const answer = (await handle("GET", "/api/ui/overview?window=1h", null, "paused"));
const synced = Date.parse(answer.github.last_success_at);
// Every wait is oldestMin at the last sync, at most.
function capped(o, oldestMin) {
  const cap = t => (t ? new Date(Math.max(Date.parse(t), synced - oldestMin * 60e3)).toISOString() : t);
  o.live.oldest_created_at = cap(o.live.oldest_created_at);
  for (const g of o.waiting.groups) g.oldest_created_at = cap(g.oldest_created_at);
  for (const c of o.capability) { c.oldest_created_at = cap(c.oldest_created_at); if (c.takeable_since) c.takeable_since = cap(c.takeable_since); }
  for (const j of o.running) if (j.status !== "in_progress") j.created_at = cap(j.created_at);
}
async function page(oldestMin, laterH) {
  const fixed = JSON.parse(JSON.stringify(answer));
  capped(fixed, oldestMin);
  Date.now = () => real() + laterH * 3600e3;
  const main = await overview("paused", o => { for (const k of Object.keys(o)) delete o[k]; Object.assign(o, fixed); });
  Date.now = real;
  const out = [];
  const tree = n => (n.kids.length && n.className ? "<" + n.className + ">" : "") + (n.kids.length ? n.kids.map(tree).join(" ") : n.textContent);
  walk(main, n => {
    const sc = n.attrs && n.attrs["data-scope"] || "", cls = n.classList;
    if (sc === "tile:Waiting for a runner" || sc === "tile:Busy runners" || /^queue/.test(sc) || cls && (cls.contains("capability-panel") || cls.contains("attention-item")) || n.tag === "section" && squash(n).startsWith("Live jobs")) out.push(tree(n));
  });
  return out.join("\n").replace(/\s+/g, " ").replace(/\d+[hms]( \d+[ms])? ago/g, "AGE ago")
    .replace(/\d+ [A-Z][a-z]{2}, (\d\d:\d\d PT)/g, "$1"); // another day says its date
}
for (const [name, min] of [["short", 8], ["long", 12]]) {
  const now = await page(min, 0), later = await page(min, 5);
  const text = now.replace(/<[^>]*>/g, "").replace(/\s+/g, " ");
  console.log(name + ": same " + (now === later) + ", waits " + new Set(text.match(/[Hh]ad waited \d+m \d+s/g)).has("had waited " + min + "m 00s") +
    ", long " + /long wait|far too long/.test(text) + ", row " + /Oldest had waited 12m 00s as of/.test(text) + ", clock " + /had waited \d+m 00s as of \d\d:\d\d PT/.test(text));
  if (now !== later) { let i = 0; while (now[i] === later[i]) i++; console.log(now.slice(Math.max(0, i - 200), i + 100) + "\n=>\n" + later.slice(Math.max(0, i - 200), i + 100)); }
}
process.exit(0);`)
	want := "short: same true, waits true, long false, row false, clock true\n" +
		"long: same true, waits true, long true, row true, clock true"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The Machines tooltip says when its jobs waited, too.
func TestMachineWaitingTipLastKnown(t *testing.T) {
	t.Parallel()
	got := runJS(t, `const w = await import("./js/waiting.js");
const mw = { match_runners: 2, match_busy: 1, possible_runners: 1, possible_busy: 0, pressure: [], idle: [{ reason: "release_only", runners: 1, reserved_label: "acme-release" }], stale: true, as_of: "2026-01-02T03:04:05Z" };
console.log(w.machineWaitingTip(mw).join("|"));`)
	want := "2 of its runners can take jobs that were waiting at the last GitHub sync, 1 busy.|" +
		"1 org runner may take jobs that were waiting at the last GitHub sync (group access not verified), 0 busy.|" +
		"1 idle is kept for releases (acme-release): can't take the jobs that were waiting at the last GitHub sync."
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// #507: a slowed sync whose data is over 15 minutes old, the next one due in
// three: last known, with when the next one comes.
func TestSlowedPastItsTimeSaysWhenNext(t *testing.T) {
	t.Parallel()
	got := runJS(t, `globalThis.GH_STATE = "connected";`+cardHarness+staleHarness+`
console.log(parts(await overview("paused", o => {
  const last = new Date(Date.now() - 15.1 * 60e3).toISOString();
  o.github = { configured: true, stale: true, last_success_at: last, slowed_by: "budget", next_sync_at: new Date(Date.now() + 2.5 * 60e3).toISOString() };
  o.waiting.as_of = last;
})));
process.exit(0);`)
	for _, want := range []string{"133 As of ", "15m ago; sync slowed to save GitHub requests: next in 3 min."} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q", want)
		}
	}
	for _, bad := range append(currentOnly, "sync paused") {
		if strings.Contains(got, bad) {
			t.Errorf("says %q", bad)
		}
	}
	if t.Failed() {
		t.Log(got)
	}
}

// Machine detail has no sync line of its own: with last known jobs in its
// table, one says as of when, since the rows' cells do not.
func TestMachineJobsSayAsOfWhen(t *testing.T) {
	t.Parallel()
	got := runJS(t, `globalThis.GH_STATE = "connected";`+cardHarness+staleHarness+`
const { jobsPanel } = await import("./js/pages/machine.js");
const now = Date.now(), ago = m => new Date(now - m * 60e3).toISOString();
const job = { id: 1, run_id: 1, name: "test", repo: "acme/web", workflow: "CI", status: "in_progress", created_at: ago(20), started_at: ago(15), queue_s: 300 };
for (const more of [{}, { unconfirmed: true, last_known: true, confirmed_at: ago(8) }]) console.log(squash(jobsPanel({ recent_jobs: [{ ...job, ...more }] }, "24h")));
process.exit(0);`)
	live, old, _ := strings.Cut(got, "\n")
	if strings.Contains(live, "last known") || !strings.Contains(live, "15m 00s") {
		t.Errorf("current: %s", live)
	}
	for _, want := range []string{"Open jobs are last known, as of ", "8m ago: GitHub sync is not current.", "Had run 7m 00s"} {
		if !strings.Contains(old, want) {
			t.Errorf("paused: lacks %q in %s", want, old)
		}
	}
}
