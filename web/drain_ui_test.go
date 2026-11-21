package web

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runDrainJS runs a script against static/js/drain.js under Node, and skips
// where Node is not installed. The UI has no browser test runner; these are
// the drain rules that decide what "safe to reboot" looks like.
func runDrainJS(t *testing.T, body string) string {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	abs, err := filepath.Abs("static/js/drain.js")
	if err != nil {
		t.Fatal(err)
	}
	script := "import * as dr from " + `"file://` + filepath.ToSlash(abs) + `";` + "\n" + body
	out, err := exec.Command(node, "--input-type=module", "-e", script).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// Round 2, finding 5: Overview's own response is the authority. A stale
// summary stays stale, with its own "last known" label, even when the
// parallel Machines response captured a fresh drained a moment earlier.
func TestOverviewDrainRowUsesOnlyItsOwnSummary(t *testing.T) {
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
	out := runDrainJS(t, `console.log(dr.lineOf({state: "idle", reason: "launcher", runners: []}));`)
	if out != "Idle now · stop this launcher" {
		t.Fatalf("launcher line %q", out)
	}
}
