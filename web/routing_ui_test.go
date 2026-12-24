package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The Routing panel and the "Why here?" line (SPEC.md §3.5) build their
// sentences from fixed reason codes and named fields.
func TestRoutingWords(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dom := filepath.Join(dir, "dom.mjs")
	if err := os.WriteFile(dom, []byte(fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
const rt = await import("./js/routing.js");
const job = { workflow: "CI", job: "test", labels: ["self-hosted", "linux"], hosted: false, eligible_runners: 4, possible_runners: 1, unplaced_eligible: 0,
  machines: [{ machine_id: "m_1", machine: "build-1", eligible_runners: 4 }, { machine_id: "m_2", machine: "mac-1", eligible_runners: 0, reason: "label_mismatch", missing_labels: ["linux"] }] };
const lines = [
  rt.summaryText(job),
  rt.reasonText(job.machines[1], "acme/web"),
  rt.reasonText({ reason: "no_runner" }, "acme/web"),
  rt.reasonText({ reason: "org_runner", possible_runners: 1 }, "acme/web"),
  rt.reasonText({ reason: "drained" }, "acme/web"),
  rt.summaryText({ hosted: true, machines: [] }),
  rt.runsOn(job.labels),
  rt.placementText({ reason: "matched", labels: ["self-hosted", "agentsmith"], eligible: 4, idle: 3, runner: "build-1-3f2a", machine: "build-1" }),
  rt.placementText({ reason: "waited_busy", eligible: 4, queue_s: 360 }),
  rt.placementText({ reason: "hosted" }),
  rt.placementText({ reason: "observed", runner: "ci-old", machine: "mac-1" }),
  rt.placementText({ reason: "unknown" }),
];
console.log(lines.join("\n"));
const panel = rt.routingPanel({ repo: "acme/web", items: [job] });
if (!panel.textContent.includes("4 eligible runners") || !panel.textContent.includes("missing linux")) console.log("panel: " + panel.textContent);
if (!rt.routingPanel({ items: [] }).textContent.includes("No jobs")) console.log("empty panel");
const wait = { workflow: "Release", job: "publish", labels: ["self-hosted", "gpu"], hosted: false, eligible_runners: 0, possible_runners: 0, unplaced_eligible: 0,
  machines: [{ machine_id: "m_4", machine: "build-4", eligible_runners: 0, reason: "label_mismatch", missing_labels: ["gpu"] }] };
const wp = rt.routingPanel({ repo: "acme/web", items: [wait] }).textContent;
if (rt.summaryText(wait) !== "No runner can take this job; it will wait" || !wp.includes("Run this repo on my fleet") || wp.includes("0 on build-4")) console.log("will wait: " + wp);
process.exit(0);`)
	want := strings.Join([]string{
		"eligible runners: 4 on build-1; possibly 1 more through org runners",
		"label mismatch: missing linux",
		"no runner for acme/web",
		"org runner: group access not verified (possibly 1 runner)",
		"drained",
		"Runs on GitHub-hosted runners: no fleet runner can take it, because GitHub-hosted labels are not self-hosted labels",
		"runs-on: [self-hosted, linux]",
		"Matched [self-hosted, agentsmith]. 4 runners can take it now, 3 idle at the time (approximate, from machine samples). GitHub picked runner build-1-3f2a on machine build-1.",
		"Waited 6m 00s: the runners that can take it were busy (approximate, from machine samples).",
		"Ran on GitHub-hosted: its labels match no fleet runner.",
		"Ran on an observed runner ci-old on mac-1.",
		"Not picked up by a runner AgentSmith can see.",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
