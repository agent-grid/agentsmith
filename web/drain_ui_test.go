package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

// runDrainJS runs a script against static/js/drain.js under Node (see
// testutil.NodePath for a machine without it). The UI has no browser test
// runner; these are the drain rules that decide what "safe to reboot" looks
// like. The JS tree is copied beside a package.json that declares ES modules,
// so no Node version has to detect the module syntax (Node 21 does not).
func runDrainJS(t *testing.T, body string) string {
	t.Helper()
	node := testutil.NodePath(t)
	dir := t.TempDir()
	if err := os.CopyFS(filepath.Join(dir, "js"), os.DirFS("static/js")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"type": "module"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "check.mjs")
	if err := os.WriteFile(script, []byte(`import * as dr from "./js/drain.js";`+"\n"+body), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := nodeCommand(node, script).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// Round 2, finding 5: Overview's own response is the authority. A stale
// summary stays stale, with its own "last known" label, even when the
// parallel Machines response captured a fresh drained a moment earlier.
func TestOverviewDrainRowUsesOnlyItsOwnSummary(t *testing.T) {
	t.Parallel()
	out := runDrainJS(t, `
const sum = {machine_id: "m", machine_name: "box-2", state: "drained", until: "reboot", stale: true,
  reported_at: "2026-11-21T14:02:00Z", waiting: 0, listening: 0};
const fresh = {id: "m", drain: {state: "drained", until: "reboot", stale: false, runners: []}};
console.log([dr.summaryKind(sum, fresh), dr.summaryLine(sum, fresh), dr.staleLabel(sum) ? "label" : "nolabel"].join("|"));
`)
	parts := strings.Split(out, "|")
	if len(parts) != 3 {
		t.Fatalf("output %q", out)
	}
	kind, line, label := parts[0], parts[1], parts[2]
	if kind != "offline" || strings.Contains(line, "safe") || label != "label" || strings.Contains(line, "last known") {
		t.Fatalf("stale summary rendered as %q", out)
	}
}

func TestDrainLauncherReasonHasItsOwnLine(t *testing.T) {
	t.Parallel()
	out := runDrainJS(t, `console.log(dr.lineOf({state: "idle", reason: "launcher", runners: []}));`)
	if out != "Idle now · a runner launcher with no known runner is still running" {
		t.Fatalf("launcher line %q", out)
	}
}

// Round 3: a stop whose time the agent's clock correction made unreliable
// says so in the history line, and keeps its possible interruption.
func TestDrainHistoryShowsTimeUncertain(t *testing.T) {
	t.Parallel()
	out := runDrainJS(t, `
const r = {root_hash: "aaaaaaaaaaaa", name: "build-1", managed: true, state: "stopped",
  signalled_at: "2026-11-21T14:02:00Z", interrupted: true, time_uncertain: true};
console.log(dr.runnerWords(r));`)
	if out != "stopped · time uncertain" {
		t.Fatalf("history line %q", out)
	}
}

// #122: runners the agent only watches never count toward a drain's line.
func TestDrainLineIgnoresWatchedRunners(t *testing.T) {
	t.Parallel()
	out := runDrainJS(t, `
console.log(dr.lineOf({ state: "draining", runners: [{ managed: true, state: "job" }, { managed: false, state: "job" }] }));
console.log(dr.lineOf({ state: "idle", reason: "listening", runners: [{ managed: true, state: "listening" }, { managed: false, state: "listening" }] }));
console.log(dr.WATCHED_LINE);`)
	want := "Draining: 1 job running\nIdle now · stop 1 listening runner\nRunners this agent only watches keep running."
	if out != want {
		t.Fatalf("got %q, want %q", out, want)
	}
}

// #122 review: drained while a watched runner is mid-job is not safe to
// reboot, and no line tells the operator to stop a launcher.
func TestDrainObservedJobsLine(t *testing.T) {
	t.Parallel()
	out := runDrainJS(t, `
const d = { state: "drained", observed_jobs: 2 };
console.log(dr.lineOf(d) + "|" + dr.safeToReboot(d));
console.log(dr.lineOf({ state: "drained", observed_jobs: 1 }));
console.log(String(dr.safeToReboot({ state: "drained" })));
console.log(dr.lineOf({ state: "idle", reason: "launcher" }));`)
	want := "Drained · 2 runners this agent only watches are running a job; a reboot would interrupt them|false\n" +
		"Drained · 1 runner this agent only watches is running a job; a reboot would interrupt it\n" +
		"true\n" +
		"Idle now · a runner launcher with no known runner is still running"
	if out != want {
		t.Fatalf("got %q, want %q", out, want)
	}
}
