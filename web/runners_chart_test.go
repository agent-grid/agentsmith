package web

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

// runChartsJS runs a script against static/js/charts.js under Node
// (see testutil.NodePath for a machine without it).
func runChartsJS(t *testing.T, body string) string {
	t.Helper()
	return runJS(t, `import * as ch from "./js/charts.js";`+"\n"+body)
}

// runJS runs an ES module script beside a copy of static/js under Node.
func runJS(t *testing.T, src string) string {
	t.Helper()
	node := testutil.NodePath(t)
	dir := t.TempDir()
	copyTestJS(t, dir)
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"type": "module"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "check.mjs")
	if err := os.WriteFile(script, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := nodeCommand(node, script).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// copyTestJS keeps the mock's timer turn while dropping its simulated network
// latency. Only the Node test's copy is changed.
func copyTestJS(t *testing.T, dir string) {
	t.Helper()
	js := filepath.Join(dir, "js")
	if err := os.CopyFS(js, os.DirFS("static/js")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(js, "mock.js")
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const delay = "await sleep(90 + Math.random() * 140);"
	if strings.Count(string(src), delay) != 1 {
		t.Fatal("mock.js: expected exactly one simulated request delay")
	}
	fast := strings.Replace(string(src), delay, "await sleep(0);", 1)
	if err := os.WriteFile(path, []byte(fast), 0o600); err != nil {
		t.Fatal(err)
	}
}

// nodeCommand runs script in one fixed time zone, so clock times read the
// same on every machine (Pacific time, "PT"), with plain output whatever the
// terminal asks for: no ANSI colours.
func nodeCommand(node, script string) *exec.Cmd {
	cmd := exec.Command(node, script)
	cmd.Env = append(os.Environ(), "TZ=America/Los_Angeles", "NO_COLOR=1", "FORCE_COLOR=0")
	return cmd
}

// The y axis is in whole runners and tops out at the fleet's runner count.
func TestRunnersChartWholeTicks(t *testing.T) {
	t.Parallel()
	got := runChartsJS(t, `for (const m of [0, 1, 2.5, 3, 6, 7, 9, 10, 13, 24]) console.log(String(m) + " " + ch.wholeTicks(m).join(","));`)
	want := strings.Join([]string{
		"0 0,1", "1 0,1", "2.5 0,1,2,3", "3 0,1,2,3", "6 0,1,2,3,4,5,6",
		"7 0,2,4,7", "9 0,3,6,9", "10 0,2,4,6,8,10", "13 0,3,6,9,13", "24 0,6,12,18,24",
	}, "\n")
	if got != want {
		t.Fatalf("ticks\n%s\nwant\n%s", got, want)
	}
}

// Busy % counts only buckets with data; null buckets are no data, never
// idle. Peak is the highest busy average rounded up.
func TestRunnersChartSummary(t *testing.T) {
	t.Parallel()
	got := runChartsJS(t, `
const p = (on, busy) => ({ t: "2026-01-01T00:00:00Z", online_runners: on, busy_runners: busy });
const cases = {
  // 4 buckets with data, 1 busy, 2 offline: 25%, not 1 in 6.
  gaps: [p(2, 0), p(2, 1.4), p(null, null), p(null, null), p(2, 0), p(2, 0)],
  // A machine added mid-window: no data before it, then busy throughout.
  added: [p(null, null), p(null, null), p(1, 1), p(1, 1)],
  // A sampled idle fleet is 0%, not no data.
  idle: [p(3, 0), p(3, 0)],
  // Nothing sampled: busy % is unknown, never 0.
  none: [p(null, null), p(null, null)],
  // An exact average of 2 stays 2; a tiny busy average still counts.
  exact: [p(3, 2), p(3, 0.01)],
};
for (const [k, pts] of Object.entries(cases)) {
  const s = ch.runnerSummary(pts, 300);
  console.log([k, s.buckets, s.busyPct, s.peak, s.maxOnline, s.noDataS].map(String).join(" "));
}`)
	want := strings.Join([]string{
		"gaps 4 25 2 2 600",
		"added 2 100 1 1 600",
		"idle 2 0 0 3 0",
		"none 0 null 0 0 600",
		"exact 2 100 2 3 0",
	}, "\n")
	if got != want {
		t.Fatalf("summary\n%s\nwant\n%s", got, want)
	}
}

// ?mock=1 follows the production aggregator: a fully drained fleet has no
// eligible runner samples, so those buckets are null, while CPU (host
// telemetry, which drains do not clip) stays.
func TestMockDrainedFleetRunnerSeriesIsNull(t *testing.T) {
	t.Parallel()
	got := runJS(t, `
const store = new Map();
globalThis.sessionStorage = { getItem: k => (store.has(k) ? store.get(k) : null), setItem: (k, v) => store.set(k, String(v)) };
globalThis.location = { search: "" };
const { handle } = await import("./js/mock.js");
await handle("POST", "/api/ui/login", { password: "x" }, "");
const before = await handle("GET", "/api/ui/overview?window=24h", null, "");
const list = await handle("GET", "/api/ui/machines", null, "");
for (const m of list.items) await handle("PUT", "/api/ui/machines/" + m.id + "/drain", { until: "undrain" }, "");
const real = Date.now;
Date.now = () => real() + 2 * 3600 * 1000;
const after = await handle("GET", "/api/ui/overview?window=24h", null, "");
const tail = after.timeseries.slice(-12);
const nulls = tail.filter(p => p.online_runners === null && p.busy_runners === null).length;
const cpu = tail.filter(p => typeof p.cpu_pct === "number").length;
const sampledBefore = before.timeseries.slice(-12).filter(p => typeof p.busy_runners === "number").length;
console.log([sampledBefore, nulls, cpu].join(" "));`)
	if got != "12 12 12" {
		t.Fatalf("sampled before, null after, cpu after = %q, want \"12 12 12\"", got)
	}
}

// Drained, then undrained: the past drained buckets stay null. Undrain
// closes the interval; it does not rewrite history.
func TestMockUndrainKeepsPastDrainNull(t *testing.T) {
	t.Parallel()
	got := runJS(t, `
const store = new Map();
globalThis.sessionStorage = { getItem: k => (store.has(k) ? store.get(k) : null), setItem: (k, v) => store.set(k, String(v)) };
globalThis.location = { search: "" };
const { handle } = await import("./js/mock.js");
await handle("POST", "/api/ui/login", { password: "x" }, "");
const list = await handle("GET", "/api/ui/machines", null, "");
for (const m of list.items) await handle("PUT", "/api/ui/machines/" + m.id + "/drain", { until: "undrain" }, "");
const real = Date.now;
let shift = 2 * 3600 * 1000;
Date.now = () => real() + shift;
const nulls = s => s.timeseries.slice(-24, -12).filter(p => p.online_runners === null && p.busy_runners === null).length;
const drained = await handle("GET", "/api/ui/overview?window=24h", null, "");
for (const m of list.items) await handle("DELETE", "/api/ui/machines/" + m.id + "/drain", null, "");
shift += 3600 * 1000;
const after = await handle("GET", "/api/ui/overview?window=24h", null, "");
// The same past hour, an hour later in the window: still no data.
const past = after.timeseries.slice(-36, -24).filter(p => p.online_runners === null && p.busy_runners === null).length;
const recent = after.timeseries.slice(-6).filter(p => typeof p.busy_runners === "number").length;
console.log([nulls(drained), past, recent].join(" "));`)
	if got != "12 12 6" {
		t.Fatalf("drained null, past null after undrain, recent sampled = %q, want \"12 12 6\"", got)
	}
}

// The Runners chart draws when jobs ran outside the fleet even without any
// fleet telemetry: a dashboard with only provider jobs still sees them.
func TestRunnersChartHasDataOutsideOnly(t *testing.T) {
	t.Parallel()
	got := runChartsJS(t, `
const empty = [{ t: "x", busy_runners: null, online_runners: null, cpu_pct: null, outside_busy_runners: 0 }];
const outside = [{ t: "x", busy_runners: null, online_runners: null, cpu_pct: null, outside_busy_runners: 1 }];
const fleet = [{ t: "x", busy_runners: 0, online_runners: 2, cpu_pct: 5, outside_busy_runners: null }];
console.log([ch.runnerChartHasData(empty), ch.runnerChartHasData(outside), ch.runnerChartHasData(fleet), ch.runnerChartHasData(null)].join(","));`)
	if got != "false,true,true,false" {
		t.Fatalf("runnerChartHasData = %s", got)
	}
}

// Overview names the biggest providers outside the fleet: the stat card's
// "mostly Blacksmith" and the Runners chart legend.
func TestOutsideProviderNames(t *testing.T) {
	t.Parallel()
	got := runJS(t, `const p = await import("./js/providers.js");
const u = [{ provider: "github", name: "GitHub-hosted", minutes: 40 }, { provider: "blacksmith", name: "Blacksmith", minutes: 120 },
  { provider: "depot", name: "Depot", minutes: 40 }, { provider: "other", name: "Other", minutes: 0 }];
const own = { provider: "own-no-agent", name: "Your runners without an agent", minutes: 500 };
console.log([p.topProviderName(u), p.outsideLabel(u), p.outsideLabel(u.slice(1, 2)), p.outsideLabel([]), p.topProviderName(null) || "-",
  p.outsideLabel([own]), p.outsideLabel([own, ...u]), p.topProviderName([own]) || "-"].join(" | "));`)
	want := "Blacksmith | Other runners (Blacksmith, GitHub-hosted, …) | Other runners (Blacksmith) | Runners without an agent | -" +
		" | Your runners without an agent | Runners without an agent (yours, Blacksmith, …) | -"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
