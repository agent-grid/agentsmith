package web

import (
	"regexp"
	"strings"
	"testing"
)

// ?mock=unknownlabels (#501): every view of a fleet where GitHub refuses the
// runner list of a repo says the same: a runner counts for the labels its jobs
// prove, only might match any other job, and is never a mismatch.
func TestMockUnknownLabels(t *testing.T) {
	t.Parallel()
	got := runJS(t, mockPrelude+`
const w = await import("./js/waiting.js");
const r = await import("./js/routing.js");
const get = p => handle("GET", p, null, "unknownlabels");
const ov = await get("/api/ui/overview?window=24h");
const s = w.runnersSentence(ov.waiting, { idle: ov.waiting.idle_runners, busy: ov.runners.busy, waiting: true });
const T = x => x.replace(/\d+m \d+s/g, "T").replace(/\d\d:\d\d(:\d\d)?/g, "CLOCK");
console.log(T(s.text + " / " + s.more + " [" + s.tone + "]"));
console.log(w.tileWords(ov.waiting));
for (const g of ov.waiting.groups) console.log(g.labels.join(), g.cause, "|", w.groupWords(g), "|", w.whyLines(g).join(" / "));
for (const c of ov.capability) console.log(c.labels.join(), JSON.stringify(w.capabilityState(c, ov.waiting)[1]), JSON.stringify(w.possibleCells(c)));
console.log(w.capabilityNotes(ov).join("\n"));
for (const repo of ["acme/web", "acme/api"]) {
  const rt = await get("/api/ui/repos/" + repo + "/routing");
  for (const j of rt.items) console.log(repo, j.job, "|", r.summaryText(j), "|", j.machines.map(m => m.machine + ": " + (m.eligible_runners || r.reasonText(m, repo))).join("; "));
}
for (const m of (await get("/api/ui/machines")).items) console.log(m.display_name, String(w.machineWaitingWords(m.waiting)).replace(/\u2011/g, "-"), "|", w.machineWaitingTip(m.waiting).join(" "));
for (const q of ["release-linux", "self-hosted", "signing-linux&repos=acme/web", "signing-linux&runner_groups=acme:31"]) console.log(q, JSON.stringify((await get("/api/ui/runner-labels?runner_labels=" + q)).matching));
process.exit(0);`)
	want := strings.Join([]string{
		"2 jobs are waiting for a runner. 3 runners are idle, but none of them is sure to take these jobs: 1 idle runner might (labels not known). / 1 of the jobs asks for Linux and X64; 1 more is in 1 other label set. The oldest job has waited T: a long wait. It asks for Linux and X64, and no runner is sure to take it: 2 runners might, 1 busy and 1 idle (labels not known). [warn]",
		"acme/web's 1 waiting need Linux X64: 2 runners may match (labels not known), 1 idle, on build-1 (+1 other group)",
		"self-hosted,Linux,X64 runner_labels_unknown | 1 waiting · no eligible runner online · 2 runners may match (labels not known) | 2 runners may match (labels not known), 1 idle, on build-1 / May run on a release-only runner (release-linux) / 1 idle might: its labels are not known · 1 idle doesn't have the self-hosted, Linux and X64 labels (on a Linux X64 machine) · 1 idle is Linux X64, registered to acme/api",
		"release-linux busy | 1 waiting · 1 eligible runner, busy · 1 runner may match (labels not known) | 1 matches, busy, on build-1 / Can run on a release-only runner (release-linux) / 1 idle might: its labels are not known · 1 idle doesn't have the release-linux label (Linux X64) · 1 idle is Linux X64, registered to acme/api",
		`self-hosted,Linux,X64 "1 runner that might match is idle; labels not known" {"match":"+2 labels not known","busy":"+1 labels not known","idle":"+1 labels not known"}`,
		`release-linux "All busy · 1 idle runner might take acme/web's job" {"match":"+1 labels not known","idle":"+1 labels not known"}`,
		`signing-linux "Runner free" {"match":"+2 labels not known","busy":"+1 labels not known","idle":"+1 labels not known"}`,
		`self-hosted,Linux,X64,size-s "Runner free" null`,
		"Labels not known: GitHub did not give AgentSmith the runner's labels. It then counts as able only for a job whose labels are all on jobs it ran in the last 30 days, and as possible for any other. The labels of 2 runners are not known: GitHub refuses AgentSmith the runner list of acme/web: its credential needs admin access to the repo (for a GitHub App, Administration: read).",
		"acme/web test | eligible runners: none for sure; possibly 2 more through runners whose labels are not known | build-1: possibly 2 runners: labels not known; release-1: label mismatch: missing self-hosted, Linux, X64; build-2: no runner for acme/web",
		"acme/web publish | eligible runners: 1 on build-1; possibly 1 more through runners whose labels are not known | build-1: 1; release-1: label mismatch: missing release-linux; build-2: no runner for acme/web",
		"acme/web sign | eligible runners: 1 on release-1; possibly 2 more through runners whose labels are not known | release-1: 1; build-1: possibly 2 runners: labels not known; build-2: no runner for acme/web",
		"acme/api go test | eligible runners: 2 on build-2 | build-2: 2; build-1: no runner for acme/api; release-1: label mismatch: missing self-hosted, Linux, X64, size-s",
		"acme/api sign | eligible runners: 1 on release-1 | release-1: 1; build-1: no runner for acme/api; build-2: label mismatch: missing signing-linux",
		"build-1 1 matches the waiting jobs, busy | 1 of its runners can take jobs waiting now, 1 busy. 1 runner may take jobs waiting now (labels not known), 0 busy.",
		"release-1 1 idle can't take the waiting jobs: they need the self-hosted, Linux and X64 labels | 1 idle doesn't have the self-hosted, Linux and X64 labels (on a Linux X64 machine): can't take the jobs waiting now.",
		"build-2 1 idle can't take the waiting jobs: registered to acme/api | 1 idle is Linux X64, registered to acme/api: can't take the jobs waiting now.",
		`release-linux {"total":1,"online":1,"busy":1,"reserved":1,"labels_unknown":1}`,
		`self-hosted {"total":2,"online":2,"busy":1,"reserved":0,"labels_unknown":2}`,
		`signing-linux&repos=acme/web {"total":1,"online":1,"busy":0,"reserved":0,"labels_unknown":2}`,
		`signing-linux&runner_groups=acme:31 {"total":1,"online":1,"busy":0,"reserved":0}`,
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// Each reason says what would make the labels known.
func TestUnknownReasonRemedies(t *testing.T) {
	t.Parallel()
	got := runJS(t, `const w = await import("./js/waiting.js");
for (const reason of ["list_refused", "list_not_read", "repo_not_watched", "not_listed", "groups_not_read", "not_in_groups", "registration_unknown"])
  console.log(w.unknownReason({ reason, scope: reason.includes("groups") ? "acme" : "acme/web" }));
process.exit(0);`)
	want := strings.Join([]string{
		"GitHub refuses AgentSmith the runner list of acme/web: its credential needs admin access to the repo (for a GitHub App, Administration: read)",
		"the runner list of acme/web has not been read yet: AgentSmith reads it at its next sync with GitHub",
		"the repo acme/web is not watched, so its runner list is not read: watch it in Settings",
		"GitHub's runner list of acme/web does not have them: if they have an observe entry on the machine, check its repo, name and ID; if they are org runners, give the credential read access to the organization's self-hosted runners",
		"the runner groups of acme could not be read: the credential needs read access to the organization's self-hosted runners",
		"the runner groups AgentSmith read in acme do not give their labels: check that GitHub still lists them in one of those groups and, if they have an observe entry on the machine, its name and ID",
		"the agent cannot read where they are registered: give their repo or org, name and ID in an observe entry on the machine",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The machine page says where GitHub has a runner when the agent says
// otherwise, and what is known of labels it could not read; Routing says that
// GitHub refused the runner list and what would fix it.
func TestUnknownLabelsPages(t *testing.T) {
	t.Parallel()
	got := runJS(t, `globalThis.GH_STATE = "connected";`+cardHarness+`
const { handle } = await import("./js/mock.js");
const { routingPanel } = await import("./js/routing.js");
const { view } = await import("./js/pages/machine.js");
const labels = await import("./js/runnerlabels.js");
const txt = n => n.textContent.replace(/\s+/g, " ").trim();
const scoped = (n, want) => walk(n, x => { if (x.attrs && want.includes(x.attrs["data-scope"])) console.log(x.attrs["data-scope"] + ": " + txt(x)); });
const get = p => handle("GET", p, null, "unknownlabels");
for (const id of ["m_unkn00000000001", "m_unkn00000000002"]) {
  const main = new Node("main");
  view({ main, params: { id }, query: new URLSearchParams("window=24h"), setQuery() {}, reload() {} }, await get("/api/ui/machines/" + id));
  scoped(main, ["runner-registration", "runner-labels-unknown"]);
}
for (const repo of ["acme/web", "acme/api"]) {
  const p = routingPanel(await get("/api/ui/repos/" + repo + "/routing"));
  scoped(p, ["routing-unknown"]);
}
const sel = { selected: ["release-linux"], groups: [], loaded: true, matching: { total: 0, online: 0, busy: 0, reserved: 0, labels_unknown: 2 } };
console.log(txt(labels.summary(sel, null, "")));
process.exit(0);`)
	got = regexp.MustCompile(`at [A-Za-z0-9:, ]+\. To let`).ReplaceAllString(got, "at CLOCK. To let")
	want := strings.Join([]string{
		"runner-labels-unknown: release-linux From jobs it ran; it may have others. GitHub refuses AgentSmith the runner list of acme/web: its credential needs admin access to the repo (for a GitHub App, Administration: read).",
		"runner-labels-unknown: Labels not known. GitHub refuses AgentSmith the runner list of acme/web: its credential needs admin access to the repo (for a GitHub App, Administration: read).",
		"runner-registration: The agent reports this runner as registered to acme/api; GitHub lists it as an org runner of acme. Shown as GitHub lists it.",
		"routing-unknown: GitHub refused AgentSmith the runner list of acme/web (HTTP 403) at CLOCK. To let it read the labels of the repo's runners, give its GitHub credential admin access to the repo (for a GitHub App, Administration: read). Labels not known: GitHub did not give AgentSmith the runner's labels. It then counts as able only for a job whose labels are all on jobs it ran in the last 30 days, and as possible for any other.",
		"Matching runners now No runner is known to match the selected filters. 2 might match: their labels are not known.",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
