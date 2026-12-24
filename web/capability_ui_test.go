package web

import (
	"strings"
	"testing"
)

// The Busy runners sentence (SPEC.md §7): whether a job waits while a runner
// that can take it idles, and never "N runners are idle." in the ok tone
// while any job waits.
func TestRunnersSentence(t *testing.T) {
	t.Parallel()
	got := runJS(t, `const w = await import("./js/waiting.js");
const now = Date.parse("2026-01-02T12:00:00Z");
const g = (min, labels, cause, jobs = 1, more = {}) => ({ repo: "acme/web", labels, jobs, cause, hosted: cause === "hosted",
  oldest_created_at: new Date(now - min * 60e3).toISOString(), ...more });
const m = (runners, busy) => ({ matching: [{ machine: "build-1", runners, busy, pressure: [] }] });
const BIG = ["self-hosted", "linux", "big"], GPU = ["self-hosted", "gpu"];
const pic = (groups, idle, more = {}) => ({ jobs: groups.reduce((a, x) => a + x.jobs, 0), idle_runners: idle, idle_can_take: 0, idle_possible: 0, groups, ...more });
const say = (name, wait, idle = 7, waiting = true, busy = 6) => {
  const s = w.runnersSentence(wait, { idle, busy, waiting, now });
  console.log(name + ": " + [s.text, s.more].filter(Boolean).join(" / ") + " [" + (s.tone || "plain") + "]");
};
say("nothing waits", pic([], 7), 7, false);
say("no match", pic([g(7, BIG, "no_match", 2)], 7));
say("no match, nothing busy", pic([g(7, BIG, "no_match")], 1), 1, true, 0);
say("busy", pic([g(12, BIG, "busy", 2, m(2, 2))], 7));
say("several sets", pic([g(35, BIG, "busy", 2, m(2, 2)), g(5, ["BIG", "linux", "self-hosted"], "busy", 1, m(1, 1)), g(4, GPU, "no_match", 2)], 7));
say("org, idle", pic([g(5, GPU, "org_only", 2, { possible: 1 })], 7, { idle_possible: 1 }));
say("org, busy", pic([g(5, GPU, "org_only", 2, { possible: 1, possible_busy: 1 })], 7));
say("org, some idle", pic([g(5, GPU, "org_only", 2, { possible: 3, possible_busy: 1 })], 7, { idle_possible: 2 }));
say("org, no idle runner", pic([g(14, GPU, "org_only", 1, { possible: 3, possible_busy: 3 })], 0), 0);
say("busy, idle org runners might", pic([g(5, GPU, "busy", 2, { ...m(2, 2), eligible: 2, eligible_busy: 2, possible: 2, possible_busy: 0 })], 7, { idle_possible: 2 }));
say("several sets, one with an idle org runner", pic([g(12, BIG, "busy", 2, m(2, 2)), g(5, GPU, "org_only", 1, { possible: 2, possible_busy: 1 })], 7, { idle_possible: 1 }));
say("oldest org only, a newer set too", pic([g(12, GPU, "org_only", 1, { possible: 2, possible_busy: 2 }), g(5, BIG, "no_match")], 7));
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
// #498: no runner idle, and only jobs no runner of the fleet explains wait.
say("hosted long, all busy", pic([g(50, ["ubuntu-latest"], "hosted")], 0), 0);
say("hosted, all busy", pic([g(2, ["ubuntu-latest"], "hosted", 3)], 0), 0);
say("nothing waits, all busy", pic([], 0), 0);
say("unlabelled long, all busy", pic([g(50, [], "labels_unknown")], 0), 0);
say("unlabelled and hosted long", pic([g(12, [], "labels_unknown"), g(35, ["ubuntu-latest"], "hosted", 2)], 7));
// #501: runners whose labels are not known.
const unk = (n, busy, idle) => [g(12, ["release-linux"], "runner_labels_unknown", 1, { possible: n, possible_busy: busy, possible_labels_unknown: n }), { idle_possible: idle, idle_possible_labels_unknown: idle }];
{ const [x, more] = unk(1, 0, 1); say("labels not known, idle", pic([x], 7, more)); }
{ const [x, more] = unk(2, 2, 0); say("labels not known, busy", pic([x], 7, more)); }
say("some of each", pic([g(12, GPU, "org_only", 1, { possible: 3, possible_busy: 1, possible_labels_unknown: 1 })], 7, { idle_possible: 2, idle_possible_labels_unknown: 1 }));
say("labelled and unlabelled", pic([g(50, [], "labels_unknown", 3), g(7, BIG, "no_match", 2)], 7));
say("live list only", pic([], 3), 3);
say("no waiting picture", null, 1);`)
	want := strings.Join([]string{
		"nothing waits: 7 runners are idle. [ok]",
		"no match: 2 jobs are waiting for a runner. 7 runners are idle, but none of them can take these jobs, and no busy runner can take them either. / The jobs ask for linux and big. [plain]",
		"no match, nothing busy: 1 job is waiting for a runner. 1 runner is idle, but it can't take this job. / The job asks for linux and big. [plain]",
		"busy: 2 jobs are waiting for a runner. 7 runners are idle, but none of them can take these jobs. / The jobs ask for linux and big. The oldest job has waited 12m 00s: a long wait. The 2 runners with those labels are both busy, on build-1. [warn]",
		"several sets: 5 jobs are waiting for a runner. 7 runners are idle, but none of them can take these jobs. / 3 of the jobs ask for BIG and linux; 2 more ask for gpu. The oldest job has waited 35m 00s: far too long. It asks for linux and big, and the 2 runners that can take it are both busy, on build-1. [fail]",
		"org, idle: 2 jobs are waiting for a runner. 7 runners are idle, but none of them is sure to take these jobs: 1 org runner might, and it is idle (group access not verified). / The jobs ask for gpu. [plain]",
		"org, busy: 2 jobs are waiting for a runner. 7 runners are idle, but none of them can take these jobs. / The jobs ask for gpu. No runner is sure to take them: 1 org runner might, but it is busy (group access not verified). [plain]",
		"org, some idle: 2 jobs are waiting for a runner. 7 runners are idle, but none of them is sure to take these jobs: 3 org runners might, 1 busy and 2 idle (group access not verified). / The jobs ask for gpu. [plain]",
		"org, no idle runner: 1 job is waiting for a runner. No runner is sure to take it: 3 org runners might, all busy (group access not verified). / It has waited 14m 00s: a long wait. [warn]",
		"busy, idle org runners might: 2 jobs are waiting for a runner. 7 runners are idle, but none of them is sure to take these jobs: 2 org runners might, both idle (group access not verified). / The jobs ask for gpu. The 2 runners that can take them are both busy, on build-1. [plain]",
		"several sets, one with an idle org runner: 3 jobs are waiting for a runner. 7 runners are idle, but none of them is sure to take these jobs: 1 idle org runner might (group access not verified). / 2 of the jobs ask for linux and big; 1 more asks for gpu. The oldest job has waited 12m 00s: a long wait. It asks for linux and big, and the 2 runners with those labels are both busy, on build-1. [warn]",
		"oldest org only, a newer set too: 2 jobs are waiting for a runner. 7 runners are idle, but none of them can take these jobs. / 1 of the jobs asks for gpu; 1 more asks for linux and big. The oldest job has waited 12m 00s: a long wait. It asks for gpu, and no runner is sure to take it: 2 org runners might, both busy (group access not verified). [warn]",
		"no idle runner: 2 jobs are waiting for a runner. The 2 runners that can take them are both busy, on build-1. [plain]",
		"idle match, fresh: 2 jobs are waiting for a runner. A runner that can take them is free: GitHub should start one soon. [plain]",
		"idle match, long: 2 jobs are waiting for a runner. A runner that can take them is idle, yet the oldest job has waited 14m 00s: a long wait. [warn]",
		"idle match, one of two sets: 2 jobs are waiting for a runner. A runner that can take 1 of them is idle, yet that one has waited 31m 00s: far too long. / The oldest job has waited 40m 00s: far too long. No online runner can take it. [fail]",
		"idle match fresh, older blocked: 3 jobs are waiting for a runner. A runner that can take 1 of them is free: GitHub should start one soon. / The oldest job has waited 12m 00s: a long wait. The 2 runners that can take it are both busy, on build-1. [warn]",
		"older no match, fresh idle match: 3 jobs are waiting for a runner. A runner that can take 2 of them is free: GitHub should start one soon. / The oldest job has waited 40m 00s: far too long. No online runner can take it. [fail]",
		"older no match, long idle match: 3 jobs are waiting for a runner. A runner that can take 2 of them is idle, yet the oldest of those has waited 14m 00s: a long wait. / The oldest job has waited 50m 00s: far too long. No online runner can take it. [fail]",
		"older busy, both fresh: 4 jobs are waiting for a runner. A runner that can take 2 of them is free: GitHub should start one soon. / The 2 runners that can take the oldest job are both busy, on build-1. [plain]",
		"fresh idle match, newer blocked: 3 jobs are waiting for a runner. A runner that can take 2 of them is free: GitHub should start one soon. [plain]",
		"long idle match, newer blocked: 3 jobs are waiting for a runner. A runner that can take 2 of them is idle, yet the oldest job has waited 35m 00s: far too long. [fail]",
		"idle match, older unlabelled: 3 jobs are waiting for a runner, 2 of them for your own runners. A runner that can take those 2 is idle, yet the oldest of those has waited 14m 00s: a long wait. / 1 other job names no labels, so what it asks for is not known, and has waited 50m 00s: far too long. [fail]",
		"one fresh idle match: 1 job is waiting for a runner. A runner that can take it is free: GitHub should start one soon. [plain]",
		"no idle runner, two groups, older unlabelled: 4 jobs are waiting for a runner, 3 of them for your own runners. No runner that can take those 3 is idle. / The 2 runners that can take the oldest of those 3 are both busy, on build-1. 1 other job names no labels, so what it asks for is not known, and has waited 50m 00s: far too long. [fail]",
		"labelled, older hosted: 4 jobs are waiting for a runner, 2 of them for your own runners. 7 runners are idle, but none of them can take those 2, and no busy runner can take them either. / Those 2 ask for linux and big. 2 other jobs ask for GitHub-hosted runners, and the oldest of those has waited 50m 00s: far too long. [fail]",
		"hosted: 2 jobs are waiting for a runner. They ask for GitHub-hosted runners: none of your runners takes them. / The oldest job has waited 12m 00s: a long wait. [warn]",
		"unlabelled: 2 jobs are waiting for a runner. What they ask for is not known from their labels: they name none, and may ask for a runner group. / The oldest job has waited 12m 00s: a long wait. [warn]",
		"one unlabelled: 1 job is waiting for a runner. What it asks for is not known from its labels: it names none, and may ask for a runner group. [plain]",
		"unlabelled and hosted: 3 jobs are waiting for a runner. 1 names no labels, so what it asks for is not known: it may ask for a runner group. / 2 ask for GitHub-hosted runners. [plain]",
		"hosted long, all busy: 1 job is waiting for a runner. It asks for GitHub-hosted runners: none of your runners takes it. / It has waited 50m 00s: far too long. Every runner is busy. [fail]",
		"hosted, all busy: 3 jobs are waiting for a runner. They ask for GitHub-hosted runners: none of your runners takes them. / Every runner is busy. [plain]",
		"nothing waits, all busy: Every runner is busy. [plain]",
		"unlabelled long, all busy: 1 job is waiting for a runner. What it asks for is not known from its labels: it names none, and may ask for a runner group. / It has waited 50m 00s: far too long. [fail]",
		"unlabelled and hosted long: 3 jobs are waiting for a runner. 1 names no labels, so what it asks for is not known: it may ask for a runner group. / It has waited 12m 00s: a long wait. 2 ask for GitHub-hosted runners. The oldest of those has waited 35m 00s: far too long. [fail]",
		"labels not known, idle: 1 job is waiting for a runner. 7 runners are idle, but none of them is sure to take this job: 1 runner might, and it is idle (labels not known). / The job asks for release-linux. It has waited 12m 00s: a long wait. [warn]",
		"labels not known, busy: 1 job is waiting for a runner. 7 runners are idle, but none of them can take this job. / The job asks for release-linux. It has waited 12m 00s: a long wait. No runner is sure to take it: 2 runners might, both busy (labels not known). [warn]",
		"some of each: 1 job is waiting for a runner. 7 runners are idle, but none of them is sure to take this job: 3 runners might, 1 busy and 2 idle (group access not verified or labels not known). / The job asks for gpu. It has waited 12m 00s: a long wait. [warn]",
		"labelled and unlabelled: 5 jobs are waiting for a runner, 2 of them for your own runners. 7 runners are idle, but none of them can take those 2, and no busy runner can take them either. / Those 2 ask for linux and big. 3 other jobs name no labels, so what they ask for is not known, and the oldest of those has waited 50m 00s: far too long. [fail]",
		"live list only: Jobs are waiting for a runner. They are not matched to runners yet: the next refresh says whether one of the 3 idle runners can take them. [plain]",
		"no waiting picture: Jobs are waiting for a runner. The server did not say whether the idle runner can take them. [plain]",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// #503: under a runner filter the sentence is about the selected runners.
// Jobs none of them can take are counted apart, set no tone, and never read
// as jobs no runner of the fleet can take.
func TestRunnersSentenceScoped(t *testing.T) {
	t.Parallel()
	got := runJS(t, `const w = await import("./js/waiting.js");
const now = Date.parse("2026-01-02T12:00:00Z");
const g = (min, labels, cause, jobs = 1, more = {}) => ({ repo: "acme/web", labels, jobs, cause, hosted: cause === "hosted",
  oldest_created_at: new Date(now - min * 60e3).toISOString(), eligible: 0, possible: 0, ...more });
const m = (runners, busy) => ({ eligible: runners, eligible_busy: busy, matching: [{ machine: "build-1", runners, busy, pressure: [] }] });
const BIG = ["self-hosted", "linux", "big"], GPU = ["self-hosted", "gpu"], MAC = ["self-hosted", "macos"];
const say = (name, groups, idle, more = {}) => {
  const s = w.runnersSentence({ scoped: true, jobs: groups.reduce((a, x) => a + x.jobs, 0), idle_runners: idle, idle_can_take: 0, idle_possible: 0, groups, ...more },
    { idle, busy: 2, waiting: groups.length > 0, now });
  console.log(name + ": " + [s.text, s.more].filter(Boolean).join(" / ") + " [" + (s.tone || "plain") + "]");
};
say("nothing waits", [], 3);
say("nothing waits, all busy", [], 0);
say("none can", [g(50, GPU, "no_match", 2)], 3);
say("none can, others can", [g(50, GPU, "no_match", 2, { eligible_outside: 1 })], 3);
say("none can, two others can", [g(50, GPU, "no_match", 2, { eligible_outside: 2 })], 3);
say("none can, others can some", [g(50, GPU, "no_match", 2, { eligible_outside: 1 }), g(40, MAC, "no_match")], 1);
say("busy", [g(12, BIG, "busy", 2, m(2, 2))], 0);
say("busy, others idle", [g(12, BIG, "busy", 2, m(2, 2))], 3);
say("busy, older job none can", [g(50, GPU, "no_match", 1, { eligible_outside: 2 }), g(5, BIG, "busy", 2, m(2, 2))], 1);
say("two sets, older job none can", [g(50, GPU, "no_match"), g(12, BIG, "busy", 1, m(1, 1)), g(5, MAC, "busy", 1, m(1, 1))], 0);
say("idle match", [g(50, GPU, "no_match"), g(14, BIG, "idle_match", 2, m(2, 1))], 1, { idle_can_take: 1 });
say("might", [g(5, GPU, "org_only", 1, { possible: 1, eligible_outside: 1 })], 1, { idle_possible: 1 });
say("might, idle one beside an able one outside, two sets", [g(12, GPU, "org_only", 1, { possible: 1, eligible_outside: 2 }), g(5, BIG, "busy", 1, m(1, 1))], 1, { idle_possible: 1 });
say("hosted and none", [g(5, ["ubuntu-latest"], "hosted"), g(4, GPU, "no_match")], 0);
const one = g(5, GPU, "no_match", 1, { eligible_outside: 1, idle: [{ reason: "missing_labels", runners: 2, os: "Linux", arch: "X64", missing: ["gpu"] }] });
console.log([w.plainWhy(one, true), w.plainWhy(one), ...w.whyLines(one, true)].join(" | "));
const pic = { scoped: true, groups: [one, g(4, BIG, "busy", 2, { ...m(2, 2), idle: one.idle })] };
console.log(w.tileWords(pic) + " | " + w.tileIdleWords(pic));
const cap = (more, groups = []) => { const [k, s] = w.capabilityState({ labels: GPU, runners: 0, busy: 0, possible: 0, waiting: 1, waiting_runners: 0, waiting_possible: 0, waiting_unmatched: 1, idle_can_take: 0, oldest_created_at: one.oldest_created_at, ...more }, { scoped: true, groups }, now); return k + ": " + s; };
console.log([cap({}), cap({ runners: 1 }), cap({ waiting: 0 }), cap({ runners: 1, busy: 1, waiting_runners: 1, waiting_unmatched: 0 }, [g(35, GPU, "busy", 1, m(1, 1))])].join(" | "));
// Two repos ask for the same labels: acme/api's job, 3 h old, is none of the
// selected runners' to take, and acme/web's two are a minute old.
const mixed = (mine, more) => cap({ runners: 2, busy: 2, waiting: 3, waiting_runners: 2, oldest_created_at: new Date(now - 180 * 60e3).toISOString(), ...more },
  [{ ...g(180, GPU, "no_match"), repo: "acme/api" }, g(mine, GPU, "busy", 2, m(2, 2))]);
console.log([mixed(1), mixed(12), mixed(1, { busy: 1, idle_can_take: 1, takeable_since: new Date(now - 60e3).toISOString() })].join(" | "));
console.log(cap({ possible: 1, waiting: 3, waiting_possible: 1, waiting_unmatched: 3, oldest_created_at: new Date(now - 180 * 60e3).toISOString() },
  [{ ...g(180, GPU, "no_match"), repo: "acme/api" }, g(1, GPU, "org_only", 2, { possible: 1 })]));
console.log(w.capabilityNotes({ capability: [], capability_unmatched: 1 }).join(" ") + " " + w.capabilityNotes({ capability: [], capability_unmatched: 3 }).join(" "));`)
	want := strings.Join([]string{
		"nothing waits: 3 runners in this filter are idle. [ok]",
		"nothing waits, all busy: Every runner in this filter is busy. [plain]",
		"none can: 2 jobs are waiting for a runner. None of the online runners in this filter can take them. [plain]",
		"none can, others can: 2 jobs are waiting for a runner. None of the online runners in this filter can take them, but a runner outside the filter can. [plain]",
		"none can, two others can: 2 jobs are waiting for a runner. None of the online runners in this filter can take them, but runners outside the filter can. [plain]",
		"none can, others can some: 3 jobs are waiting for a runner. None of the online runners in this filter can take them, but a runner outside the filter can take 2 of them. [plain]",
		"busy: 2 jobs are waiting for a runner. The 2 runners in this filter that can take them are both busy, on build-1. / The oldest job has waited 12m 00s: a long wait. [warn]",
		"busy, others idle: 2 jobs are waiting for a runner. 3 runners in this filter are idle, but none of them can take these jobs. / The jobs ask for linux and big. The oldest job has waited 12m 00s: a long wait. The 2 runners in this filter with those labels are both busy, on build-1. [warn]",
		"busy, older job none can: 3 jobs are waiting for a runner, 2 of them for runners in this filter. 1 runner in this filter is idle, but it can't take those 2. / Those 2 ask for linux and big. The 2 runners in this filter that can take them are both busy, on build-1. 1 other job is waiting, and none of the online runners in this filter can take it, but runners outside the filter can. [plain]",
		"two sets, older job none can: 3 jobs are waiting for a runner, 2 of them for runners in this filter. No runner in this filter that can take those 2 is idle. / The oldest of those 2 has waited 12m 00s: a long wait. The one runner in this filter that can take it is busy, on build-1. 1 other job is waiting, and none of the online runners in this filter can take it. [warn]",
		"idle match: 3 jobs are waiting for a runner, 2 of them for runners in this filter. A runner in this filter that can take those 2 is idle, yet the oldest of those has waited 14m 00s: a long wait. / 1 other job is waiting, and none of the online runners in this filter can take it. [warn]",
		"might: 1 job is waiting for a runner. 1 runner in this filter is idle, but it is not sure to take this job: 1 org runner might, and it is idle (group access not verified). / The job asks for gpu. 1 runner outside the filter can take it. [plain]",
		"might, idle one beside an able one outside, two sets: 2 jobs are waiting for a runner. 1 runner in this filter is idle, but it is not sure to take these jobs: 1 idle org runner might (group access not verified). / 1 of the jobs asks for gpu; 1 more asks for linux and big. The oldest job has waited 12m 00s: a long wait. It asks for gpu, and no runner in this filter is sure to take it: 1 org runner might, and it is idle (group access not verified), but 2 runners outside the filter can. [warn]",
		"hosted and none: 2 jobs are waiting for a runner. 1 asks for GitHub-hosted runners. / Every runner in this filter is busy. 1 other job is waiting, and none of the online runners in this filter can take it. [plain]",
		"None of the online runners in this filter can take it, but 1 runner outside the filter can. | No online runner can take it. | none of the online runners in this filter matches | In this filter: 2 idle don't have the gpu label (Linux X64)",
		"acme/web's 2 waiting need linux, big: 2 runners in this filter match, both busy, on build-1 (+1 other group) | 2 idle runners in this filter can't take them: 2 Linux without the gpu label",
		"queued: No online runner in this filter can take these | queued: No runner in this filter can take these: matching ones serve other repos | offline: No online runner in this filter can take these | fail: All busy",
		"queued: All busy · no runner in this filter for 1 of the 3 | warn: All busy · no runner in this filter for 1 of the 3 | queued: Runner idle: should start soon · no runner in this filter for 1 of the 3",
		"queued: An org runner in this filter that matches is idle; group access not verified · no runner in this filter for 1 of the 3",
		"1 label set that no runner in this filter matches and no job waits for is not shown. 3 label sets that no runner in this filter matches and no job waits for are not shown.",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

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
		"busy for other repos only = fail: No runner can take these: matching ones serve other repos",
		"idle for other repos only = queued: No runner can take these: matching ones serve other repos",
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
const s = w.runnersSentence(ov.waiting, { idle: ov.waiting.idle_runners, busy: ov.runners.busy, waiting: true });
console.log((s.text + " / " + s.more + " [" + s.tone + "]").replace(/\d+m \d+s/g, "T"));
console.log(w.tileWords(ov.waiting));
console.log(w.tileIdleWords(ov.waiting));
for (const g of ov.waiting.groups) console.log(g.ask.labels.join(), g.cause, g.eligible + "/" + g.eligible_busy, g.possible + "/" + g.possible_busy, w.matchWords(g));
const rt = await get("/api/ui/repos/acme/web/routing");
for (const j of rt.items) console.log(j.job, j.eligible_runners, j.possible_runners, j.machines.map(m => m.machine + ":" + (m.eligible_runners || m.reason)).join(" "));
const ms = await get("/api/ui/machines");
for (const m of ms.items) console.log(m.display_name, w.machineWaitingWords(m.waiting).replace(/\u2011/g, "-"));
const lab = await get("/api/ui/runner-labels?runner_groups=acme:22");
console.log(lab.group_options.map(g => g.name).join(), lab.matching.total, (await get("/api/ui/runner-labels?runner_groups=acme:22&repos=acme/web")).matching.total);
process.exit(0);`)
	want := strings.Join([]string{
		"5 jobs are waiting for a runner. 3 runners are idle, but none of them is sure to take these jobs: 1 idle org runner might (group access not verified). / 3 of the jobs ask for macOS and mac-ci; 2 more are in 2 other label sets. The oldest job has waited T: a long wait. It asks for linux and gpu, and no runner is sure to take it: 2 org runners might, 1 busy and 1 idle (group access not verified). [warn]",
		"acme/web's 1 waiting need Linux · gpu: 2 org runners may match, 1 idle, on gpu-1 (+2 other groups)",
		"2 idle runners can't take them: 2 Linux without the gpu label",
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
  Linux size-s | No runner can take these: matching ones serve other repos | 1 (0 for the waiting job) | 0 | 1 | 1 | T | 75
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
  Matching = Matching runners = Matching runners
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
