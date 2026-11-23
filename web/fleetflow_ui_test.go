package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The words of "Run this repo on my fleet" (SPEC.md §3.5): eligibility
// reasons, trust lines, per-machine order states, the repo status line, the
// runs-on before/after, the token link's parameters and the checklist.
func TestFleetFlowWords(t *testing.T) {
	dir := t.TempDir()
	dom := filepath.Join(dir, "dom.mjs")
	if err := os.WriteFile(dom, []byte(`globalThis.GH_STATE = "connected";`+"\n"+fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
const f = await import("./js/fleetflow.js");
const now = Date.parse("2026-01-02T12:00:00Z");
const out = [];
out.push(f.reasonText({ reason: "provision_off" }));
out.push(f.reasonText({ reason: "root" }));
out.push(f.reasonText({ reason: "in_progress" }));
out.push(f.trustText({ trust_warning: "same_owner", other_repos: ["acme/api"] }));
out.push(f.trustText({ trust_warning: "other_owner", other_repos: ["other-org/site"] }));
out.push(f.orderText({ state: "waiting", count: 2, expires_at: new Date(now + 52 * 60e3).toISOString() }, now));
out.push(f.orderText({ state: "creating", count: 2 }));
out.push(f.orderText({ state: "registered", count: 2, runner_names: ["build-1-3f2a", "build-1-9c01"] }));
out.push(f.orderText({ state: "failed", count: 1, error: "could not create runners: digest mismatch" }));
out.push(f.statusText({ runners: [
  { machine_id: "a", status: "online" }, { machine_id: "a", status: "online" }, { machine_id: "b", status: "offline" }],
  last_fleet_job_at: new Date(now - 120e3).toISOString() }, now));
out.push(f.statusText({ runners: [] }) || "none");
const ba = f.beforeAfter({ labels: ["ubuntu-latest"] }, ["[self-hosted, agentsmith]"]);
out.push(ba.before + " => " + ba.after);
out.push(f.firstJobText({ machine: "build-1", name: "test", duration_s: 42 }));
out.push(f.allowCommand("acme/web"));
out.push(f.setupSteps({ github: true, machine: true, runners: false, job: false, provision_allowed: false }).map(s => (s.done ? "x " : "- ") + s.text + (s.hint ? " (" + s.hint + ")" : "")).join("; "));
console.log(out.join("\n"));
const u = new URL(f.tokenLink("acme/web"));
console.log([u.pathname, u.searchParams.get("name"), u.searchParams.get("target_name"), u.searchParams.get("expires_in"), u.searchParams.get("administration")].join(" "));
console.log(new URL(f.tokenLink("acme/a-very-long-repository-name-for-tests", true)).searchParams.get("name").length, new URL(f.tokenLink("acme/web", true)).searchParams.get("expires_in"));
process.exit(0);`)
	want := strings.Join([]string{
		"Provisioning not enabled here",
		"Agent runs as root, so it only watches runners",
		"A request is already in progress",
		"Also runs jobs for acme/api: jobs of either repo can reach the other's runners",
		"This machine runs jobs for other-org/site. Jobs from either can reach the other's runners and secrets.",
		"Waiting for the machine (expires in 52 min)",
		"Creating 2 runners: downloading",
		"Registered build-1-3f2a, build-1-9c01",
		"Failed: could not create runners: digest mismatch",
		"3 runners on 2 machines · 2 online · last fleet job 2m ago",
		"none",
		"runs-on: ubuntu-latest => runs-on: [self-hosted, agentsmith]",
		"First job ran on build-1 · test · 42s",
		"sudo agentsmith agent provision allow acme/web",
		"x Connect GitHub; x Add a machine; - Add runners to a repo (first allow provisioning on a machine); - Run a job (commit a workflow with runs-on: [self-hosted, agentsmith])",
		"/settings/personal-access-tokens/new agentsmith acme/web acme 1 write",
		"40 30",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// A repo with fleet runners that turned public, runs fork-PR workflows or
// could not be checked is an Overview attention row with a drain offer for
// the machines not already draining (SPEC.md §3.5 "Limits").
func TestExposureRows(t *testing.T) {
	dir := t.TempDir()
	dom := filepath.Join(dir, "dom.mjs")
	if err := os.WriteFile(dom, []byte(`globalThis.GH_STATE = "connected";`+"\n"+fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
const f = await import("./js/fleetflow.js");
const rows = f.exposureItems([
  { repo: "acme/web", state: "public", machines: [{ id: "a", name: "build-1" }, { id: "b", name: "build-2", draining: true }] },
  { repo: "acme/api", state: "fork_pr", machines: [{ id: "b", name: "build-2", draining: true }] },
  { repo: "acme/ops", state: "unknown", machines: [{ id: "c", name: "build-3" }] },
]);
console.log(rows.map(r => [r.kind, r.what, r.meta, r.action ? r.action.textContent : "no action"].join(" | ")).join("\n"));
process.exit(0);`)
	want := strings.Join([]string{
		"fail | acme/web is public: any fork's pull request can run on its fleet runners | On build-1, build-2 (draining) | Drain these machines",
		"fail | acme/api runs fork pull request workflows: fork code can run on its fleet runners | On build-2 (draining) | no action",
		"warn | Can't confirm acme/ops is still private with fork PR workflows off | On build-3 | Drain these machines",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
