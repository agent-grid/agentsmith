package web

import (
	"regexp"
	"strings"
	"testing"
)

// #602: the Busy runners card's words. The fixture is the state it was
// reported from: three label sets, the largest not the oldest, and 9 idle
// runners that all lack chromium.
const sentencePage = `
const { handle } = await import("./js/mock.js");
const txt = n => n.textContent.replace(/\s+/g, " ").trim();
async function busyCard(mode, filter = "", tweak = () => {}) {
  const main = new Node("main");
  const ctx = { main, query: new URLSearchParams("window=24h"), reload() {}, repaint() {} };
  const d = await ov.load(ctx);
  d.ov = await handle("GET", "/api/ui/overview?window=24h&" + filter, null, mode);
  d.machines = null; d.details = [];
  tweak(d.ov);
  ov.view(ctx, d);
  let tile = null, waiting = "";
  walk(main, n => { if (n.attrs && n.attrs["data-scope"] === "tile:Busy runners") tile = n; });
  walk(main, n => { if (n.attrs && n.attrs["data-scope"] === "tile:Waiting for a runner") walk(n, k => { if (k.classList && k.classList.contains("stat-value")) waiting = txt(k); }); });
  const pick = f => { const out = []; walk(tile, n => { if (f(n)) out.push(txt(n)); }); return out; };
  return { waiting, say: pick(n => n.classList && n.classList.contains("stat-say")).join(""), more: pick(n => n.attrs && n.attrs["data-scope"] === "runners-more").join(""),
    details: pick(n => n.classList && n.classList.contains("stat-note")), scope: d.ov.runner_scope };
}
`

func TestBusyRunnersCardLabelSets(t *testing.T) {
	got := runJS(t, `globalThis.GH_STATE = "connected";`+cardHarness+sentencePage+`
for (const filter of ["", "runner_groups=acme:31"]) {
  const c = await busyCard("labelsets", filter);
  console.log([c.say, c.more, ...c.details].join("\n"));
}
process.exit(0);`)
	const rest = "54 of the jobs ask for general-ci and chromium; 21 more are in 2 other label sets. The oldest job has waited 1h 45m: far too long. " +
		"It asks for chromium, macOS and pr-storybook, and the 3 runners with those labels are all busy, on mac-1, which is overloaded."
	want := strings.Join([]string{
		"75 jobs are waiting for a runner. 9 runners are idle, but none of them has the chromium label.",
		rest,
		"acme/web's 7 waiting need macOS · chromium · pr-storybook: 3 match, all busy, on mac-1, which is overloaded (+2 other groups)",
		"9 idle runners can't take them: 9 are Linux X64",
		"75 jobs are waiting for a runner. 9 runners in this filter are idle, but none of them has the chromium label.",
		strings.Replace(rest, "3 runners with", "3 runners in this filter with", 1),
		"acme/web's 7 waiting need macOS · chromium · pr-storybook: 3 runners in this filter match, all busy, on mac-1, which is overloaded (+2 other groups)",
		"9 idle runners in this filter can't take them: 9 are Linux X64",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The two cards side by side never disagree (#605 review): jobs that ask for
// GitHub-hosted runners, or name no labels, are in both numbers, however fresh,
// and the card says how many of them it is about.
func TestBusyRunnersCardCountsLikeTheWaitingCard(t *testing.T) {
	got := runJS(t, `globalThis.GH_STATE = "connected";`+cardHarness+sentencePage+`
const { openTotals } = await import("./js/mock_waiting.js");
const at = s => new Date(Date.now() - s * 1000).toISOString();
const g = (jobs, labels, more) => ({ repo: "acme/web", labels, jobs, oldest_created_at: at(60), hosted: false, eligible: 0, eligible_busy: 0, possible: 0, ...more });
const hosted = g(30, ["ubuntu-latest"], { hosted: true, cause: "hosted" });
const gpu = g(2, ["self-hosted", "gpu"], { cause: "busy", eligible: 2, eligible_busy: 2, matching: [{ machine: "build-1", runners: 2, busy: 2, pressure: [] }], idle: [{ reason: "missing_labels", runners: 3, missing: ["gpu"] }] });
const show = async (name, groups, live, more = {}) => {
  const jobs = Array.from({ length: live }, (_, i) => ({ id: i + 1, repo: "acme/web", name: "unit", workflow: "CI", status: "queued", created_at: at(60) }));
  const c = await busyCard("waiting", "", o => { o.running = jobs; o.live = openTotals(jobs); o.runners = { total: 5, online: 5, busy: 2, offline: 0, draining: 0 };
    o.waiting = { jobs: live, idle_runners: 3, idle_can_take: 0, idle_possible: 0, groups, ...more }; if (more.scoped) o.runner_scope = { labels: ["linux"], groups: [], scoped: true, shared_machines: 0 }; });
  console.log((name + ": " + c.waiting + " | " + c.say + (c.more ? " / " + c.more : "")).replace(/\d+m \d+s/g, "T"));
};
await show("hosted beside", [gpu, hosted], 32);
await show("one of three", [{ ...gpu, jobs: 1 }, g(2, [], { cause: "labels_unknown" })], 3);
await show("filter", [gpu, hosted, g(4, ["self-hosted", "macOS"], { cause: "no_match", eligible_outside: 2 })], 36, { scoped: true });
await show("filter, only others", [hosted, g(4, ["self-hosted", "macOS"], { cause: "no_match" })], 34, { scoped: true });
await show("read at another moment", [gpu, hosted], 33);
await show("none left", [gpu], 0);
await show("another moment, one own", [{ ...gpu, jobs: 1 }], 2);
await show("another moment, one hosted", [{ ...hosted, jobs: 1 }], 2);
await show("another moment, one unlabelled", [g(1, [], { cause: "labels_unknown" })], 2);
await show("another moment, one out of reach", [g(1, ["self-hosted", "macOS"], { cause: "no_match" })], 2, { scoped: true });
const long = { jobs: 1, oldest_created_at: at(720) };
await show("one own, long", [{ ...gpu, ...long }, hosted], 31);
await show("one own, long, none idle", [{ ...gpu, ...long, idle: [] }, hosted], 31, { idle_runners: 0 });
process.exit(0);`)
	want := strings.Join([]string{
		"hosted beside: 32 | 32 jobs are waiting for a runner, 2 of them for your own runners. 3 runners are idle, but none of them has the gpu label. / Those 2 ask for gpu. The 2 runners that can take them are both busy, on build-1. 30 other jobs ask for GitHub-hosted runners.",
		"one of three: 3 | 3 jobs are waiting for a runner, 1 of them for your own runners. 3 runners are idle, but none of them has the gpu label. / That one asks for gpu. The 2 runners that can take it are both busy, on build-1. 2 other jobs name no labels, so what they ask for is not known.",
		"filter: 36 | 36 jobs are waiting for a runner, 2 of them for runners in this filter. 3 runners in this filter are idle, but none of them has the gpu label. / The 2 runners in this filter that can take them are both busy, on build-1. 30 other jobs ask for GitHub-hosted runners. 4 other jobs are waiting, and none of the online runners in this filter can take them, but runners outside the filter can.",
		"filter, only others: 34 | 34 jobs are waiting for a runner. 30 ask for GitHub-hosted runners. / 4 other jobs are waiting, and none of the online runners in this filter can take them.",
		"read at another moment: 33 | Jobs are waiting for a runner, 2 of them for your own runners. 3 runners are idle, but none of them has the gpu label. / Those 2 ask for gpu. The 2 runners that can take them are both busy, on build-1. 30 other jobs ask for GitHub-hosted runners.",
		"none left: 0 | 3 runners are idle.",
		"another moment, one own: 2 | Jobs are waiting for a runner, 1 of them for your own runners. 3 runners are idle, but none of them has the gpu label. / That one asks for gpu. The 2 runners that can take it are both busy, on build-1.",
		"another moment, one hosted: 2 | Jobs are waiting for a runner. 1 asks for GitHub-hosted runners.",
		"another moment, one unlabelled: 2 | Jobs are waiting for a runner. 1 names no labels, so what it asks for is not known: it may ask for a runner group.",
		"another moment, one out of reach: 2 | Jobs are waiting for a runner. None of the online runners in this filter can take 1 of them.",
		"one own, long: 31 | 31 jobs are waiting for a runner, 1 of them for your own runners. 3 runners are idle, but none of them has the gpu label. / That one asks for gpu and has waited T: a long wait. The 2 runners that can take it are both busy, on build-1. 30 other jobs ask for GitHub-hosted runners.",
		"one own, long, none idle: 31 | 31 jobs are waiting for a runner, 1 of them for your own runners. The 2 runners that can take that one are both busy, on build-1. / That job has waited T: a long wait. 30 other jobs ask for GitHub-hosted runners.",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The panel's row under a filter: each claim about runners names it, also
// beside the clause for the jobs that have none.
func TestCapabilityRowNamesTheFilter(t *testing.T) {
	got := runJS(t, `const w = await import("./js/waiting.js");
const now = Date.parse("2026-01-02T12:00:00Z"), labels = ["self-hosted", "gpu"], at = new Date(now - 60e3).toISOString();
const row = more => ({ labels, runners: 0, busy: 0, possible: 2, waiting: 3, waiting_runners: 0, waiting_possible: 2, waiting_possible_busy: 2, waiting_unmatched: 3, idle_can_take: 0, oldest_created_at: at, ...more });
const groups = [{ repo: "acme/web", labels, jobs: 2, eligible: 0, possible: 2, oldest_created_at: at }, { repo: "acme/api", labels, jobs: 1, eligible: 0, possible: 0, oldest_created_at: at }];
for (const more of [{}, { waiting_possible_busy: 1 }, { waiting_labels_unknown: 2, waiting_labels_unknown_busy: 2 }]) for (const scoped of [true, false]) console.log(w.capabilityState(row(more), { scoped, groups }, now)[1]);`)
	want := strings.Join([]string{
		"Both org runners in this filter that match are busy; group access not verified · no runner in this filter for 1 of the 3",
		"Both org runners that match are busy; group access not verified · no runner for 1 of the 3",
		"An org runner in this filter that matches is idle; group access not verified · no runner in this filter for 1 of the 3",
		"An org runner that matches is idle; group access not verified · no runner for 1 of the 3",
		"Both runners in this filter that might match are busy; labels not known · no runner in this filter for 1 of the 3",
		"Both runners that might match are busy; labels not known · no runner for 1 of the 3",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// ?mock=mixedidle (#607): idle runners kept from the jobs for four different
// reasons. The label all of them lack is named, two when all lack both, and
// none as soon as one idle runner has it or may have it.
func TestBusyRunnersCardMixedReasons(t *testing.T) {
	got := runJS(t, `globalThis.GH_STATE = "connected";`+cardHarness+sentencePage+`
for (const filter of ["", "runner_groups=acme:41"]) {
  const c = await busyCard("mixedidle", filter);
  console.log([c.say, c.more, ...c.details].join("\n"));
}
const w = await import("./js/waiting.js"), { classify } = await import("./js/mock_waiting.js");
const now = Date.now(), story = ["chromium", "macOS", "pr-storybook"];
const jobs = [...Array.from({ length: 14 }, () => ({ repo: "acme/web", labels: story, created: now - 60e3 })), { repo: "acme/web", labels: ["general-ci", "chromium", "macOS"], created: now - 30e3 }];
const r = (scope, labels, more) => ({ machine_id: "m_1", machine: "build-1", os: "Linux", arch: "X64", scope, labels, busy: false, ...more });
const mac = r("acme/web", ["self-hosted", "macOS", "ARM64", "general-ci", ...story], { busy: true });
const linux = r("acme/web", ["self-hosted", "Linux", "X64", "chromium"]), bare = r("acme/web", ["bench"]);
const away = r("acme/api", ["self-hosted", "Windows", "X64", "pr-storybook"]), release = r("acme/web", ["self-hosted", "Windows", "X64", "acme-release"]);
const say = (name, idle, scoped) => {
  const { waiting } = classify([mac, ...idle], jobs, now);
  console.log(name + ": " + new Set(waiting.groups.flatMap(g => g.idle.map(it => it.reason))).size + " reasons | " + w.runnersSentence({ ...waiting, ...(scoped ? { scoped } : {}) }, { idle: idle.length, busy: 1, waiting: true, now }).text);
};
for (const scoped of [false, true]) {
  say("all lack one", [linux, bare, away, release], scoped);
  say("all lack two", [linux, bare, release], scoped);
  say("a release runner has it", [linux, bare, away, release, r("acme/web", ["self-hosted", "macOS", "ARM64", "acme-release"])], scoped);
  say("another repo's runner has it", [linux, bare, r("acme/api", ["self-hosted", "macOS", "ARM64"])], scoped);
  say("one's labels are not known", [linux, bare, r("acme/api", ["self-hosted"], { unknown: "no_access" })], scoped);
}
process.exit(0);`)
	want := strings.Join([]string{
		"15 jobs are waiting for a runner. 11 runners are idle, but none of them has the macOS label.",
		"14 of the jobs ask for chromium, macOS and pr-storybook; 1 more asks for general-ci, chromium and macOS. The oldest job has waited T: far too long. It asks for chromium, macOS and pr-storybook, and the 3 runners that can take it are all busy, on mac-1, which is overloaded.",
		"1 reserved (release-windows)",
		"acme/web's 14 waiting need macOS · chromium · pr-storybook: 3 match, all busy, on mac-1, which is overloaded (+1 other group)",
		"11 idle runners can't take them: 5 are Linux X64 · 3 Linux without the chromium, macOS and pr-storybook labels · 2 registered to acme/api · 1 kept for releases",
		"15 jobs are waiting for a runner. 8 runners in this filter are idle, but none of them has the macOS or pr-storybook label.",
		"14 of the jobs ask for chromium, macOS and pr-storybook; 1 more asks for general-ci, chromium and macOS. The oldest job has waited T: far too long. It asks for chromium, macOS and pr-storybook, and the 3 runners in this filter with those labels are all busy, on mac-1, which is overloaded.",
		"acme/web's 14 waiting need macOS · chromium · pr-storybook: 3 runners in this filter match, all busy, on mac-1, which is overloaded (+1 other group)",
		"8 idle runners in this filter can't take them: 5 are Linux X64 · 3 Linux without the chromium, macOS and pr-storybook labels",
		"all lack one: 4 reasons | 15 jobs are waiting for a runner. 4 runners are idle, but none of them has the macOS label.",
		"all lack two: 3 reasons | 15 jobs are waiting for a runner. 3 runners are idle, but none of them has the macOS or pr-storybook label.",
		"a release runner has it: 4 reasons | 15 jobs are waiting for a runner. 5 runners are idle, but none of them can take these jobs.",
		"another repo's runner has it: 3 reasons | 15 jobs are waiting for a runner. 3 runners are idle, but none of them has the pr-storybook label that 14 of the jobs ask for.",
		"one's labels are not known: 3 reasons | 15 jobs are waiting for a runner. 3 runners are idle, but none of them can take these jobs.",
		"all lack one: 4 reasons | 15 jobs are waiting for a runner. 4 runners in this filter are idle, but none of them has the macOS label.",
		"all lack two: 3 reasons | 15 jobs are waiting for a runner. 3 runners in this filter are idle, but none of them has the macOS or pr-storybook label.",
		"a release runner has it: 4 reasons | 15 jobs are waiting for a runner. 5 runners in this filter are idle, but none of them can take these jobs.",
		"another repo's runner has it: 3 reasons | 15 jobs are waiting for a runner. 3 runners in this filter are idle, but none of them has the pr-storybook label that 14 of the jobs ask for.",
		"one's labels are not known: 3 reasons | 15 jobs are waiting for a runner. 3 runners in this filter are idle, but none of them can take these jobs.",
	}, "\n")
	if got = regexp.MustCompile(`\d+h \d+m`).ReplaceAllString(got, "T"); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// Under a filter a claim about runners never reads as about the fleet: one
// outside it may have the label and be idle (#605 review).
func TestBusyRunnersCardNamesTheFilter(t *testing.T) {
	got := runJS(t, `const w = await import("./js/waiting.js");
const now = Date.parse("2026-01-02T12:00:00Z");
const g = (labels, more) => ({ repo: "acme/web", labels, jobs: 2, cause: "busy", hosted: false, eligible: 2, eligible_busy: 2, possible: 0, eligible_outside: 1,
  oldest_created_at: new Date(now - 60e3).toISOString(), matching: [{ machine: "build-1", runners: 2, busy: 2, pressure: [] }], idle: [{ reason: "missing_labels", runners: 1, missing: ["gpu"] }], ...more });
const say = (groups, idle, more = {}) => { const s = w.runnersSentence({ scoped: true, idle_runners: idle, idle_can_take: 0, idle_possible: 0, groups, ...more }, { idle, busy: 2, waiting: true, now }); console.log(s.text + " / " + s.more); };
const gpu = ["self-hosted", "gpu"], big = ["self-hosted", "big"];
say([g(gpu)], 1);
say([g(gpu), g(big, { oldest_created_at: new Date(now - 30e3).toISOString() })], 1);
say([g(gpu), g(big)], 0);
// Without a filter: a release runner of another repo may have the label too.
const s = w.runnersSentence({ idle_runners: 1, idle_can_take: 0, idle_possible: 0, groups: [g(gpu, { eligible_outside: 0, idle: [{ reason: "release_only", runners: 1, reserved_label: "acme-release" }] })] }, { idle: 1, busy: 2, waiting: true, now });
console.log(s.text + " / " + s.more);`)
	want := strings.Join([]string{
		"2 jobs are waiting for a runner. 1 runner in this filter is idle, but it does not have the gpu label. / The jobs ask for gpu. The 2 runners in this filter with that label are both busy, on build-1.",
		"4 jobs are waiting for a runner. 1 runner in this filter is idle, but it does not have the gpu label that 2 of the jobs ask for. / 2 of the jobs ask for gpu; 2 more ask for big. The oldest job asks for gpu, and the 2 runners in this filter with that label are both busy, on build-1.",
		"4 jobs are waiting for a runner. No runner in this filter that can take them is idle. / The 2 runners in this filter that can take the oldest job are both busy, on build-1.",
		"2 jobs are waiting for a runner. 1 runner is idle, but it can't take these jobs. / The jobs ask for gpu. The 2 runners that can take them are both busy, on build-1.",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// ?mock=noagent (#605 review): seven runners can take the jobs, three of them
// without an agent; a filter leaves those out, and the rows and the card say
// whose the four are.
func TestNoAgentUnderAFilter(t *testing.T) {
	got := runJS(t, mockPrelude+`
const w = await import("./js/waiting.js");
for (const f of ["", "runner_labels=linux"]) {
  const o = await handle("GET", "/api/ui/overview?window=24h&" + f, null, "noagent"), g = o.waiting.groups.find(x => x.labels.includes("size-s"));
  const s = w.runnersSentence(o.waiting, { idle: o.runners.online - o.runners.busy, busy: o.runners.busy, waiting: true, count: o.live.waiting });
  console.log([w.plainWhy(g, !!o.waiting.scoped), w.causeText(g, !!o.waiting.scoped), s.text, s.more].join("\n").replace(/\d+m \d+s/g, "T"));
}
process.exit(0);`)
	want := strings.Join([]string{
		"All 7 runners that can take them are busy; 3 of these runners have no agent.",
		"7 match, all busy, on build-1; 3 of them have no agent",
		"6 jobs are waiting for a runner. 1 runner is idle, but it does not have the size-s label that 5 of the jobs ask for.",
		"5 of the jobs ask for Linux, X64 and size-s; 1 more asks for Linux, X64 and size-m. The oldest job has waited T: a long wait. It asks for Linux, X64 and size-s, and the 7 runners with those labels are all busy, on build-1; 3 of these runners have no agent.",
		"All 4 runners in this filter that can take them are busy.",
		"4 runners in this filter match, all busy, on build-1",
		"6 jobs are waiting for a runner. 1 runner in this filter is idle, but it does not have the size-s label that 5 of the jobs ask for.",
		"5 of the jobs ask for Linux, X64 and size-s; 1 more asks for Linux, X64 and size-m. The oldest job has waited T: a long wait. It asks for Linux, X64 and size-s, and the 4 runners in this filter with those labels are all busy, on build-1.",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The row's sentence keeps "in this filter" for one runner and for many, on one
// machine and on several; only the tip says how much a machine is overloaded.
func TestRowWordsUnderPressure(t *testing.T) {
	got := runJS(t, `const w = await import("./js/waiting.js");
const m = (machine, runners, load, more = []) => ({ machine, runners, busy: runners, pressure: [...more, ...(load > 100 ? ["load_high"] : [])], disk_pct: 94, load_pct: load });
const show = (...matching) => { const g = { jobs: 2, cause: "saturated", matching }; for (const f of [false, true]) console.log(w.plainWhy(g, f) + " | " + w.causeText(g, f)); };
show(m("mac-1", 1, 101));
show(m("mac-1", 3, 150, ["disk_full", "memory_swap"]));
show(m("mac-1", 2, 327), m("mac-2", 1, 400));
show(m("mac-1", 2, 327), m("mac-2", 1, 40), m("mac-3", 1, 40));
console.log(w.causeText({ jobs: 1, cause: "saturated", matching: [{ ...m("mac-1", 1, 200), load_pct: null }] }));`)
	want := strings.Join([]string{
		"The one runner that can take them is busy, on mac-1, which is overloaded. | 1 matches, busy, on mac-1, which is overloaded: just over the work its processors can do",
		"The one runner in this filter that can take them is busy, on mac-1, which is overloaded. | 1 runner in this filter matches, busy, on mac-1, which is overloaded: just over the work its processors can do",
		"All 3 runners that can take them are busy, on mac-1, which is 94% disk-full, swapping and overloaded. | 3 match, all busy, on mac-1, which is 94% disk-full, swapping and overloaded: about 1.5 times the work its processors can do",
		"All 3 runners in this filter that can take them are busy, on mac-1, which is 94% disk-full, swapping and overloaded. | 3 runners in this filter match, all busy, on mac-1, which is 94% disk-full, swapping and overloaded: about 1.5 times the work its processors can do",
		"All 3 runners that can take them are busy, on mac-1 and mac-2, which are short of disk or memory, or overloaded. | 3 match, all busy, on mac-1 and mac-2; mac-1 is overloaded: about 3 times the work its processors can do; mac-2 is overloaded: about 4 times the work its processors can do",
		"All 3 runners in this filter that can take them are busy, on mac-1 and mac-2, which are short of disk or memory, or overloaded. | 3 runners in this filter match, all busy, on mac-1 and mac-2; mac-1 is overloaded: about 3 times the work its processors can do; mac-2 is overloaded: about 4 times the work its processors can do",
		"All 4 runners that can take them are busy, on mac-1, mac-2 and 1 more; some of these machines are short of disk or memory, or overloaded. | 4 match, all busy, on mac-1, mac-2 and 1 more; mac-1 is overloaded: about 3 times the work its processors can do",
		"All 4 runners in this filter that can take them are busy, on mac-1, mac-2 and 1 more; some of these machines are short of disk or memory, or overloaded. | 4 runners in this filter match, all busy, on mac-1, mac-2 and 1 more; mac-1 is overloaded: about 3 times the work its processors can do",
		"1 matches, busy, on mac-1, which is overloaded",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The label is named only when the data shows that every idle runner lacks it
// and the largest label set asks for it; that set is named with its count,
// and never joined with another.
func TestRunnersSentenceLabelSets(t *testing.T) {
	got := runJS(t, `const w = await import("./js/waiting.js");
const now = Date.parse("2026-01-02T12:00:00Z");
const lacks = (runners, ...missing) => ({ reason: "missing_labels", runners, missing });
const g = (min, labels, jobs, idle, more = {}) => ({ repo: "acme/web", labels: ["self-hosted", ...labels], jobs, cause: "busy", hosted: false, eligible: 2, eligible_busy: 2, possible: 0,
  oldest_created_at: new Date(now - min * 60e3).toISOString(), matching: [{ machine: "build-1", runners: 2, busy: 2, pressure: [] }], idle, ...more });
const say = (name, groups, idle = 9, more = {}) => {
  const s = w.runnersSentence({ jobs: 0, idle_runners: idle, idle_can_take: 0, idle_possible: 0, groups, ...more }, { idle, busy: 2, waiting: true, now });
  console.log(name + ": " + [s.text, s.more].filter(Boolean).join(" / "));
};
say("one set", [g(5, ["general-ci", "chromium"], 75, [lacks(9, "chromium")])]);
say("one set, two repos", [g(5, ["chromium"], 2, [lacks(9, "chromium")]), g(4, ["chromium"], 1, [lacks(9, "chromium")], { repo: "acme/api" })]);
say("one idle runner", [g(5, ["gpu"], 1, [lacks(1, "gpu")])], 1);
say("different labels lacking", [g(5, ["gpu", "big"], 2, [lacks(5, "gpu"), lacks(4, "big")])]);
say("two labels lacking", [g(5, ["gpu", "big"], 2, [lacks(5, "gpu", "big"), lacks(4, "Big", "GPU")])]);
say("not every reason is a label", [g(5, ["gpu"], 2, [lacks(8, "gpu"), { reason: "other_repo", runners: 1 }])]);
say("other reasons, the label lacking too", [g(5, ["gpu"], 2, [lacks(6, "gpu"), ...["other_repo", "wrong_platform", "release_only"].map(reason => ({ reason, runners: 1, lacks: ["GPU"] }))])]);
say("three labels lacking", [g(5, ["gpu", "big", "bench"], 3, [lacks(9, "gpu", "big", "bench")]), g(4, ["bench"], 2, [lacks(9, "bench")]), g(4, ["big"], 1, [lacks(9, "big")])]);
const sized = (n, l) => g(n === 5 ? 5 : 12, [l], n, [lacks(2, l)]);
const cloud = { repo: "acme/web", labels: ["ubuntu-latest"], jobs: 1, hosted: true, cause: "hosted", oldest_created_at: new Date(now - 60e3).toISOString() };
const unnamed = { ...cloud, labels: [], hosted: false, cause: "labels_unknown" };
for (const scoped of [false, true]) for (const [kind, extra] of [["hosted", [cloud]], ["unlabelled", [unnamed]], ["no other", []]]) say("two sets, a long wait, " + kind, [sized(4, "big"), sized(5, "gpu"), ...extra], 2, { scoped });
say("one job of each of two sets", [g(12, ["big"], 1, [lacks(1, "big")]), g(5, ["gpu"], 1, [lacks(1, "gpu")]), cloud], 1);
say("two labels, not all jobs", [g(5, ["gpu", "big"], 3, [lacks(9, "gpu", "big")]), g(4, ["big"], 2, [lacks(9, "big")]), g(4, ["bench"], 1, [lacks(9, "bench")])]);
say("two sets, no runner matches", [{ ...sized(4, "big"), cause: "no_match", eligible: 0, matching: [] }, { ...sized(5, "gpu"), cause: "no_match", eligible: 0, matching: [] }], 2);
say("only self-hosted lacking", [{ ...g(5, ["gpu"], 2, [lacks(9, "self-hosted")]) }]);
say("only the smaller set's lacking", [g(5, ["gpu"], 2, [{ reason: "other_repo", runners: 9 }]), g(4, ["big"], 1, [lacks(9, "big")])]);
say("not every job asks for it", [g(5, ["gpu"], 2, [lacks(9, "gpu")]), g(4, ["big"], 1, [lacks(9, "big")])]);
say("not every idle runner is explained", [g(5, ["gpu"], 2, [lacks(8, "gpu")])]);
say("one other set", [g(5, ["chromium", "macOS", "pr-storybook"], 14, []), g(4, ["general-ci", "chromium", "macOS"], 1, [])]);
say("two in one other set", [g(5, ["gpu"], 3, []), g(4, ["big"], 2, [])]);
say("two other sets", [g(5, ["gpu"], 3, []), g(4, ["big"], 1, []), g(4, ["bench"], 1, [])]);
say("no runner has it", [g(5, ["gpu"], 2, [lacks(9, "gpu")], { cause: "no_match", eligible: 0, matching: [] })]);
const on = (pressure, ...machines) => ({ cause: "saturated", matching: machines.map((machine, i) => ({ machine, runners: 1, busy: 1, pressure: i ? [] : pressure, disk_pct: 94, load_pct: 327 })) });
say("overloaded", [g(5, ["gpu"], 2, [], on(["load_high"], "mac-1"))], 0);
say("disk, swap and load", [g(5, ["gpu"], 2, [], on(["disk_full", "memory_swap", "load_high"], "mac-1"))], 0);
say("three machines, one overloaded", [g(5, ["gpu"], 2, [], on(["load_high"], "mac-1", "mac-2", "mac-3"))], 0);
// Five sentences at most: what the jobs ask for goes first, then why the
// oldest waits; the jobs of other kinds stay.
const bare = { repo: "acme/web", labels: [], jobs: 1, cause: "labels_unknown", oldest_created_at: new Date(now - 60e3).toISOString() };
const hosted = { repo: "acme/web", labels: ["ubuntu-latest"], jobs: 2, hosted: true, cause: "hosted", oldest_created_at: new Date(now - 40 * 60e3).toISOString() };
const other = { ...g(5, ["windows"], 3, []), eligible: 0, matching: [], cause: "no_match" };
say("one more kind", [g(12, ["gpu"], 2, [lacks(9, "gpu")]), bare]);
say("every kind", [g(12, ["gpu"], 2, [lacks(9, "gpu")]), bare, hosted, other], 9, { scoped: true });
say("no labelled job", [bare, { ...bare, repo: "acme/api", oldest_created_at: hosted.oldest_created_at }, hosted, other], 9, { scoped: true });`)
	want := strings.Join([]string{
		"one set: 75 jobs are waiting for a runner. 9 runners are idle, but none of them has the chromium label. / The jobs ask for general-ci and chromium. The 2 runners with those labels are both busy, on build-1.",
		"one set, two repos: 3 jobs are waiting for a runner. 9 runners are idle, but none of them has the chromium label. / The jobs ask for chromium. The 2 runners that can take the oldest job are both busy, on build-1.",
		"one idle runner: 1 job is waiting for a runner. 1 runner is idle, but it does not have the gpu label. / The job asks for gpu. The 2 runners with that label are both busy, on build-1.",
		"different labels lacking: 2 jobs are waiting for a runner. 9 runners are idle, but none of them can take these jobs. / The jobs ask for gpu and big. The 2 runners with those labels are both busy, on build-1.",
		"two labels lacking: 2 jobs are waiting for a runner. 9 runners are idle, but none of them has the gpu or big label. / The jobs ask for gpu and big. The 2 runners with those labels are both busy, on build-1.",
		"not every reason is a label: 2 jobs are waiting for a runner. 9 runners are idle, but none of them can take these jobs. / The jobs ask for gpu. The 2 runners that can take them are both busy, on build-1.",
		"other reasons, the label lacking too: 2 jobs are waiting for a runner. 9 runners are idle, but none of them has the gpu label. / The jobs ask for gpu. The 2 runners that can take them are both busy, on build-1.",
		"three labels lacking: 6 jobs are waiting for a runner. 9 runners are idle, but none of them has the bench or big label. / 3 of the jobs ask for gpu, big and bench; 3 more are in 2 other label sets. The oldest job asks for gpu, big and bench, and the 2 runners with those labels are both busy, on build-1.",
		"two sets, a long wait, hosted: 10 jobs are waiting for a runner, 9 of them for your own runners. 2 runners are idle, but none of them has the gpu label that 5 of those 9 ask for. / The oldest job has waited 12m 00s: a long wait. It asks for big, and the 2 runners that can take it are both busy, on build-1. 1 other job asks for GitHub-hosted runners.",
		"two sets, a long wait, unlabelled: 10 jobs are waiting for a runner, 9 of them for your own runners. 2 runners are idle, but none of them has the gpu label that 5 of those 9 ask for. / The oldest job has waited 12m 00s: a long wait. It asks for big, and the 2 runners that can take it are both busy, on build-1. 1 other job names no labels, so what it asks for is not known.",
		"two sets, a long wait, no other: 9 jobs are waiting for a runner. 2 runners are idle, but none of them has the gpu label that 5 of the jobs ask for. / 5 of the jobs ask for gpu; 4 more ask for big. The oldest job has waited 12m 00s: a long wait. It asks for big, and the 2 runners with that label are both busy, on build-1.",
		"two sets, a long wait, hosted: 10 jobs are waiting for a runner, 9 of them for runners in this filter. 2 runners in this filter are idle, but none of them has the gpu label that 5 of those 9 ask for. / The oldest job has waited 12m 00s: a long wait. It asks for big, and the 2 runners in this filter that can take it are both busy, on build-1. 1 other job asks for GitHub-hosted runners.",
		"two sets, a long wait, unlabelled: 10 jobs are waiting for a runner, 9 of them for runners in this filter. 2 runners in this filter are idle, but none of them has the gpu label that 5 of those 9 ask for. / The oldest job has waited 12m 00s: a long wait. It asks for big, and the 2 runners in this filter that can take it are both busy, on build-1. 1 other job names no labels, so what it asks for is not known.",
		"two sets, a long wait, no other: 9 jobs are waiting for a runner. 2 runners in this filter are idle, but none of them has the gpu label that 5 of the jobs ask for. / 5 of the jobs ask for gpu; 4 more ask for big. The oldest job has waited 12m 00s: a long wait. It asks for big, and the 2 runners in this filter with that label are both busy, on build-1.",
		"one job of each of two sets: 3 jobs are waiting for a runner, 2 of them for your own runners. 1 runner is idle, but it does not have the big label that 1 of those 2 asks for. / The oldest job has waited 12m 00s: a long wait. It asks for big, and the 2 runners that can take it are both busy, on build-1. 1 other job asks for GitHub-hosted runners.",
		"two labels, not all jobs: 6 jobs are waiting for a runner. 9 runners are idle, but none of them has the big or gpu label that 5 of the jobs ask for. / 3 of the jobs ask for gpu and big; 3 more are in 2 other label sets. The oldest job asks for gpu and big, and the 2 runners with those labels are both busy, on build-1.",
		"two sets, no runner matches: 9 jobs are waiting for a runner. 2 runners are idle, but none of them has the gpu label that 5 of the jobs ask for, and no busy runner can take these jobs either. / 5 of the jobs ask for gpu; 4 more ask for big. The oldest job has waited 12m 00s: a long wait.",
		"only self-hosted lacking: 2 jobs are waiting for a runner. 9 runners are idle, but none of them has the self-hosted label. / The jobs ask for gpu. The 2 runners with that label are both busy, on build-1.",
		"only the smaller set's lacking: 3 jobs are waiting for a runner. 9 runners are idle, but none of them can take these jobs. / 2 of the jobs ask for gpu; 1 more asks for big. The oldest job asks for gpu, and the 2 runners that can take it are both busy, on build-1.",
		"not every job asks for it: 3 jobs are waiting for a runner. 9 runners are idle, but none of them has the gpu label that 2 of the jobs ask for. / 2 of the jobs ask for gpu; 1 more asks for big. The oldest job asks for gpu, and the 2 runners with that label are both busy, on build-1.",
		"not every idle runner is explained: 2 jobs are waiting for a runner. 9 runners are idle, but none of them can take these jobs. / The jobs ask for gpu. The 2 runners with that label are both busy, on build-1.",
		"one other set: 15 jobs are waiting for a runner. 9 runners are idle, but none of them can take these jobs. / 14 of the jobs ask for chromium, macOS and pr-storybook; 1 more asks for general-ci, chromium and macOS. The oldest job asks for chromium, macOS and pr-storybook, and the 2 runners with those labels are both busy, on build-1.",
		"two in one other set: 5 jobs are waiting for a runner. 9 runners are idle, but none of them can take these jobs. / 3 of the jobs ask for gpu; 2 more ask for big. The oldest job asks for gpu, and the 2 runners with that label are both busy, on build-1.",
		"two other sets: 5 jobs are waiting for a runner. 9 runners are idle, but none of them can take these jobs. / 3 of the jobs ask for gpu; 2 more are in 2 other label sets. The oldest job asks for gpu, and the 2 runners with that label are both busy, on build-1.",
		"no runner has it: 2 jobs are waiting for a runner. 9 runners are idle, but none of them has the gpu label, and no busy runner can take these jobs either. / The jobs ask for gpu.",
		"overloaded: 2 jobs are waiting for a runner. The one runner that can take them is busy, on mac-1, which is overloaded.",
		"disk, swap and load: 2 jobs are waiting for a runner. The one runner that can take them is busy, on mac-1, which is 94% disk-full, swapping and overloaded.",
		"three machines, one overloaded: 2 jobs are waiting for a runner. The 3 runners that can take them are all busy, on mac-1, mac-2 and 1 more; some of these machines are short of disk or memory, or overloaded.",
		"one more kind: 3 jobs are waiting for a runner, 2 of them for your own runners. 9 runners are idle, but none of them has the gpu label. / The oldest job has waited 12m 00s: a long wait. The 2 runners that can take them are both busy, on build-1. 1 other job names no labels, so what it asks for is not known.",
		"every kind: 8 jobs are waiting for a runner, 2 of them for runners in this filter. 9 runners in this filter are idle, but none of them has the gpu label. / The oldest of those 2 has waited 12m 00s: a long wait. 1 other job names no labels, so what it asks for is not known. 2 other jobs ask for GitHub-hosted runners, and the oldest of those has waited 40m 00s: far too long; 3 other jobs are waiting, and none of the online runners in this filter can take them.",
		"no labelled job: 7 jobs are waiting for a runner. 2 name no labels, so what they ask for is not known: they may ask for a runner group. / The oldest of those has waited 40m 00s: far too long. 2 ask for GitHub-hosted runners. The oldest of those has waited 40m 00s: far too long; 3 other jobs are waiting, and none of the online runners in this filter can take them.",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// A scenario the mock server reads once, when it loads, needs a page of its own:
// this sets it before the modules load.
func mockScenario(scenario string) string {
	return `globalThis.sessionStorage = { v: { "agentsmith.mock": "` + scenario + `" }, getItem(k) { return this.v[k] ?? null; }, setItem(k, v) { this.v[k] = v; }, removeItem(k) { delete this.v[k]; } };
const modes = all => ("` + scenario + `" !== "1" ? ["` + scenario + `"] : ["", "healthy", ...all]);
`
}

// Every mock state, without and with each runner filter it offers: the number
// is the Waiting card's, whole sentences, five at most, each with one full
// stop, every claim about runners names the filter, and nothing is "selected".
func TestBusyRunnersCardSentences(t *testing.T) {
	for _, scenario := range []string{"1", "slowed", "windows"} {
		t.Run("scenario "+scenario, func(t *testing.T) { testBusyRunnersCardSentences(t, scenario) })
	}
}

func testBusyRunnersCardSentences(t *testing.T, scenario string) {
	got := runJS(t, mockScenario(scenario)+strings.Replace(mockPrelude, "globalThis.sessionStorage =", "const unused =", 1)+`
const w = await import("./js/waiting.js");
const { staleSync, staleRunnersSentence } = await import("./js/stale.js");
const { WAITING_MODES } = await import("./js/mock_waiting.js");
let cards = 0, scoped = 0, long = 0, slowed = false;
const bad = [];
for (const mode of modes(WAITING_MODES)) {
  const inv = await handle("GET", "/api/ui/runner-labels", null, mode);
  const filters = ["", ...(inv.group_options || []).map(g => "runner_groups=" + g.key), ...(inv.options || []).map(o => "runner_labels=" + encodeURIComponent(o.label || o))];
  const pages = await Promise.all(filters.map(f => handle("GET", "/api/ui/overview?window=1h&" + f, null, mode)));
  for (const [i, f] of filters.entries()) {
    // As it is, with every runner busy, and with fresh GitHub-hosted jobs that
    // the Waiting card counts too.
    for (const variant of ["", "busy", "hosted"]) {
      const o = structuredClone(pages[i]), idle = variant !== "busy";
      if (!o.waiting) continue;
      if (variant === "hosted") {
        o.live.waiting += 30;
        o.waiting.groups.push({ repo: "acme/web", labels: ["ubuntu-latest"], jobs: 30, hosted: true, cause: "hosted", oldest_created_at: new Date().toISOString() });
      }
      if (!idle) { o.runners.busy = o.runners.online; Object.assign(o.waiting, { idle_runners: 0, idle_can_take: 0, idle_possible: 0, idle_cant_take: 0 }); }
      const st = staleSync(o.github), free = o.runners.online - o.runners.busy;
      const c = st ? staleRunnersSentence(st, o.waiting, { idle: free, waiting: o.live.waiting })
        : w.runnersSentence(o.waiting, { idle: free, busy: o.runners.busy, waiting: o.live.waiting > 0, count: o.live.waiting });
      const details = [w.tileWords(o.waiting), w.tileIdleWords(o.waiting)].filter(Boolean), inFilter = !!o.waiting.scoped;
      const text = [c.text, c.more].filter(Boolean).join(" "), at = mode + " " + f + ": ";
      cards++; if (inFilter) scoped++; if (c.more) long++;
      const n = text.split(/\.(?= |$)/).length - 1;
      if (/\.\.|\.\s*\./.test(text)) bad.push(at + "two full stops: " + text);
      if (!text.endsWith(".")) bad.push(at + "no full stop: " + text);
      if (n > 5) bad.push(at + n + " sentences: " + text);
      if (c.text.split(/\.(?= |$)/).length > 3) bad.push(at + "a long headline: " + c.text);
      if ([text, ...details].some(s => /selected|selection|undefined|null|NaN/.test(s))) bad.push(at + "words: " + text + details.join());
      if (inFilter ? !text.includes("in this filter") || /\b(the one runner|the \d+ runners|no runner) (with|that|is)\b/i.test(text) : /filter/.test(text)) bad.push(at + "the filter: " + text);
      const said = /^(\d+) jobs? (is|are) waiting/.exec(text);
      if (said && +said[1] !== o.live.waiting) bad.push(at + "not the Waiting card's " + o.live.waiting + ": " + text);
      if (o.live.waiting && !st && !said) bad.push(at + "no number: " + text);
      if (o.github.slowed_by) slowed = true;
    }
  }
}
const windows = (await handle("GET", "/api/ui/machines", null, modes([])[0])).items.some(m => m.host.os === "windows");
console.log(bad.join("\n") || "ok", (modes([]).length === 1 ? cards : cards > 60 && scoped > 40 && long > 20) ? "enough" : [cards, scoped, long].join(), slowed ? "slowed" : windows ? "windows" : "");
process.exit(0);`)
	if got != strings.TrimSuffix("ok enough "+scenario, " 1") {
		t.Fatal(got)
	}
}

// Nothing on the Overview calls runners "selected" or a machine "the machine
// with …", in any mock state, without and with each runner filter: the rows
// above the card, their Why lines and tips, the panel and the chart's notes.
func TestOverviewNeverSaysSelectedRunner(t *testing.T) {
	for _, scenario := range []string{"1", "slowed", "windows"} {
		t.Run("scenario "+scenario, func(t *testing.T) { testOverviewNeverSaysSelectedRunner(t, scenario) })
	}
}

func testOverviewNeverSaysSelectedRunner(t *testing.T, scenario string) {
	got := runJS(t, `globalThis.GH_STATE = "connected";`+strings.Replace(cardHarness, `const ov = await import`, mockScenario(scenario)+`const ov = await import`, 1)+`
const { handle } = await import("./js/mock.js");
const { WAITING_MODES } = await import("./js/mock_waiting.js");
const w = await import("./js/waiting.js");
const words = /selected (online |org )?runner|(outside|of) the selection|[Tt]he machines? (with|that can)|undefined|\bNaN\b|\.\.(?!\.)|\.,/;
let pages = 0, rows = 0, filtered = 0;
const bad = new Set();
const check = (at, t) => { const m = words.exec(t); if (m) bad.add(at + "…" + t.slice(Math.max(0, m.index - 80), m.index + 80) + "…"); };
const ctx = { main: null, query: new URLSearchParams("window=24h"), reload() {}, repaint() {} };
ctx.main = new Node("main");
const loaded = await ov.load(ctx);
for (const mode of modes(WAITING_MODES)) {
  const inv = await handle("GET", "/api/ui/runner-labels", null, mode);
  const filters = ["", ...(inv.group_options || []).map(g => "runner_groups=" + g.key), ...(inv.options || []).map(o => "runner_labels=" + encodeURIComponent(o))];
  const got = await Promise.all(filters.map(f => handle("GET", "/api/ui/overview?window=24h&" + f, null, mode)));
  for (const [i, f] of filters.entries()) {
    const at = mode + " " + f + ": ", o = got[i];
    ctx.main = new Node("main");
    ov.view(ctx, { ...loaded, ov: o, machines: null, details: [] });
    pages++;
    check(at, ctx.main.textContent);
    walk(ctx.main, n => {
      for (const v of Object.values(n.attrs || {})) if (typeof v === "string") check(at, v);
      if (n.attrs && n.attrs["data-scope"] === "waiting-plain") { rows++; if (o.waiting.scoped) filtered++; }
    });
    // The rows stop at three groups: the words of all of them.
    for (const g of (o.waiting && o.waiting.groups) || []) {
      const sel = !!o.waiting.scoped, s = w.plainWhy(g, sel);
      for (const t of [s, w.causeText(g, sel), ...w.whyLines(g, sel)]) check(at, t);
      if (!/[^.]\.$/.test(s) || (!sel && /this filter/.test(s)) || s.split("in this filter").length > 2) bad.add(at + s);
    }
  }
}
console.log([...bad].join("\n") || "ok", (modes([]).length === 1 ? pages : pages > 60 && rows > 60 && filtered > 40) ? "enough" : [pages, rows, filtered].join());
process.exit(0);`)
	if got != "ok enough" {
		t.Fatal(got)
	}
}
