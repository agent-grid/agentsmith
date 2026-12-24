package server

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
)

// waitGroup is the waiting group with labels, or fails.
func waitGroup(t *testing.T, e *testEnv, labels ...string) api.WaitingGroup {
	t.Helper()
	ov := decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
	for _, g := range ov.Waiting.Groups {
		if slices.Equal(g.Labels, labels) {
			return g
		}
	}
	t.Fatalf("no group %v in %+v", labels, ov.Waiting.Groups)
	return api.WaitingGroup{}
}

// #274: two acme/web jobs wait for [self-hosted, gpu]. The only runner with
// gpu is build-1's org runner (acme), busy; GitHub's repo runner lists never
// include it and the agent reports no labels for an observed runner, so its
// labels come from the runner group membership. win-1 has a Windows service
// runner whose flattened scope resolves to acme/web, and a legacy one whose
// flattened scope resolves to nothing.
type orgBusyFixture struct {
	e                 *testEnv
	build, other, win api.EnrollResponse
}

func newOrgBusyFixture(t *testing.T, withInventory bool) *orgBusyFixture {
	t.Helper()
	e := newTestEnv(t)
	e.freeze()
	e.watch("acme/web")
	f := &orgBusyFixture{e: e, build: e.mustEnroll(), other: e.mustEnroll(), win: e.mustEnroll()}
	e.login()
	now := e.now()
	beat := func(er api.EnrollResponse, name, goos string, runners ...api.RunnerState) {
		t.Helper()
		if _, err := e.st.DB.Exec(`UPDATE machines SET display_name = ? WHERE id = ?`, name, er.MachineID); err != nil {
			t.Fatal(err)
		}
		h := testHost(name)
		h.OS, h.Arch, h.Cores, h.MemTotal = goos, "amd64", 8, 16<<30
		sample := api.Sample{T: now.Add(-5 * time.Second), CPUPct: 5, MemUsed: 4 << 30, DiskTotal: 500 << 30, DiskUsed: 100 << 30}
		if code, out := e.heartbeat(er.AgentToken, api.Heartbeat{SentAt: now, Host: h, RunnersOK: true, Runners: runners, Samples: []api.Sample{sample}}); code != http.StatusOK {
			t.Fatalf("heartbeat: %d %s", code, out)
		}
	}
	beat(f.build, "build-1", "linux",
		api.RunnerState{RootHash: "b00000000001", Name: "build-1-gpu", Scope: "acme", Listener: true, Busy: true})
	beat(f.other, "build-2", "linux",
		api.RunnerState{RootHash: "c00000000001", Name: "build-2-a", Scope: "acme/web", Managed: true, Listener: true},
		api.RunnerState{RootHash: "c00000000002", Name: "build-2-b", Scope: "acme/web", Managed: true, Listener: true})
	beat(f.win, "win-1", "windows",
		api.RunnerState{RootHash: "d00000000001", Name: "win-1-a", IdentitySource: "service", ServiceScopeHint: "acme-web", Listener: true},
		api.RunnerState{RootHash: "d00000000002", Name: "win-1-b", Scope: "zeta-tools", Listener: true})
	if withInventory {
		if err := e.st.SaveRunnerGroups(t.Context(), "acme", store.RunnerGroupSnapshot{AttemptAt: now, Watched: []string{"acme/web"},
			LastOK: true, Verified: true, Groups: []store.RunnerGroup{{ID: 7, Name: "gpu", Repos: []string{"acme/web"},
				Members: map[int64][]string{101: {"self-hosted", "Linux", "X64", "gpu"}}, Names: map[int64]string{101: "build-1-gpu"}}}}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 2 {
		if _, err := e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, created_at, labels_json, synced_at)
			VALUES (?, 1, 'acme/web', 'CI', 'gpu-test', 'queued', ?, '["self-hosted","gpu"]', ?)`,
			700+i, now.Add(-time.Duration(15-i)*time.Minute).Unix(), now.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	connectGitHub(t, e.st)
	status, err := e.st.JobGitHubStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	status.Configured, status.LastSuccessAt = true, &now
	if err := e.st.PutState(t.Context(), "github_status", status); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestWaitingBusyOrgRunnerLabelsFromGroups(t *testing.T) {
	f := newOrgBusyFixture(t, true)
	ov := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
	if len(ov.Waiting.Groups) != 1 {
		t.Fatalf("groups: %+v", ov.Waiting.Groups)
	}
	g := ov.Waiting.Groups[0]
	if g.Cause != api.WaitingOrgOnly || g.Possible != 1 || g.Eligible != 0 || len(g.Matching) != 0 {
		t.Fatalf("group: cause %q possible %d eligible %d matching %+v", g.Cause, g.Possible, g.Eligible, g.Matching)
	}
	if len(g.PossibleMatching) != 1 || g.PossibleMatching[0].MachineID != f.build.MachineID || g.PossibleMatching[0].Machine != "build-1" ||
		g.PossibleMatching[0].Runners != 1 || g.PossibleMatching[0].Busy != 1 {
		t.Fatalf("possible matching: %+v", g.PossibleMatching)
	}
	// A flattened scope is never shown as a registration: neither hint is
	// confirmed by GitHub's runner list, so both registrations are unknown.
	type row struct{ reason, os, scope, missing, lacks string }
	var got []row
	for _, it := range g.Idle {
		got = append(got, row{it.Reason, it.OS, it.Scope, join(it.Missing), join(it.Lacks)})
		if it.Scope == "acme-web" || it.Scope == "zeta-tools" {
			t.Fatalf("flattened scope shown as a registration: %+v", it)
		}
	}
	want := []row{{"missing_labels", "Linux", "", "gpu", ""}, {"other_repo", "Windows", "", "", ""}}
	if !slices.Equal(got, want) {
		t.Fatalf("idle:\n got %+v\nwant %+v", got, want)
	}

	ms := decode[api.List[api.Machine]](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/machines", nil))
	for _, m := range ms.Items {
		if m.ID == f.build.MachineID && (m.Waiting == nil || m.Waiting.PossibleRunners != 1 || m.Waiting.PossibleBusy != 1 || m.Waiting.MatchRunners != 0) {
			t.Fatalf("build-1 waiting: %+v", m.Waiting)
		}
	}

	// Routing: the org runner is a possible match on build-1.
	rt := decode[api.Routing](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/repos/acme/web/routing", nil))
	if len(rt.Items) != 1 || rt.Items[0].PossibleRunners != 1 || rt.Items[0].EligibleRunners != 0 {
		t.Fatalf("routing: %+v", rt.Items)
	}

	// MCP: the same cause, and the machine as a possible match.
	att, err := f.e.srv.attention(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var item *mcp.AttentionItem
	for i := range att.Items {
		if att.Items[i].Kind == mcp.KindQueueRising && att.Items[i].Evidence.WaitS != nil {
			item = &att.Items[i]
		}
	}
	if item == nil || item.Evidence.Cause != api.WaitingOrgOnly || len(item.Evidence.Matching) != 0 ||
		len(item.Evidence.PossibleMatching) != 1 || item.Evidence.PossibleMatching[0].MachineID != f.build.MachineID || item.Evidence.PossibleMatching[0].Busy != 1 {
		raw, _ := json.Marshal(item)
		t.Fatalf("attention item: %s", raw)
	}
}

// Without a group inventory the org runner's labels are not known: possible,
// never matched against guessed ones (#501).
func TestWaitingOrgRunnerWithoutInventory(t *testing.T) {
	f := newOrgBusyFixture(t, false)
	ov := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
	g := ov.Waiting.Groups[0]
	if g.Cause != api.WaitingRunnerLabels || g.Eligible != 0 || g.Possible != 1 || g.PossibleLabelsUnknown != 1 || len(g.PossibleMatching) != 1 || g.PossibleMatching[0].LabelsUnknown != 1 {
		t.Fatalf("group: %+v", g)
	}
}

// The name match follows SPEC.md §7.3: a second fleet runner without an id
// with the same owner and name makes it ambiguous, so neither gets the
// group's labels, and both stay possible.
func TestWaitingOrgRunnerAmbiguousName(t *testing.T) {
	f := newOrgBusyFixture(t, true)
	dup := f.e.mustEnroll()
	h := testHost("build-3")
	h.OS, h.Arch = "linux", "amd64"
	if code, out := f.e.heartbeat(dup.AgentToken, api.Heartbeat{SentAt: f.e.now(), Host: h, RunnersOK: true,
		Runners: []api.RunnerState{{RootHash: "e00000000001", Name: "build-1-gpu", Scope: "acme", Listener: true}}}); code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, out)
	}
	ov := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
	if g := ov.Waiting.Groups[0]; g.Cause != api.WaitingRunnerLabels || g.Eligible != 0 || g.Possible != 2 || g.PossibleLabelsUnknown != 2 {
		t.Fatalf("group: %+v", g)
	}
}

// Review of #275: a Windows service hint is a guess. It makes a runner
// certain (eligible) only when GitHub's runner list for the repo names it,
// as on the Runner labels page; otherwise the registration is unknown.
func TestWaitingServiceHintNeedsGitHubConfirmation(t *testing.T) {
	f := newOrgBusyFixture(t, true)
	now := f.e.now()
	if _, err := f.e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, created_at, labels_json, synced_at)
		VALUES (790, 1, 'acme/web', 'CI', 'win', 'queued', ?, '["self-hosted","Windows"]', ?)`, now.Add(-5*time.Minute).Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}
	if g := waitGroup(t, f.e, "self-hosted", "Windows"); g.Eligible != 0 || g.Cause != api.WaitingNoMatch {
		t.Fatalf("unconfirmed hint: eligible %d cause %q", g.Eligible, g.Cause)
	}
	if _, err := f.e.st.DB.Exec(`INSERT INTO gh_runners (repo, id, name, os, status, busy, labels_json, seen_at)
		VALUES ('acme/web', 301, 'win-1-a', 'windows', 'online', 0, '["self-hosted","Windows","X64"]', ?)`, now.Unix()); err != nil {
		t.Fatal(err)
	}
	if g := waitGroup(t, f.e, "self-hosted", "Windows"); g.Eligible != 1 || g.Cause != api.WaitingIdleMatch {
		t.Fatalf("confirmed hint: eligible %d cause %q", g.Eligible, g.Cause)
	}
}

// Review of #275: an unreadable GitHub App record makes the group
// inventory fail; the fleet pages carry on, its org runners' labels unknown.
func TestWaitingFleetPagesSurviveBrokenAppRecord(t *testing.T) {
	f := newOrgBusyFixture(t, true)
	if err := f.e.st.PutSecret(t.Context(), store.SecretGitHubApp, "{not json"); err != nil {
		t.Fatal(err)
	}
	ms := decode[api.List[api.Machine]](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/machines", nil))
	f.e.mustStatus(http.StatusOK, "GET", "/api/ui/repos/acme/web/routing", nil)
	for _, m := range ms.Items {
		if m.ID == f.other.MachineID && (m.Waiting == nil || len(m.Waiting.Idle) != 1 || m.Waiting.Idle[0].Reason != "missing_labels") {
			t.Fatalf("build-2 waiting: %+v", m.Waiting)
		}
	}
	// The Overview's GitHub status reads the credential itself (as on main);
	// its waiting picture does not fail.
	pic, err := f.e.srv.waitingPicture(t.Context(), f.e.now())
	if err != nil || len(pic.now.Groups) != 1 || pic.now.Groups[0].Cause != api.WaitingRunnerLabels || len(pic.now.Groups[0].Idle) == 0 {
		t.Fatalf("waiting explanation: %v %+v", err, pic.now.Groups)
	}
}

// Review round 2 on #275: routing uses the store's hint resolution, not a
// weaker one. Two Windows machines reporting the same hinted name, or a
// GitHub row 30 days old, give no certain runner.
func TestWaitingServiceHintStrictResolution(t *testing.T) {
	f := newOrgBusyFixture(t, true)
	now := f.e.now()
	if _, err := f.e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, created_at, labels_json, synced_at)
		VALUES (790, 1, 'acme/web', 'CI', 'win', 'queued', ?, '["self-hosted","Windows"]', ?)`, now.Add(-5*time.Minute).Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}
	ghRow := func(seen time.Time) {
		t.Helper()
		if _, err := f.e.st.DB.Exec(`INSERT OR REPLACE INTO gh_runners (repo, id, name, os, status, busy, labels_json, seen_at)
			VALUES ('acme/web', 301, 'win-1-a', 'windows', 'online', 0, '["self-hosted","Windows","X64"]', ?)`, seen.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	certain := func() int { t.Helper(); return waitGroup(t, f.e, "self-hosted", "Windows").Eligible }

	ghRow(now.Add(-30 * 24 * time.Hour))
	if n := certain(); n != 0 {
		t.Fatalf("stale GitHub row: %d certain", n)
	}
	// A second Windows machine reports the same hinted name.
	twin := f.e.mustEnroll()
	h := testHost("win-2")
	h.OS, h.Arch = "windows", "amd64"
	if code, out := f.e.heartbeat(twin.AgentToken, api.Heartbeat{SentAt: now, Host: h, RunnersOK: true, Runners: []api.RunnerState{
		{RootHash: "f00000000001", Name: "win-1-a", IdentitySource: "service", ServiceScopeHint: "acme-web", Listener: true}}}); code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, out)
	}
	if n := certain(); n != 0 {
		t.Fatalf("two machines, stale row: %d certain", n)
	}
	ghRow(now)
	if n := certain(); n != 0 {
		t.Fatalf("two machines, fresh row: %d certain", n)
	}
}
