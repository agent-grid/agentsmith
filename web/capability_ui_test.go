package web

import (
	"strings"
	"testing"
)

// Each row's state in words, with a shape that follows the wait.
func TestCapabilityState(t *testing.T) {
	t.Parallel()
	got := runJS(t, `const w = await import("./js/waiting.js");
const now = Date.parse("2026-01-02T12:00:00Z");
const ago = min => new Date(now - min * 60e3).toISOString();
const row = (name, runners, busy, more) => ({ name, labels: ["self-hosted"], runners, busy, possible: 0, waiting: 0, idle_can_take: 0,
  waiting_runners: 0, waiting_possible: 0, waiting_unmatched: 0, ...more, oldest_created_at: more.oldest ? ago(more.oldest) : null, takeable_since: more.since ? ago(more.since) : null });
// A waiting group of the rows' label set, spelled another way.
const grp = (repo, jobs, eligible, possible, possible_busy = 0) => ({ repo, jobs, labels: ["Self-Hosted"], eligible, eligible_busy: eligible, possible, possible_busy });
for (const c of [
  row("fresh", 2, 1, { waiting: 1, oldest: 2, waiting_runners: 2, idle_can_take: 1, since: 2 }),
  row("long", 2, 1, { waiting: 1, oldest: 12, waiting_runners: 2, idle_can_take: 1, since: 12 }),
  row("fresh beside older busy", 3, 2, { waiting: 3, oldest: 40, waiting_runners: 3, idle_can_take: 1, since: 1 }),
  row("fresh beside older without a runner", 2, 1, { waiting: 3, oldest: 40, waiting_runners: 2, waiting_unmatched: 1, idle_can_take: 1, since: 1 }),
  row("busy", 2, 2, { waiting: 1, oldest: 12, waiting_runners: 2 }),
  row("busy, one job without a runner", 2, 2, { waiting: 3, oldest: 12, waiting_runners: 2, waiting_unmatched: 1 }),
  row("busy, one job org only", 2, 2, { waiting: 3, oldest: 12, waiting_runners: 2, waiting_unmatched: 1, waiting_possible: 1, waiting_possible_busy: 1,
    groups: [grp("acme/web", 2, 2, 0), grp("acme/api", 1, 0, 1, 1)] }),
  row("busy, an idle org runner might", 2, 2, { waiting: 1, oldest: 12, waiting_runners: 2, possible: 2, waiting_possible: 2, waiting_possible_busy: 1, groups: [grp("acme/web", 1, 2, 2, 1)] }),
  row("busy, an idle org runner might take one job, nothing the other", 1, 1, { waiting: 2, oldest: 12, waiting_runners: 1, waiting_unmatched: 1, possible: 1, waiting_possible: 1,
    groups: [grp("acme/web", 1, 1, 1), grp("beta/app", 1, 0, 0), { ...grp("acme/other", 9, 0, 1), labels: ["self-hosted", "gpu"] }] }),
  row("busy, an idle org runner might for two repos", 1, 1, { waiting: 4, oldest: 12, waiting_runners: 1, waiting_unmatched: 2, possible: 1, waiting_possible: 1,
    groups: [grp("acme/web", 2, 1, 1), grp("acme/api", 1, 0, 1), grp("beta/app", 1, 0, 0)] }),
  row("busy, an idle org runner might for three repos", 1, 1, { waiting: 3, oldest: 12, waiting_runners: 1, possible: 1, waiting_possible: 1,
    groups: ["acme/web", "acme/api", "acme/docs"].map(r => grp(r, 1, 1, 1)) }),
  row("busy, an idle org runner might for many repos", 1, 1, { waiting: 40, oldest: 12, waiting_runners: 1, possible: 1, waiting_possible: 1,
    groups: Array.from({ length: 40 }, (_, i) => grp("acme/repo-" + i, 1, 1, 1)) }),
  row("org only for one job, nothing for the other", 0, 0, { waiting: 2, oldest: 12, waiting_unmatched: 2, possible: 1, waiting_possible: 1, groups: [grp("acme/web", 1, 0, 1), grp("beta/app", 1, 0, 0)] }),
  row("busy, idle elsewhere", 2, 1, { waiting: 1, oldest: 12, waiting_runners: 1 }),
  row("busy for other repos only", 2, 2, { waiting: 1, oldest: 40, waiting_unmatched: 1 }),
  row("idle for other repos only", 2, 0, { waiting: 1, oldest: 2, waiting_unmatched: 1 }),
  row("no runner", 0, 0, { waiting: 1, oldest: 31, waiting_unmatched: 1 }),
  row("org only", 0, 0, { waiting: 1, oldest: 3, waiting_unmatched: 1, possible: 2, waiting_possible: 2, groups: [grp("acme/web", 1, 0, 2)] }),
  row("org only, one idle", 0, 0, { waiting: 1, oldest: 12, waiting_unmatched: 1, possible: 3, possible_busy: 2, waiting_possible: 3, waiting_possible_busy: 2, groups: [grp("acme/web", 1, 0, 3, 2)] }),
  row("org only, all busy", 0, 0, { waiting: 1, oldest: 31, waiting_unmatched: 1, possible: 2, possible_busy: 2, waiting_possible: 2, waiting_possible_busy: 2, groups: [grp("acme/web", 1, 0, 2, 2)] }),
  row("org only, one, busy", 0, 0, { waiting: 1, oldest: 3, waiting_unmatched: 1, possible: 1, possible_busy: 1, waiting_possible: 1, waiting_possible_busy: 1, groups: [grp("acme/web", 1, 0, 1, 1)] }),
  row("able for another repo, might for the waiting one", 1, 0, { waiting: 1, oldest: 3, waiting_unmatched: 1, waiting_possible: 1, groups: [grp("acme/web", 1, 0, 1)] }),
  row("another org's runners", 0, 0, { waiting: 1, oldest: 3, waiting_unmatched: 1, possible: 2 }),
  row("free", 2, 1, {}), row("taken", 2, 2, {}), row("gone", 0, 0, {}), row("org", 0, 0, { possible: 1 }),
]) console.log(c.name + " = " + w.capabilityState(c, { groups: c.groups || [] }, now).join(": "));
console.log(JSON.stringify([w.capabilityNotes({ capability_more: 0, capability_unlabelled: 0 }), w.capabilityNotes({ capability_more: 1, capability_unlabelled: 1 })]));`)
	want := strings.Join([]string{
		"fresh = queued: Runner idle: should start soon",
		"long = warn: Runner idle, job still waiting",
		"fresh beside older busy = fail: Runner idle for some, older jobs still wait",
		"fresh beside older without a runner = fail: Runner idle for some, older jobs still wait · no runner for 1 of the 3",
		"busy = warn: All busy",
		"busy, one job without a runner = warn: All busy · no runner for 1 of the 3",
		"busy, one job org only = warn: All busy · no runner is sure to take 1 of the 3",
		"busy, an idle org runner might = warn: All busy · 1 idle org runner might take acme/web's job",
		"busy, an idle org runner might take one job, nothing the other = warn: All busy · no runner for 1 of the 2 · 1 idle org runner might take acme/web's job",
		"busy, an idle org runner might for two repos = warn: All busy · no runner is sure to take 1 of the 4 · no runner for 1 of the 4 · 1 idle org runner might take jobs of acme/web and acme/api",
		"busy, an idle org runner might for three repos = warn: All busy · 1 idle org runner might take jobs of acme/web, acme/api and 1 more",
		"busy, an idle org runner might for many repos = warn: All busy · 1 idle org runner might take jobs of acme/repo-0, acme/repo-1 and 38 more",
		"org only for one job, nothing for the other = warn: An org runner that matches is idle; group access not verified · no runner for 1 of the 2",
		"busy, idle elsewhere = warn: Busy: the idle ones serve other repos",
		"busy for other repos only = fail: No runner can take these: those with these labels serve other repos",
		"idle for other repos only = queued: No runner can take these: those with these labels serve other repos",
		"no runner = fail: No online runner can take these",
		"org only = queued: 2 org runners that match are idle; group access not verified",
		"org only, one idle = warn: An org runner that matches is idle; group access not verified",
		"org only, all busy = fail: Both org runners that match are busy; group access not verified",
		"org only, one, busy = queued: The org runner that matches is busy; group access not verified",
		"able for another repo, might for the waiting one = queued: An org runner that matches is idle; group access not verified",
		"another org's runners = queued: No online runner can take these",
		"free = pass: Runner free",
		"taken = running: All busy",
		"gone = offline: No online runner can take these",
		"org = neutral: Only org runners match; group access not verified",
		`[[],["1 more label set not shown.","1 job asked for no label (for example a runner group), so it is not in this table."]]`,
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// A row's org runners whose group access is not verified are said in words
// in every cell, never by a colour alone.
func TestPossibleCells(t *testing.T) {
	t.Parallel()
	got := runJS(t, `const w = await import("./js/waiting.js");
for (const c of [
  { possible: 0, waiting: 1, waiting_possible: 0 },
  { possible: 3, possible_busy: 2, waiting: 0, waiting_possible: 0 },
  { possible: 3, possible_busy: 2, waiting: 1, waiting_possible: 3 },
  { runners: 0, possible: 3, possible_busy: 0, waiting: 2, waiting_possible: 1 },
  // Another org's: the one that might can be among the 2 that are able.
  { runners: 2, possible: 3, possible_busy: 0, waiting: 1, waiting_possible: 1 },
  { runners: 2, possible: 3, possible_busy: 0, waiting: 1, waiting_possible: 0 },
  { possible: 0, waiting: 2, waiting_possible: 2 },
  { runners: 2, possible: 1, possible_busy: 0, waiting: 1, waiting_possible: 3 },
]) console.log(Object.entries(w.possibleCells(c) || { none: "" }).map(e => e.join("=")).join(" | "));`)
	want := strings.Join([]string{
		"none=",
		"match=+3 not verified | busy=+2 not verified | idle=+1 not verified",
		"match=+3 not verified | busy=+2 not verified | idle=+1 not verified",
		"match=+3 not verified (1 for the waiting jobs) | idle=+3 not verified",
		"match=+3 not verified; 1 might take the waiting job | idle=+3 not verified",
		"match=+3 not verified (0 for the waiting job) | idle=+3 not verified",
		"match=2 of them not verified for the waiting jobs",
		"match=+1 not verified; 3 might take the waiting job | idle=+1 not verified",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// ?mock=orgfleet (#499): every runner is an org runner. The Overview's
// groups, the rows, the Busy runners sentence, Routing and Machines agree on
// which are able (group verified) and which only might.
func TestMockOrgFleet(t *testing.T) {
	t.Parallel()
	got := runJS(t, mockPrelude+`
const w = await import("./js/waiting.js");
const get = p => handle("GET", p, null, "orgfleet");
const ov = await get("/api/ui/overview?window=24h");
for (const g of ov.waiting.groups) console.log(g.ask.labels.join(), g.cause, g.eligible + "/" + g.eligible_busy, g.possible + "/" + g.possible_busy, w.matchWords(g));
const rt = await get("/api/ui/repos/acme/web/routing");
for (const j of rt.items) console.log(j.job, j.eligible_runners, j.possible_runners, j.machines.map(m => m.machine + ":" + (m.eligible_runners || m.reason)).join(" "));
const ms = await get("/api/ui/machines");
for (const m of ms.items) console.log(m.display_name, w.machineWaitingWords(m.waiting).replace(/\u2011/g, "-"));
const lab = await get("/api/ui/runner-labels?runner_groups=acme:22");
console.log(lab.group_options.map(g => g.name).join(), lab.matching.total, (await get("/api/ui/runner-labels?runner_groups=acme:22&repos=acme/web")).matching.total);
process.exit(0);`)
	want := strings.Join([]string{
		"gpu org_only 0/0 2/1 2 org runners may match, 1 idle, on gpu-1",
		"mac-ci busy 2/2 0/0 2 match, both busy, on mac-1",
		"big org_only 0/0 2/2 2 org runners may match, both busy, on build-2",
		"e2e (safari) 2 0 mac-1:2 build-1:label_mismatch build-2:label_mismatch gpu-1:label_mismatch",
		"lint 3 0 build-1:3 mac-1:label_mismatch build-2:label_mismatch gpu-1:label_mismatch",
		"build 0 2 mac-1:label_mismatch build-1:label_mismatch build-2:org_runner gpu-1:label_mismatch",
		"train 0 2 mac-1:label_mismatch build-1:label_mismatch build-2:label_mismatch gpu-1:org_runner",
		"bench 0 1 mac-1:label_mismatch build-1:label_mismatch build-2:org_runner gpu-1:label_mismatch",
		"mac-1 2 match the waiting jobs, both busy",
		"build-1 1 idle can't take the waiting jobs: they need the gpu label",
		"build-2 2 org runners may match the waiting jobs, both busy",
		"gpu-1 2 org runners may match the waiting jobs, 1 idle",
		"ci,lab 5 0",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The panel on the page, from the mock states; hidden for a server without Overview.capability.
func TestCapabilityPanel(t *testing.T) {
	t.Parallel()
	got := runJS(t, `globalThis.GH_STATE = "connected";`+cardHarness+`
const { handle } = await import("./js/mock.js");
const txt = n => (n ? n.textContent.replace(/\s+/g, " ").trim() : "none");
async function show(name, mode, tweak = () => {}, filter = "") {
  const main = new Node("main");
  const ctx = { main, query: new URLSearchParams("window=24h"), reload() {} };
  const d = await ov.load(ctx);
  d.ov = await handle("GET", "/api/ui/overview?window=24h" + filter, null, mode);
  tweak(d.ov);
  ov.view(ctx, d);
  const rows = [], notes = [];
  walk(main, n => {
    if (name === "orgfleet" && n.classList && n.classList.contains("capability-panel")) walk(n, x => {
      if (x.tag === "th") rows.push([txt(x), x.attrs["aria-label"], x.attrs.title, x.classList.contains("opt") ? "hidden when narrow" : ""].filter(Boolean).join(" = "));
      if (x.classList && x.classList.contains("table-wrap")) rows.push("scrolls: " + [x.attrs.tabindex, x.attrs.role, x.attrs["aria-label"]].join(", "));
    });
    const sc = n.attrs && n.attrs["data-scope"] || "";
    if (sc.startsWith("capability:")) rows.push(n.kids.map(txt).join(" | "));
    if (sc === "capability-note") notes.push(txt(n));
  });
  console.log([name, ...rows, ...notes].join("\n  ").replace(/\d+m \d+s/g, "T"));
}
await show("idlematch", "idlematch");
await show("waiting", "waiting");
await show("orgbusy", "orgbusy", o => { o.capability_more = 2; });
await show("orgfleet", "orgfleet");
await show("unknownlabels", "unknownlabels");
await show("only unlabelled", "waiting", o => { o.capability = []; o.capability_unlabelled = 4; });
await show("nothing asked", "waiting", o => { o.capability = []; });
await show("scoped", "waiting", () => {}, "&runner_labels=linux");
await show("older server", "waiting", o => { delete o.capability; });
process.exit(0);`)
	want := `idlematch
  Linux big | Runner idle, job still waiting | 2 | 1 | 1 | 1 | T | 75
  Linux size-s | No runner can take these: those with these labels serve other repos | 1 (0 for the waiting job) | 0 | 1 | 1 | T | 75
  Linux gpu | No online runner can take these | 0 | 0 | 0 | 1 | T | 0
  Linux X64 | All busy | 1 | 1 | 0 | 0 | – not available | 62
  2 jobs asked for no label (for example a runner group), so they are not in this table.
waiting
  macOS mac-ci | All busy | 2 | 2 | 0 | 6 | T | 100
  Linux X64 | All busy | 2 | 2 | 0 | 0 | – not available | 62
  macOS ARM64 acme-release | Runner free | 1 | 0 | 1 | 0 | – not available | 50
orgbusy
  gpu | The org runner that matches is busy; group access not verified | 0 +1 not verified | 0 +1 not verified | 0 | 2 | T | 212
  Not verified: org runners that match, whose runner group access to the repo is not verified.
  2 more label sets not shown.
orgfleet
  scrolls: 0, region, Runners by what jobs ask for, table
  Jobs ask for
  State
  Runners = Runners with these labels = Runners with these labels
  Busy
  Idle
  Waiting = Jobs waiting = Jobs waiting
  Oldest wait
  Jobs, 24h = Jobs, last 24h = Jobs, last 24h
  Linux gpu | An org runner that matches is idle; group access not verified | 0 +2 not verified | 0 +1 not verified | 0 +1 not verified | 1 | T | 30
  macOS mac-ci | All busy | 2 | 2 | 0 | 3 | T | 30
  Linux big | Both org runners that match are busy; group access not verified | 0 +2 not verified | 0 +2 not verified | 0 | 1 | T | 30
  Linux X64 size-s | Runner free | 3 | 2 | 1 | 0 | – not available | 92
  Linux bench | Only org runners match; group access not verified | 0 +1 not verified | 0 | 0 +1 not verified | 0 | – not available | 30
  Not verified: org runners that match, whose runner group access to the repo is not verified.
unknownlabels
  Linux X64 | 1 runner that might match is idle; labels not known | 0 +2 labels not known | 0 +1 labels not known | 0 +1 labels not known | 1 | T | 50
  release-linux | All busy · 1 idle runner might take acme/web's job | 1 +1 labels not known | 1 | 0 +1 labels not known | 1 | T | 50
  signing-linux | Runner free | 1 +2 labels not known | 0 +1 labels not known | 1 +1 labels not known | 0 | – not available | 81
  Linux X64 size-s | Runner free | 2 | 1 | 1 | 0 | – not available | 31
  Labels not known: GitHub did not give AgentSmith the runner's labels. It then counts as able only for a job whose labels are all on jobs it ran in the last 30 days, and as possible for any other. The labels of 2 runners are not known: GitHub refuses AgentSmith the runner list of acme/web: its credential needs admin access to the repo (for a GitHub App, Administration: read).
only unlabelled
  4 jobs asked for no label (for example a runner group), so they are not in this table.
nothing asked
scoped
  macOS mac-ci | No online runner in this filter can take these | 0 | 0 | 0 | 6 | T | 100
  Linux X64 | All busy | 2 | 2 | 0 | 0 | – not available | 62
  1 label set that no runner in this filter matches and no job waits for is not shown.
older server`
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The panel is detail, so it comes after the job tables; only the on-demand
// dry run's line is below it.
func TestCapabilityPanelIsAfterRecentJobs(t *testing.T) {
	t.Parallel()
	got := runJS(t, `globalThis.GH_STATE = "connected";`+strings.Replace(cardHarness, `const ov = await import`, mockScenario("burst")+`const ov = await import`, 1)+`
const { handle } = await import("./js/mock.js");
const main = new Node("main");
const ctx = { main, query: new URLSearchParams("window=24h"), reload() {} };
const d = await ov.load(ctx);
d.ov = await handle("GET", "/api/ui/overview?window=24h", null, "burst");
ov.view(ctx, d);
const name = n => {
  let h2 = "";
  walk(n, x => { if (!h2 && x.tag === "h2") h2 = x.textContent.trim(); });
  return n.attrs["data-scope"] === "on-demand-line" ? "on-demand line" : h2;
};
console.log(main.kids.slice(-4).map(name).join("\n"));
process.exit(0);`)
	want := "Live jobs\nRecent completed jobs\nRunners by what jobs ask for\non-demand line"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
