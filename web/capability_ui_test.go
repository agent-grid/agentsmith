package web

import (
	"strings"
	"testing"
)

// The Busy runners sentence (SPEC.md §7): whether a job waits while a runner
// that can take it idles, and never "N runners are idle." in the ok tone
// while any job waits.
func TestRunnersSentence(t *testing.T) {
	got := runJS(t, `const w = await import("./js/waiting.js");
const now = Date.parse("2026-01-02T12:00:00Z");
const g = (min, labels, cause, jobs = 1, more = {}) => ({ repo: "acme/web", labels, jobs, cause, hosted: cause === "hosted",
  oldest_created_at: new Date(now - min * 60e3).toISOString(), ...more });
const m = (runners, busy) => ({ matching: [{ machine: "build-1", runners, busy, pressure: [] }] });
const BIG = ["self-hosted", "linux", "big"], GPU = ["self-hosted", "gpu"];
const pic = (groups, idle, more = {}) => ({ jobs: groups.reduce((a, x) => a + x.jobs, 0), idle_runners: idle, idle_can_take: 0, idle_possible: 0, groups, ...more });
const say = (name, wait, idle = 7, waiting = true, busy = 6) => {
  const s = w.runnersSentence(wait, { idle, busy, waiting, now });
  console.log(name + ": " + (s.text || s) + " [" + (s.tone || "plain") + "]");
};
say("nothing waits", pic([], 7), 7, false);
say("no match", pic([g(7, BIG, "no_match", 2)], 7));
say("no match, nothing busy", pic([g(7, BIG, "no_match")], 1), 1, true, 0);
say("busy", pic([g(12, BIG, "busy", 2, m(2, 2))], 7));
say("several sets", pic([g(35, BIG, "busy", 2, m(2, 2)), g(5, ["BIG", "linux", "self-hosted"], "busy", 1, m(1, 1)), g(4, GPU, "no_match", 2)], 7));
say("org, idle", pic([g(5, GPU, "org_only", 2, { possible: 1 })], 7, { idle_possible: 1 }));
say("org, busy", pic([g(5, GPU, "org_only", 2, { possible: 1 })], 7));
say("no idle runner", pic([g(5, BIG, "busy", 2, m(2, 2))], 0), 0);
say("idle match, fresh", pic([g(2, BIG, "idle_match", 2)], 7, { idle_can_take: 1 }));
say("idle match, long", pic([g(14, BIG, "idle_match", 2)], 7, { idle_can_take: 1 }));
say("idle match, one of two sets", pic([g(40, GPU, "no_match"), g(31, BIG, "idle_match")], 7, { idle_can_take: 1 }));
say("idle match fresh, older blocked", pic([g(12, BIG, "busy", 2, m(2, 2)), g(1, GPU, "idle_match")], 7, { idle_can_take: 1 }));
say("older no match, fresh idle match", pic([g(40, GPU, "no_match"), g(2, BIG, "idle_match", 2)], 7, { idle_can_take: 1 }));
say("older no match, long idle match", pic([g(50, GPU, "no_match"), g(14, BIG, "idle_match", 2)], 7, { idle_can_take: 1 }));
say("older busy, both fresh", pic([g(5, GPU, "busy", 2, m(2, 2)), g(2, BIG, "idle_match", 2)], 7, { idle_can_take: 1 }));
say("fresh idle match, newer blocked", pic([g(5, BIG, "idle_match", 2), g(2, GPU, "no_match")], 7, { idle_can_take: 1 }));
say("long idle match, newer blocked", pic([g(35, BIG, "idle_match", 2), g(14, GPU, "no_match")], 7, { idle_can_take: 1 }));
say("idle match, older unlabelled", pic([g(50, [], "labels_unknown"), g(14, BIG, "idle_match", 2)], 7, { idle_can_take: 1 }));
say("one fresh idle match", pic([g(1, BIG, "idle_match")], 7, { idle_can_take: 1 }));
say("no idle runner, two groups, older unlabelled", pic([g(50, [], "labels_unknown"), g(5, BIG, "busy", 2, m(2, 2)), g(3, GPU, "no_match")], 0), 0);
say("labelled, older hosted", pic([g(50, ["ubuntu-latest"], "hosted", 2), g(7, BIG, "no_match", 2)], 7));
say("hosted", pic([g(12, ["ubuntu-latest"], "hosted", 2)], 7));
say("unlabelled", pic([g(12, [], "labels_unknown", 2)], 7));
say("one unlabelled", pic([g(1, [], "labels_unknown")], 7));
say("unlabelled and hosted", pic([g(1, [], "labels_unknown"), g(1, ["ubuntu-latest"], "hosted", 2)], 7));
say("labelled and unlabelled", pic([g(50, [], "labels_unknown", 3), g(7, BIG, "no_match", 2)], 7));
say("live list only", pic([], 3), 3);
say("scoped", null, 1);`)
	want := strings.Join([]string{
		"nothing waits: 7 runners are idle. [ok]",
		"no match: 2 jobs waiting need self-hosted, linux, big; none of the 7 idle runners can take them. No busy runner can either. [plain]",
		"no match, nothing busy: 1 job waiting needs self-hosted, linux, big; the one idle runner can't take it. [plain]",
		"busy: 2 jobs waiting need self-hosted, linux, big; none of the 7 idle runners can take them. Every runner that can take them is busy (2 of 2). [warn]",
		"several sets: 5 jobs waiting need self-hosted, linux, big and 1 more label set; none of the 7 idle runners can take them. The oldest has waited 35m 00s: far too long. Every runner that can take it is busy (2 of 2). [fail]",
		"org, idle: 2 jobs waiting need self-hosted, gpu; none of the 7 idle runners is sure to take them: 1 org runner might. [plain]",
		"org, busy: 2 jobs waiting need self-hosted, gpu; none of the 7 idle runners can take them. No runner is sure to take them: 1 org runner might. [plain]",
		"no idle runner: Jobs are waiting. Every runner that can take them is busy (2 of 2). [plain]",
		"idle match, fresh: Jobs are waiting. A runner that can take them is free: GitHub should start one soon. [plain]",
		"idle match, long: Jobs are waiting. A runner that can take them is idle, yet the oldest has waited 14m 00s: a long wait. [warn]",
		"idle match, one of two sets: Jobs are waiting. A runner that can take 1 of them is idle, yet that one has waited 31m 00s: far too long. The oldest has waited 40m 00s: far too long. No online runner can take it. [fail]",
		"idle match fresh, older blocked: Jobs are waiting. A runner that can take 1 of them is free: GitHub should start one soon. The oldest has waited 12m 00s: a long wait. Every runner that can take it is busy (2 of 2). [warn]",
		"older no match, fresh idle match: Jobs are waiting. A runner that can take 2 of them is free: GitHub should start one soon. The oldest has waited 40m 00s: far too long. No online runner can take it. [fail]",
		"older no match, long idle match: Jobs are waiting. A runner that can take 2 of them is idle, yet the oldest of those has waited 14m 00s: a long wait. The oldest has waited 50m 00s: far too long. No online runner can take it. [fail]",
		"older busy, both fresh: Jobs are waiting. A runner that can take 2 of them is free: GitHub should start one soon. The oldest: every runner that can take it is busy (2 of 2). [plain]",
		"fresh idle match, newer blocked: Jobs are waiting. A runner that can take 2 of them is free: GitHub should start one soon. [plain]",
		"long idle match, newer blocked: Jobs are waiting. A runner that can take 2 of them is idle, yet the oldest has waited 35m 00s: far too long. [fail]",
		"idle match, older unlabelled: Jobs are waiting. A runner that can take 2 of them is idle, yet the oldest of those has waited 14m 00s: a long wait. 1 other job names no labels, so what it asks for is not known. It has waited 50m 00s: far too long. [fail]",
		"one fresh idle match: A job is waiting. A runner that can take it is free: GitHub should start one soon. [plain]",
		"no idle runner, two groups, older unlabelled: Jobs are waiting. The oldest with self-hosted labels: every runner that can take it is busy (2 of 2). 1 other job names no labels, so what it asks for is not known. It has waited 50m 00s: far too long. [fail]",
		"labelled, older hosted: 2 jobs waiting need self-hosted, linux, big; none of the 7 idle runners can take them. No busy runner can either. 2 other jobs ask for GitHub-hosted runners. The oldest of those has waited 50m 00s: far too long. [fail]",
		"hosted: Jobs are waiting. They ask for GitHub-hosted runners: none of your runners takes them. [warn]",
		"unlabelled: 2 jobs are waiting. What they ask for is not known from their labels: they name none, and may ask for a runner group. [warn]",
		"one unlabelled: 1 job is waiting. What it asks for is not known from its labels: it names none, and may ask for a runner group. [plain]",
		"unlabelled and hosted: Jobs are waiting. 1 names no labels, so what it asks for is not known: it may ask for a runner group. 2 ask for GitHub-hosted runners. [plain]",
		"labelled and unlabelled: 2 jobs waiting need self-hosted, linux, big; none of the 7 idle runners can take them. No busy runner can either. 3 other jobs name no labels, so what they ask for is not known. The oldest of those has waited 50m 00s: far too long. [fail]",
		"live list only: Jobs are waiting. Whether one of the 3 idle runners can take them is not known here. [plain]",
		"scoped: Jobs are waiting. Whether the idle runner can take them is not known here. [plain]",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// Each row's state in words, with a shape that follows the wait.
func TestCapabilityState(t *testing.T) {
	got := runJS(t, `const w = await import("./js/waiting.js");
const now = Date.parse("2026-01-02T12:00:00Z");
const ago = min => new Date(now - min * 60e3).toISOString();
const row = (name, runners, busy, more) => ({ name, labels: ["self-hosted"], runners, busy, possible: 0, waiting: 0, idle_can_take: 0,
  waiting_runners: 0, waiting_possible: 0, waiting_unmatched: 0, ...more, oldest_created_at: more.oldest ? ago(more.oldest) : null, takeable_since: more.since ? ago(more.since) : null });
for (const c of [
  row("fresh", 2, 1, { waiting: 1, oldest: 2, waiting_runners: 2, idle_can_take: 1, since: 2 }),
  row("long", 2, 1, { waiting: 1, oldest: 12, waiting_runners: 2, idle_can_take: 1, since: 12 }),
  row("fresh beside older busy", 3, 2, { waiting: 3, oldest: 40, waiting_runners: 3, idle_can_take: 1, since: 1 }),
  row("fresh beside older without a runner", 2, 1, { waiting: 3, oldest: 40, waiting_runners: 2, waiting_unmatched: 1, idle_can_take: 1, since: 1 }),
  row("busy", 2, 2, { waiting: 1, oldest: 12, waiting_runners: 2 }),
  row("busy, one job without a runner", 2, 2, { waiting: 3, oldest: 12, waiting_runners: 2, waiting_unmatched: 1 }),
  row("busy, one job org only", 2, 2, { waiting: 3, oldest: 12, waiting_runners: 2, waiting_unmatched: 1, waiting_possible: 1 }),
  row("busy, idle elsewhere", 2, 1, { waiting: 1, oldest: 12, waiting_runners: 1 }),
  row("busy for other repos only", 2, 2, { waiting: 1, oldest: 40, waiting_unmatched: 1 }),
  row("idle for other repos only", 2, 0, { waiting: 1, oldest: 2, waiting_unmatched: 1 }),
  row("no runner", 0, 0, { waiting: 1, oldest: 31, waiting_unmatched: 1 }),
  row("org only", 0, 0, { waiting: 1, oldest: 3, waiting_unmatched: 1, possible: 2, waiting_possible: 2 }),
  row("another org's runners", 0, 0, { waiting: 1, oldest: 3, waiting_unmatched: 1, possible: 2 }),
  row("free", 2, 1, {}), row("taken", 2, 2, {}), row("gone", 0, 0, {}), row("org", 0, 0, { possible: 1 }),
]) console.log(c.name + " = " + w.capabilityState(c, now).join(": "));
console.log(JSON.stringify([w.capabilityNotes({ capability_more: 0, capability_unlabelled: 0 }), w.capabilityNotes({ capability_more: 1, capability_unlabelled: 1 })]));`)
	want := strings.Join([]string{
		"fresh = queued: Runner idle: should start soon",
		"long = warn: Runner idle, job still waiting",
		"fresh beside older busy = fail: Runner idle for some, older jobs still wait",
		"fresh beside older without a runner = fail: Runner idle for some, older jobs still wait · no runner for 1 of the 3",
		"busy = warn: All busy",
		"busy, one job without a runner = warn: All busy · no runner for 1 of the 3",
		"busy, one job org only = warn: All busy · no runner is sure to take 1 of the 3",
		"busy, idle elsewhere = warn: Busy: the idle ones serve other repos",
		"busy for other repos only = fail: No runner can take these: matching ones serve other repos",
		"idle for other repos only = queued: No runner can take these: matching ones serve other repos",
		"no runner = fail: No online runner can take these",
		"org only = queued: Only org runners might take these",
		"another org's runners = queued: No online runner can take these",
		"free = pass: Runner free",
		"taken = running: All busy",
		"gone = offline: No online runner can take these",
		"org = neutral: Only org runners might take these",
		`[[],["1 more label set not shown.","1 job asked for no label (for example a runner group), so it is not in this table."]]`,
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The panel on the page, from the mock states; hidden under a runner filter
// and for a server without Overview.capability.
func TestCapabilityPanel(t *testing.T) {
	got := runJS(t, `globalThis.GH_STATE = "connected";`+cardHarness+`
const { handle } = await import("./js/mock.js");
const txt = n => (n ? n.textContent.replace(/\s+/g, " ").trim() : "none");
async function show(name, mode, tweak = () => {}) {
  const main = new Node("main");
  const ctx = { main, query: new URLSearchParams("window=24h"), reload() {} };
  const d = await ov.load(ctx);
  d.ov = await handle("GET", "/api/ui/overview?window=24h", null, mode);
  tweak(d.ov);
  ov.view(ctx, d);
  const rows = [], notes = [];
  walk(main, n => {
    const sc = n.attrs && n.attrs["data-scope"] || "";
    if (sc.startsWith("capability:")) rows.push(n.kids.map(txt).join(" | "));
    if (sc === "capability-note") notes.push(txt(n));
  });
  console.log([name, ...rows, ...notes].join("\n  ").replace(/\d+m \d+s/g, "T"));
}
await show("idlematch", "idlematch");
await show("waiting", "waiting");
await show("orgbusy", "orgbusy", o => { o.capability_more = 2; });
await show("only unlabelled", "waiting", o => { o.capability = []; o.capability_unlabelled = 4; });
await show("nothing asked", "waiting", o => { o.capability = []; });
await show("scoped", "waiting", o => { o.runner_scope = { labels: ["mac-ci"], groups: [], scoped: true, shared_machines: 0 }; });
await show("older server", "waiting", o => { delete o.capability; });
process.exit(0);`)
	want := `idlematch
  Linux big | Runner idle, job still waiting | 2 | 1 | 1 | 1 | T | 75
  Linux size-s | No runner can take these: matching ones serve other repos | 1 (0 for the waiting job) | 0 | 1 | 1 | T | 75
  Linux gpu | No online runner can take these | 0 | 0 | 0 | 1 | T | 0
  Linux X64 | All busy | 1 | 1 | 0 | 0 | – not available | 62
  2 jobs asked for no label (for example a runner group), so they are not in this table.
waiting
  macOS mac-ci | All busy | 2 | 2 | 0 | 6 | T | 100
  Linux X64 | All busy | 2 | 2 | 0 | 0 | – not available | 62
  macOS ARM64 acme-release | Runner free | 1 | 0 | 1 | 0 | – not available | 50
orgbusy
  gpu | Only org runners might take these | 0 +1 org runner might | 0 | 0 | 2 | T | 212
  2 more label sets not shown.
only unlabelled
  4 jobs asked for no label (for example a runner group), so they are not in this table.
nothing asked
scoped
older server`
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
