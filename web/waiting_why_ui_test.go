package web

import (
	"strings"
	"testing"
)

// #187: each waiting group in plain words, from the server's fixed codes.
func TestWaitingWhyWords(t *testing.T) {
	got := runJS(t, `const w = await import("./js/waiting.js");
const g = { repo: "acme/web", labels: ["self-hosted", "macOS", "mac-ci"], jobs: 7, eligible: 2, eligible_busy: 2, possible: 0, cause: "saturated",
  ask: { os: "macOS", arch: "", labels: ["mac-ci"] },
  matching: [{ machine_id: "m_1", machine: "mac-1", runners: 2, busy: 2, pressure: ["disk_full", "memory_swap"], disk_pct: 94.2 }],
  idle: [
    { reason: "other_repo", runners: 4, os: "Linux", arch: "ARM64", scope: "acme/api" },
    { reason: "missing_labels", runners: 2, os: "macOS", arch: "ARM64", missing: ["mac-ci"] },
    { reason: "release_only", runners: 1, os: "Linux", arch: "X64", reserved_label: "acme-release" },
    { reason: "release_only", runners: 1, os: "macOS", arch: "ARM64", reserved_label: "mac-release" },
  ] };
const ov = { jobs: 7, groups: [g] };
console.log([
  w.askWords(g),
  ...w.whyLines(g),
  w.tileWords(ov),
  w.tileIdleWords(ov),
  w.matchWords({ matching: [] }),
  w.matchWords({ matching: [{ machine: "mac-1", runners: 2, busy: 1 }] }),
  w.whyLines({ ...g, cause: "busy", matching: [{ ...g.matching[0], pressure: [] }], idle: [] })[0],
  [w.waitKind(120), w.waitKind(601), w.waitKind(1801)].join(","),
  w.machineWaitingWords({ match_runners: 2, match_busy: 2, pressure: ["disk_full"], idle: [] }),
  w.machineWaitingWords({ match_runners: 0, match_busy: 0, pressure: [], idle: [{ reason: "other_repo", runners: 4, scope: "acme/api" }] }),
  w.reservedMatchWords({ matching: [{ machine: "release-2", runners: 1, busy: 0, reserved: 1, reserved_labels: ["mac-release"] }] }),
  w.reservedMatchWords({ matching: [], reserved_possible: [{ machine: "org-1", runners: 2, labels: ["acme-release"] }] }),
  String(w.reservedMatchWords(g)),
  w.idleWords({ reason: "wrong_platform", runners: 2, os: "Linux", arch: "X64" }),
  w.idleWords({ reason: "wrong_platform", runners: 1, os: "", arch: "" }),
  w.shortIdle({ reason: "missing_labels", runners: 1, missing: ["mac-ci"] }),
  w.shortIdle({ reason: "wrong_platform", runners: 1, os: "Linux", arch: "X64" }),
  JSON.stringify(w.machineWaitingWords({ match_runners: 0, idle: [{ reason: "release_only", runners: 1, reserved_label: "acme-release" }] })),
  JSON.stringify(w.machineWaitingWords({ match_runners: 0, idle: [{ reason: "missing_labels", runners: 1, missing: ["mac-ci"] }] })),
  w.machineWaitingWords({ match_runners: 1, match_busy: 0, idle: [] }),
].join("\n"));`)
	want := strings.Join([]string{
		"macOS · mac-ci",
		"2 match, both busy, on mac-1. The machine that can take them is 94% disk-full and swapping",
		"4 idle are Linux ARM64, registered to acme/api · 2 idle don't have the mac-ci label (macOS ARM64) · 2 idle are kept for releases (acme-release, mac-release)",
		"acme/web's 7 waiting need macOS · mac-ci: 2 match, both busy, on mac-1, which is 94% disk-full and swapping",
		"8 idle runners can't take them: 4 registered to acme/api · 2 without the mac-ci label · 2 kept for releases",
		"no online runner matches",
		"2 match, 1 idle, on mac-1",
		"2 match, both busy, on mac-1",
		"queued,warn,fail",
		"2 match the waiting jobs, both busy",
		"4 idle can't take the waiting jobs: registered to acme/api",
		"Can run on a release-only runner (mac-release)",
		"May run on 2 release-only org runners (acme-release)",
		"null",
		"2 idle are Linux X64",
		"1 idle is on another platform",
		"1 without the mac-ci label",
		"1 is Linux X64",
		"\"1 idle can't take the waiting jobs: kept for releases\"",
		"\"1 idle can't take the waiting jobs: they need the mac\u2011ci label\"",
		"1 matches the waiting jobs, 1 idle",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// ?mock=saturated reproduces #187: seven waiting on mac-1's busy, disk-full,
// swapping runners, beside eight idle runners that can't take them.
func TestMockSaturated(t *testing.T) {
	got := runJS(t, mockPrelude+`
const ov = await handle("GET", "/api/ui/overview?window=24h", null, "saturated");
const g = ov.waiting.groups[0];
console.log([ov.waiting.jobs, ov.runners.online, ov.runners.busy, ov.runners.reserved, g.cause, g.matching[0].machine, g.matching[0].pressure.join("+"),
  g.idle.map(i => i.reason + ":" + i.runners).join(",")].join(" "));
const ms = await handle("GET", "/api/ui/machines", null, "saturated");
console.log(ms.items.map(m => m.display_name + "=" + (m.waiting ? (m.waiting.match_runners ? "match" + m.waiting.match_runners : m.waiting.idle.map(i => i.reason).join("+")) : "-")).join(","));
// ?mock=waiting is unchanged by the fixture switch.
const w = await handle("GET", "/api/ui/overview?window=24h", null, "waiting");
console.log([w.waiting.jobs, w.runners.online, w.waiting.groups[0].cause].join(" "));`)
	want := strings.Join([]string{
		"7 11 3 2 saturated mac-1 disk_full+memory_swap other_repo:4,missing_labels:2,release_only:1,release_only:1",
		"mac-1=match2,build-1=other_repo,build-2=,laptop-1=missing_labels,release-1=release_only,release-2=release_only",
		"6 8 busy",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// Slot 1 (#195): the tip says the cause in the row's words; a queue that
// mixes an old hosted job with young self-hosted jobs gets the hosted
// counting row and no self-hosted row, and the reverse.
func TestQueueRowsPlanMixed(t *testing.T) {
	got := runJS(t, `const w = await import("./js/waiting.js");
const now = Date.parse("2026-11-30T12:00:00Z");
const at = m => new Date(now - m * 60000).toISOString();
const hosted = { repo: "acme/web", labels: ["ubuntu-latest"], jobs: 2, hosted: true, oldest_created_at: at(40) };
const young = { repo: "acme/web", labels: ["self-hosted", "macOS"], jobs: 3, hosted: false, oldest_created_at: at(0.5), eligible: 1, eligible_busy: 1, matching: [{ machine: "mac-1", runners: 1, busy: 1, pressure: [] }], cause: "busy" };
const old = { ...young, oldest_created_at: at(20) };
const show = p => [p.rows.map(r => r.g.labels.join("+") + "@" + Math.round(r.waitS / 60)).join(",") || "-", p.other ? p.other.jobs + "@" + Math.round(p.other.oldestS / 60) : "-"].join(" ");
console.log(show(w.queueRowsPlan({ groups: [hosted, young] }, now, 60, 3)));
console.log(show(w.queueRowsPlan({ groups: [old, { ...hosted, oldest_created_at: at(0.2) }] }, now, 60, 3)));
console.log(w.causeText(old));
console.log(w.causeText({ ...old, cause: "saturated", matching: [{ machine: "mac-1", runners: 1, busy: 1, pressure: ["disk_full"], disk_pct: 94 }] }));`)
	want := strings.Join([]string{
		"- 2@40",
		"self-hosted+macOS@20 -",
		"1 matches, busy, on mac-1",
		"The machine that can take them is 94% disk-full",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// An idle runner whose repo the agent can't read has no scope (the server
// omits it), and os, arch or missing can be empty too: no waiting line ends
// on a dangling "registered to", "for" or comma (#197 review). Every reason
// with every field empty, then the cases with real data.
func TestIdleWordsNeverEndMidSentence(t *testing.T) {
	got := runJS(t, `const w = await import("./js/waiting.js");
const reasons = ["other_repo", "wrong_platform", "missing_labels", "release_only", "org_runner", "something_new"];
const bad = [];
for (const reason of reasons) for (const runners of [1, 2]) {
  const it = { reason, runners };
  for (const s of [w.idleWords(it), w.shortIdle(it), w.machineWaitingWords({ match_runners: 0, match_busy: 0, pressure: [], idle: [it] }) || ""]) {
    if (/(\bto|\bfor|\bis|\bare|\blacks?|,)\s*$/.test(s) || /\bundefined\b|\bnull\b|, ,|\s,/.test(s)) bad.push(reason + ": " + JSON.stringify(s));
  }
}
console.log(bad.join("\n") || "ok");
console.log(w.idleWords({ reason: "other_repo", runners: 1, os: "macOS", arch: "ARM64" }));
console.log(w.shortIdle({ reason: "other_repo", runners: 1 }));
console.log(w.machineWaitingWords({ idle: [{ reason: "other_repo", runners: 1 }] }));
console.log(w.idleWords({ reason: "other_repo", runners: 4, os: "Linux", arch: "ARM64", scope: "acme/api" }));
console.log(w.shortIdle({ reason: "other_repo", runners: 4, scope: "acme/api" }));
console.log(w.idleWords({ reason: "missing_labels", runners: 2, missing: ["mac-ci"], os: "macOS", arch: "ARM64" }));
process.exit(0);`)
	want := strings.Join([]string{
		"ok",
		"1 idle is macOS ARM64, registered to a repo the agent can't read",
		"1 registered to an unknown repo",
		"1 idle can't take the waiting jobs: for an unknown repo",
		"4 idle are Linux ARM64, registered to acme/api",
		"4 registered to acme/api",
		"2 idle don't have the mac-ci label (macOS ARM64)",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
