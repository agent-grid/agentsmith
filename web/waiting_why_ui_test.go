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
].join("\n"));`)
	want := strings.Join([]string{
		"macOS · mac-ci",
		"2 match, both busy, on mac-1. The machine that can take them is 94% disk-full and swapping",
		"4 idle are Linux ARM64, registered to acme/api · 2 idle lack mac-ci (macOS ARM64) · 2 idle are release-only (acme-release, mac-release)",
		"acme/web's 7 waiting need macOS · mac-ci: 2 match, both busy, on mac-1",
		"8 idle can't take them: 4 for acme/api · 2 lack mac-ci · 2 release-only",
		"no online runner matches",
		"2 match, 1 idle, on mac-1",
		"2 match, both busy, on mac-1",
		"queued,warn,fail",
		"2 match waiting, busy",
		"4 for acme/api",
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
