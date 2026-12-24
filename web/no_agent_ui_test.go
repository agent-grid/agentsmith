package web

import (
	"strings"
	"testing"
)

// ?mock=noagent (#561): runners GitHub lists that no agent reports are in the
// Overview's rows, the Why lines, the dry run's panel in Settings and Capacity,
// with the split said.
func TestMockNoAgent(t *testing.T) {
	got := runJS(t, `globalThis.GH_STATE = "connected";`+strings.Replace(cardHarness, `const ov = await import`, `globalThis.sessionStorage = { v: { "agentsmith.mock": "noagent" }, getItem(k) { return this.v[k] ?? null; }, setItem(k, v) { this.v[k] = v; }, removeItem(k) { delete this.v[k]; } };
const ov = await import`, 1)+`
const { handle } = await import("./js/mock.js");
const w = await import("./js/waiting.js");
const { burstDetail } = await import("./js/burst.js");
const { BURST_NO_AGENT } = await import("./js/mock_burst.js");
const cap = await import("./js/pages/capacity.js");
const both = s => [s.text, s.more].filter(Boolean).join(" / ");
const txt = n => (n ? n.textContent.replace(/\s+/g, " ").trim() : "none");
const say = (...a) => console.log(a.join(" ").replace(/\d+m \d+s/g, "T"));
const main = new Node("main");
const ctx = { main, query: new URLSearchParams("window=24h"), reload() {} };
const d = await ov.load(ctx);
d.ov = await handle("GET", "/api/ui/overview?window=24h", null, "noagent");
ov.view(ctx, d);
walk(main, n => {
  const sc = n.attrs && n.attrs["data-scope"] || "";
  if (sc.startsWith("capability:")) say("row:", n.kids.map(txt).join(" | "));
  if (sc === "capability-note") say("note:", txt(n));
});
for (const n of burstDetail(d.ov.burst, BURST_NO_AGENT)) if (n.attrs["data-scope"] === "burst-note") say("burst:", txt(n)); // in Settings
for (const g of d.ov.waiting.groups) say("group:", g.repo, w.groupWords(g), "/", w.plainWhy(g), "/", w.whyLines(g).join(" / "));
say("tile:", both(w.runnersSentence(d.ov.waiting, { idle: 1, busy: 5, waiting: true })), "/", w.tileWords(d.ov.waiting));
say("runners:", d.ov.runners.online, d.ov.runners.busy);
const scoped = await handle("GET", "/api/ui/overview?window=24h&runner_labels=size-s", null, "noagent");
say("filtered:", scoped.capability[0].runners, scoped.capability[0].runners_no_agent || 0);
const c = await handle("GET", "/api/ui/capacity?window=7d", null, "noagent");
say("capacity:", c.fleet.runners_no_agent, c.fleet.busy_no_agent, c.pools.map(p => p.name + (p.runners_no_agent || 0)).join(" "));
process.exit(0);`)
	for _, want := range []string{
		"row: Linux X64 size-s | All busy | 7 3 without an agent | 7 3 without an agent | 0 | 5 |",
		"row: Linux X64 size-m | All busy | 1 maybe more: runner list not readable | 1 | 0 | 1 |",
		"row: Linux X64 bench | Runner free | 2 1 without an agent | 0 | 2 1 without an agent | 0 |",
		"note: Without an agent: online runners that GitHub lists and no AgentSmith agent reports.",
		"note: Runners without an agent may be missing: GitHub refuses AgentSmith the runner list of acme/api:",
		"group: acme/web 5 waiting · 7 eligible runners, all busy (3 without an agent) / All 7 runners that can take them are busy; 3 of these runners have no agent. / 7 match, all busy, on build-1; 3 of them have no agent / ",
		"group: acme/api 1 waiting · 1 eligible runner, busy / The one runner that can take it is busy. / 1 matches, busy, on build-2 / Runners without an agent may be missing: ",
		"burst: If cloud VMs were turned on, up to 2 would start now for jobs that have waited over 1 min.",
		"burst: 3 more jobs would keep waiting, because your limit is 5 VMs at once. To change it, see “VMs at once, at most” above.",
		"burst: 3 runners have the labels of your cloud VMs but no AgentSmith agent. They count toward your limit of 5 VMs at once.",
		"burst: Runners without an agent may be missing: GitHub refuses AgentSmith the runner list of acme/api: its credential needs admin access to the repo (for a GitHub App, Administration: read). So fewer VMs may be enough.",
		"runners: 6 5\n",
		"filtered: 4 0\n",
		"capacity: 4 3 darwin0 linux4",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q in\n%s", want, got)
		}
	}
}

func TestNoAgentWords(t *testing.T) {
	got := runJS(t, `const w = await import("./js/waiting.js");
const both = s => [s.text, s.more].filter(Boolean).join(" / ");
const now = Date.parse("2026-01-02T12:00:00Z"), ago = m => new Date(now - m * 60e3).toISOString();
const row = (runners, busy, bare, bareBusy, more = {}) => ({ labels: ["self-hosted", "big"], runners, busy, possible: 0, waiting: 0, waiting_runners: 0, waiting_unmatched: 0, idle_can_take: 0,
  runners_no_agent: bare, busy_no_agent: bareBusy, idle_no_agent: bare - bareBusy, ...more });
const waits = (idle, unmatched = 0) => ({ waiting: 2, oldest_created_at: ago(14), waiting_runners_no_agent: 1, waiting_unmatched: unmatched, waiting_matched_no_agent: unmatched, idle_can_take_no_agent: idle });
const state = c => console.log(w.capabilityState(c, { groups: [] }, now).join(": "));
state(row(4, 4, 3, 3));
state(row(4, 4, 3, 2));
state(row(0, 0, 1, 1, waits(0, 2)));
state(row(0, 0, 1, 0, waits(1, 2)));
const unread = { no_agent_unknown: [{ scope: "acme/web", reason: "list_refused" }] };
state(row(0, 0, 0, 0, unread));
state(row(0, 0, 0, 0, { ...unread, waiting: 1, waiting_unmatched: 1, oldest_created_at: ago(14) }));
console.log(w.plainWhy({ jobs: 1, cause: "no_match", ...unread }));
const cells = c => console.log(JSON.stringify(w.matchingCells(c)));
cells(row(4, 4, 3, 2, { no_agent_stale: true }));
cells(row(4, 4, 0, 0, { no_agent_unknown: [{ scope: "acme/web", reason: "list_not_read" }] }));
const g = (eligible, busy, bare, bareBusy, cause, more = {}) => ({ repo: "acme/web", labels: ["self-hosted", "big"], jobs: 2, cause, eligible, eligible_busy: busy, eligible_no_agent: bare, eligible_busy_no_agent: bareBusy, possible: 0,
  oldest_created_at: ago(14), matching: [...(eligible ? [{ machine_id: "m_1", machine: "build-1", runners: eligible, busy, pressure: [] }] : []), { no_agent: true, machine_id: "", machine: "", runners: bare, busy: bareBusy, pressure: [] }], ...more });
const group = x => console.log(w.groupWords(x) + " / " + w.plainWhy(x) + " / " + w.whyLines(x).join(" / "));
group(g(0, 0, 1, 1, "busy"));
group(g(1, 1, 1, 0, "idle_match"));
group(g(1, 1, 2, 2, "busy", { no_agent_stale: true, no_agent_as_of: ago(5) }));
const pic = x => ({ jobs: 2, idle_runners: 3, idle_can_take: 0, idle_possible: 0, groups: [x] });
console.log(both(w.runnersSentence(pic(g(1, 1, 1, 0, "idle_match")), { idle: 3, busy: 1, waiting: true, now })));
console.log(both(w.runnersSentence(pic(g(0, 0, 1, 1, "busy")), { idle: 3, busy: 1, waiting: true, now })));
const { burstWords } = await import("./js/burst.js");
const dry = more => burstWords({ wanted: 1, unserved: 0, max_usd_per_day: 10, ...more }, { wait_s: 600, max_vms: 6 }).join(" / ");
console.log(dry({}));
console.log(dry({ no_agent_stale: true, no_agent_as_of: ago(180), no_agent_unknown: [{ scope: "acme", reason: "list_not_read" }] }));
console.log(dry({ no_agent_unknown: [{ scope: "acme/web", reason: "list_too_old", read_at: ago(8 * 24 * 60) }] }));
console.log(dry({ reason: "stale", no_agent_stale: true, no_agent_as_of: ago(180) }));
// An old list with none of them: a 0 that is not sure.
const old = { no_agent_stale: true, no_agent_as_of: ago(180) };
console.log(w.matchingCells(row(4, 4, 0, 0, old)).unread, "|", w.matchingCells(row(4, 4, 0, 0, { ...old, stale: true })).unread, "|", w.matchingCells(row(4, 4, 0, 0, { no_agent_unknown: [{ scope: "acme", reason: "list_too_old", read_at: ago(1) }] })).unread);
console.log(w.capabilityNotes({ capability: [row(4, 4, 0, 0, old)] }).join(" / "));
state(row(0, 0, 0, 0, old));
const none = { repo: "acme/web", labels: ["self-hosted", "big"], jobs: 1, cause: "no_match", eligible: 0, eligible_busy: 0, possible: 0, oldest_created_at: ago(14), matching: [], ...old };
console.log(w.plainWhy(none), "/", w.whyLines(none).join(" / "));
// One the agents know is free too: that one is what the sentence is about.
console.log(both(w.runnersSentence({ ...pic(g(1, 1, 1, 0, "idle_match")), groups: [g(1, 1, 1, 0, "idle_match"), { ...g(2, 1, 0, 0, "idle_match"), labels: ["self-hosted", "small"], oldest_created_at: ago(12) }] }, { idle: 3, busy: 1, waiting: true, now })));
// A runner list that is old or not read: none is known, never "none can".
console.log(both(w.runnersSentence(pic(none), { idle: 3, busy: 1, waiting: true, now })));
console.log(both(w.runnersSentence({ ...pic({ ...none, ...unread }), idle_runners: 0 }, { idle: 0, busy: 1, waiting: true, now })));
// On an overloaded machine and on none.
const hot = g(3, 3, 2, 2, "saturated"); Object.assign(hot.matching[0], { pressure: ["load_high"], load_pct: 327 });
console.log(both(w.runnersSentence(pic(hot), { idle: 3, busy: 3, waiting: true, now })));`)
	want := strings.Join([]string{
		"running: All busy",
		"pass: Runner free",
		"warn: All busy",
		"warn: Runner without an agent was idle at the last read",
		"offline: No known runner can take these",
		"warn: No known runner can take these",
		"No online runner is known that can take it: a runner list could not be read.",
		`{"match":7,"busy":6,"idle":1,"waiting":0,"noAgent":{"match":"3 without an agent, last known","busy":"2 without an agent, last known","idle":"1 without an agent, last known"},"unread":null}`,
		`{"match":4,"busy":4,"idle":0,"waiting":0,"noAgent":{"match":null,"busy":null,"idle":null},"unread":"maybe more: runner list not read yet"}`,
		"2 waiting · 1 eligible runner, busy (1 without an agent) / The one runner that can take them is busy and has no agent. / 1 matches, busy, without an agent",
		"2 waiting · 2 eligible runners, 1 idle (1 without an agent) / A runner without an agent that can take them was idle at the last read. / 2 match, 1 idle, on build-1; 1 of them has no agent; idle as of the last read",
		"2 waiting · 3 eligible runners, all busy (2 without an agent) / All 3 runners that can take them are busy; 2 of these runners have no agent. / 3 match, all busy, on build-1; 2 of them have no agent / The runners without an agent are last known, as GitHub listed them at 2 Jan, 03:55 PT",
		"2 jobs are waiting for a runner. A runner without an agent that can take them was idle at the last read. / The oldest job has waited 14m 00s: a long wait.",
		"2 jobs are waiting for a runner. 3 runners are idle, but none of them can take these jobs. / The jobs ask for big. The oldest job has waited 14m 00s: a long wait. The one runner with that label is busy and has no agent.",
		"If cloud VMs were turned on, 1 would start now for a job that has waited over 10 min. This is a dry run: nothing is started and nothing is spent. / Nothing was recorded in the last 24 hours, so there is no cost to show.",
		"If cloud VMs were turned on, at most 1 would start now for a job that has waited over 10 min. This is a dry run: nothing is started and nothing is spent. / Nothing was recorded in the last 24 hours, so there is no cost to show. / Runners without an agent may be missing: the runner list of acme has not been read yet: AgentSmith reads it at its next sync with GitHub. So fewer VMs may be enough. / GitHub's runner list was last read at 2 Jan, 01:00 PT: runners without an agent that started since may be missing, and those on it are not counted here. So fewer VMs may be enough.",
		"If cloud VMs were turned on, at most 1 would start now for a job that has waited over 10 min. This is a dry run: nothing is started and nothing is spent. / Nothing was recorded in the last 24 hours, so there is no cost to show. / Runners without an agent may be missing: the runner list of acme/web was last read at 25 Dec, 04:00 PT, over 7 days ago: too old to use. So fewer VMs may be enough.",
		"How many cloud VMs would start now is not known: the list of waiting jobs is not up to date. This is a dry run: nothing is started and nothing is spent. / Nothing was recorded in the last 24 hours, so there is no cost to show.",
		"maybe more: runner list last read at 2 Jan, 01:00 PT | null | maybe more: runner list too old to use",
		"GitHub's runner list was last read at 2 Jan, 01:00 PT: runners without an agent that started since may be missing.",
		"offline: No known runner can take these",
		"No online runner is known that can take it: GitHub's runner list is old. / no online runner matches / GitHub's runner list was last read at 2 Jan, 01:00 PT: runners without an agent that started since may be missing",
		"4 jobs are waiting for a runner. A runner that can take 2 of them is idle, yet the oldest of those has waited 12m 00s: a long wait. / The oldest job has waited 14m 00s: a long wait. A runner without an agent that can take it was idle at the last read.",
		"1 job is waiting for a runner. 3 runners are idle, but none of them can take this job, and no other runner is known that can take it. / The job asks for big. It has waited 14m 00s: a long wait.",
		"1 job is waiting for a runner. No online runner is known that can take it: a runner list could not be read. / It has waited 14m 00s: a long wait.",
		"2 jobs are waiting for a runner. 3 runners are idle, but none of them can take these jobs. / The jobs ask for big. The oldest job has waited 14m 00s: a long wait. The 5 runners with that label are all busy, on build-1, which is overloaded; 2 of these runners have no agent.",
	}, "\n")
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}
