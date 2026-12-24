package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// noAgentFixture (#561): one acme/web job has waited 20 minutes for
// [self-hosted, linux, size-s]. build-1's four runners with these labels are
// busy, and so are the three VMs that registered in the same runner group and
// have no agent; a fourth VM is offline.
type noAgentFixture struct {
	e     *testEnv
	build api.EnrollResponse
	vms   map[int64]store.RunnerState
}

var sizeS = []string{"self-hosted", "Linux", "X64", "size-s"}

func newNoAgentFixture(t *testing.T) *noAgentFixture {
	t.Helper()
	e := newTestEnv(t)
	e.freeze()
	e.watch("acme/web")
	f := &noAgentFixture{e: e, build: e.mustEnroll(), vms: map[int64]store.RunnerState{
		201: {OS: "Linux", Online: true, Busy: true}, 202: {OS: "Linux", Online: true, Busy: true},
		203: {OS: "Linux", Online: true, Busy: true}, 204: {OS: "Linux"}}}
	e.login()
	f.beat(t,
		api.RunnerState{RootHash: "a00000000001", Name: "build-1-a", GitHubRunnerID: 101, Scope: "acme", Listener: true, Busy: true},
		api.RunnerState{RootHash: "a00000000002", Name: "build-1-b", GitHubRunnerID: 102, Scope: "acme", Listener: true, Busy: true},
		// Its agent reports no GitHub runner id: matched by name.
		api.RunnerState{RootHash: "a00000000003", Name: "build-1-c", Scope: "acme", Listener: true, Busy: true},
		api.RunnerState{RootHash: "a00000000004", Name: "build-1-d", Scope: "acme", Listener: true, Busy: true})
	now := e.now()
	if _, err := e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, created_at, labels_json, synced_at)
		VALUES (700, 1, 'acme/web', 'CI', 'test', 'queued', ?, '["self-hosted","linux","size-s"]', ?)`, now.Add(-20*time.Minute).Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}
	connectGitHub(t, e.st)
	f.sync(t, func(g *api.GitHubStatus) { g.Configured, g.LastSuccessAt = true, &now })
	if err := e.st.PutSecret(t.Context(), store.SecretGitHubToken, "asa_TESTPOLL"); err != nil {
		t.Fatal(err)
	}
	f.listRepo(t, now)
	f.groups(t, now)
	return f
}

func (f *noAgentFixture) beat(t *testing.T, runners ...api.RunnerState) {
	t.Helper()
	h := testHost("build-1")
	h.OS, h.Arch = "linux", "amd64"
	if code, out := f.e.heartbeat(f.build.AgentToken, api.Heartbeat{SentAt: f.e.now(), Host: h, RunnersOK: true, Runners: runners}); code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, out)
	}
}

func (f *noAgentFixture) sync(t *testing.T, change func(*api.GitHubStatus)) {
	t.Helper()
	status, err := f.e.st.JobGitHubStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	change(&status)
	if err := f.e.st.PutState(t.Context(), "github_status", status); err != nil {
		t.Fatal(err)
	}
}

// groups stores acme's runner group as a poll at would have read it.
func (f *noAgentFixture) groups(t *testing.T, at time.Time) {
	t.Helper()
	g := store.RunnerGroup{ID: 7, Name: "ci", Repos: []string{"acme/web"}, Members: map[int64][]string{}, Names: map[int64]string{}, States: map[int64]store.RunnerState{}}
	for i, n := range []string{"a", "b", "c", "d"} {
		id := int64(101 + i)
		g.Members[id], g.Names[id], g.States[id] = sizeS, "build-1-"+n, store.RunnerState{OS: "Linux", Online: true, Busy: true}
	}
	for id, st := range f.vms {
		g.Members[id], g.Names[id], g.States[id] = sizeS, fmt.Sprint("vm-", id), st
	}
	// The store never replaces a snapshot with an older one.
	if _, err := f.e.st.DB.Exec(`DELETE FROM github_runner_groups`); err != nil {
		t.Fatal(err)
	}
	if err := f.e.st.SaveRunnerGroups(t.Context(), "acme", store.RunnerGroupSnapshot{AttemptAt: at, Credential: budgetKey("asa_TESTPOLL"),
		Watched: []string{"acme/web"}, LastOK: true, Groups: []store.RunnerGroup{g}}); err != nil {
		t.Fatal(err)
	}
}

// listRepo stores acme/web's runner list, read at, with these online runners:
// "id name busy labels".
func (f *noAgentFixture) listRepo(t *testing.T, at time.Time, runners ...string) {
	t.Helper()
	if err := f.e.st.PutState(t.Context(), runnerPollStatusKey+"acme/web", runnerPollStatus{CheckedAt: at}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.st.DB.Exec(`DELETE FROM gh_runners`); err != nil {
		t.Fatal(err)
	}
	for _, r := range runners {
		p := strings.Fields(r)
		labels, _ := json.Marshal(strings.Split(p[3], ","))
		if _, err := f.e.st.DB.Exec(`INSERT INTO gh_runners (repo, id, name, os, status, busy, labels_json, seen_at)
			VALUES ('acme/web', ?, ?, 'Linux', 'online', ?, ?, ?)`, p[0], p[1], p[2] == "busy", string(labels), at.Unix()); err != nil {
			t.Fatal(err)
		}
	}
}

func (f *noAgentFixture) overview(t *testing.T, q string) api.Overview {
	t.Helper()
	return decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h"+q, nil))
}

// line is a label set's row and its waiting group, agents' + without an agent.
func (f *noAgentFixture) line(t *testing.T) string {
	t.Helper()
	ov := f.overview(t, "")
	c, g := ov.Capability[0], ov.Waiting.Groups[0]
	return fmt.Sprintf("row %d+%d busy %d+%d idle +%d waiting %d+%d idle %d+%d unmatched %d-%d possible %d; group %s %d+%d busy %d+%d in %d",
		c.Runners, c.RunnersNoAgent, c.Busy, c.BusyNoAgent, c.IdleNoAgent, c.WaitingRunners, c.WaitingRunnersNoAgent, c.IdleCanTake, c.IdleCanTakeNoAgent,
		c.WaitingUnmatched, c.WaitingMatchedNoAgent, c.Possible, g.Cause, g.Eligible, g.EligibleNoAgent, g.EligibleBusy, g.EligibleBusyNoAgent, len(g.Matching))
}

func (f *noAgentFixture) check(t *testing.T, name, want string) {
	t.Helper()
	if got := f.line(t); got != want {
		t.Errorf("%s:\n got %s\nwant %s", name, got, want)
	}
}

// The incident of #561: 4 runners read "all busy" while 7 could take the jobs.
func TestRunnersWithoutAgentAreCounted(t *testing.T) {
	f := newNoAgentFixture(t)
	f.check(t, "all busy", "row 4+3 busy 4+3 idle +0 waiting 4+3 idle 0+0 unmatched 0-0 possible 0; group busy 4+3 busy 4+3 in 2")
	ov := f.overview(t, "")
	g, c := ov.Waiting.Groups[0], ov.Capability[0]
	want := api.WaitingMachine{NoAgent: true, Runners: 3, Busy: 3, Pressure: []string{}}
	if m := g.Matching[1]; m.MachineID != "" || m.Machine != "" || m.NoAgent != want.NoAgent || m.Runners != 3 || m.Busy != 3 || len(m.Pressure) != 0 || m.LoadPct != nil {
		t.Fatalf("matching without a machine: %+v", m)
	}
	for _, r := range []api.NoAgentRead{g.NoAgentRead, c.NoAgentRead} {
		if r.NoAgentAsOf == nil || !r.NoAgentAsOf.Equal(f.e.now()) || r.NoAgentStale || r.NoAgentUnknown != nil {
			t.Fatalf("read: %+v", r)
		}
	}
	// The fleet's own numbers stay the agents'.
	if ov.Runners.Total != 4 || ov.Waiting.IdleRunners != 0 {
		t.Fatalf("runners %+v, idle %d", ov.Runners, ov.Waiting.IdleRunners)
	}

	// One VM turns idle.
	f.vms[203] = store.RunnerState{OS: "Linux", Online: true}
	f.groups(t, f.e.now())
	f.check(t, "one idle", "row 4+3 busy 4+2 idle +1 waiting 4+3 idle 0+1 unmatched 0-0 possible 0; group idle_match 4+3 busy 4+2 in 2")

	// The machine reports nothing that matches: the job is not "no match".
	f.beat(t)
	f.vms = map[int64]store.RunnerState{201: {OS: "Linux", Online: true, Busy: true}}
	f.e.advance(time.Second)
	f.groups(t, f.e.now())
	// build-1's own four are now without an agent too: nothing reports them.
	f.check(t, "no agent at all", "row 0+5 busy 0+5 idle +0 waiting 0+5 idle 0+0 unmatched 1-1 possible 0; group busy 0+5 busy 0+5 in 1")

	// A runner filter selects agents' runners.
	if ov := f.overview(t, "&runner_labels=gpu"); ov.Waiting.Groups[0].EligibleNoAgent != 0 || len(ov.Waiting.Groups[0].Matching) != 0 {
		t.Fatalf("filtered: %+v", ov.Waiting.Groups[0])
	}
}

// A fleet runner is never counted a second time: matched by its GitHub runner
// id, then by its name, and also when its registration is not certain.
func TestFleetRunnerIsNeverCountedAsWithoutAgent(t *testing.T) {
	f := newNoAgentFixture(t)
	f.vms = nil
	f.groups(t, f.e.now())
	none := func(name string) {
		t.Helper()
		ov := f.overview(t, "")
		if c := ov.Capability[0]; c.RunnersNoAgent != 0 || c.NoAgentStale || c.NoAgentUnknown != nil {
			t.Errorf("%s: %d counted without an agent", name, c.RunnersNoAgent)
		}
	}
	none("id and name")
	all := func(change func(i int, r *api.RunnerState)) []api.RunnerState {
		var out []api.RunnerState
		for i, n := range []string{"a", "b", "c", "d"} {
			r := api.RunnerState{RootHash: fmt.Sprintf("a0000000000%d", i+1), Name: "build-1-" + n, Scope: "acme", Listener: true, Busy: true}
			change(i, &r)
			out = append(out, r)
		}
		return out
	}
	f.beat(t, all(func(i int, r *api.RunnerState) { r.GitHubRunnerID = int64(900 + i) })...)
	none("registered again: same name, an old id")
	f.beat(t, all(func(i int, r *api.RunnerState) { r.Scope = "" })...)
	none("registration not known")
	f.beat(t, all(func(i int, r *api.RunnerState) { r.Listener = false })...)
	none("listener down on the machine")
	f.beat(t, all(func(i int, r *api.RunnerState) { r.Name = strings.ToUpper(r.Name) })...)
	none("name in another case")

	// Repo-level runners: by id, by name; the same name in another repo is
	// another runner (#191).
	f.groups(t, f.e.now())
	f.beat(t, append(all(func(int, *api.RunnerState) {}),
		api.RunnerState{RootHash: "a00000000005", Name: "build-1-e", GitHubRunnerID: 301, Scope: "acme/web", Listener: true, Busy: true},
		api.RunnerState{RootHash: "a00000000006", Name: "build-1-f", Scope: "acme/web", Listener: true, Busy: true},
		api.RunnerState{RootHash: "a00000000007", Name: "build-1-g", Scope: "acme/api", Listener: true, Busy: true})...)
	l := strings.Join(sizeS, ",")
	f.listRepo(t, f.e.now(), "301 build-1-e busy "+l, "302 build-1-f busy "+l)
	f.check(t, "repo runners", "row 6+0 busy 6+0 idle +0 waiting 6+0 idle 0+0 unmatched 0-0 possible 0; group busy 6+0 busy 6+0 in 1")
	f.listRepo(t, f.e.now(), "301 build-1-e busy "+l, "302 build-1-f busy "+l, "303 build-1-g idle "+l, "304 vm-9 busy self-hosted,linux")
	f.check(t, "another repo's name", "row 6+1 busy 6+0 idle +1 waiting 6+1 idle 0+1 unmatched 0-0 possible 0; group idle_match 6+1 busy 6+0 in 2")
}

func TestAgentRunnerIs(t *testing.T) {
	for _, c := range []struct {
		a    agentRunner
		want bool
	}{
		{agentRunner{scope: "acme", id: 5, name: "vm-1", placed: 5}, true},
		{agentRunner{scope: "acme", name: "vm-1", placed: 6}, false}, // it is another listed runner
		{agentRunner{scope: "acme/web", id: 5, name: "vm-1", placed: 5}, false},
		{agentRunner{scope: "acme", id: 5}, true},
		{agentRunner{scope: "acme", id: 5, name: "build-1"}, false}, // ids alone can coincide (#186)
		{agentRunner{scope: "acme/web", name: "vm-1"}, true},        // may be registered to the org
		{agentRunner{name: "vm-1"}, true},
		{agentRunner{scope: "zeta", name: "vm-1"}, false},
		{agentRunner{scope: "acme", id: 6, name: "build-1"}, false},
	} {
		if got := c.a.is("acme", 5, "VM-1"); got != c.want {
			t.Errorf("%+v: %v", c.a, got)
		}
	}
	if !(agentRunner{scope: "acme-web", name: "vm-1"}).is("acme/web", 5, "vm-1") || (agentRunner{scope: "acme/api", name: "vm-1"}).is("acme/web", 5, "vm-1") {
		t.Error("a flattened scope may be the repo's; another repo's is not")
	}
}

// A list that can't be read is said, never shown as zero.
func TestRunnersWithoutAgentListNotRead(t *testing.T) {
	f := newNoAgentFixture(t)
	unknown := func(name, want string) {
		t.Helper()
		ov := f.overview(t, "")
		for _, r := range []api.NoAgentRead{ov.Capability[0].NoAgentRead, ov.Waiting.Groups[0].NoAgentRead} {
			var got []string
			for _, u := range r.NoAgentUnknown {
				got = append(got, u.Scope+" "+u.Reason)
			}
			if strings.Join(got, ", ") != want {
				t.Errorf("%s: %v, want %s", name, got, want)
			}
		}
	}
	unknown("read", "")
	if err := f.e.st.PutState(t.Context(), runnerPollStatusKey+"acme/web", runnerPollStatus{CheckedAt: f.e.now(), Error: "GitHub HTTP 403", Status: 403}); err != nil {
		t.Fatal(err)
	}
	unknown("refused", "acme/web list_refused")
	// Runner groups saved by an older version hold no state.
	if _, err := f.e.st.DB.Exec(`UPDATE github_runner_groups SET groups_json = json_remove(groups_json, '$[0].States')`); err != nil {
		t.Fatal(err)
	}
	unknown("no states", "acme list_not_read, acme/web list_refused")
	f.check(t, "not counted", "row 4+0 busy 4+0 idle +0 waiting 4+0 idle 0+0 unmatched 0-0 possible 0; group busy 4+0 busy 4+0 in 1")
	if _, err := f.e.st.DB.Exec(`DELETE FROM github_runner_groups; DELETE FROM state WHERE key LIKE 'github_runners_status/%'`); err != nil {
		t.Fatal(err)
	}
	unknown("never read", "acme groups_not_read, acme/web list_not_read")
	f.e.watch("acme/api")
	unknown("not watched", "acme/web repo_not_watched")

	sum := structured(t, callTool(t, f.e.srv, "fleet_summary", map[string]any{"window": "24h"}))
	row := sum["capability"].([]any)[0].(map[string]any)
	if u := row["no_agent_unknown"].([]any); len(u) != 1 || u[0].(map[string]any)["reason"] != "repo_not_watched" {
		t.Fatalf("MCP row: %v", row)
	}
}

// During a pause they stay counted, as last known.
func TestRunnersWithoutAgentStale(t *testing.T) {
	f := newNoAgentFixture(t)
	now := f.e.now()
	old := now.Add(-40 * time.Minute)
	f.listRepo(t, old, "304 vm-9 idle "+strings.Join(sizeS, ","))
	// Only that list is old: its count is last known, and says since when.
	c := f.overview(t, "").Capability[0]
	if c.RunnersNoAgent != 4 || !c.NoAgentStale || c.NoAgentAsOf == nil || !c.NoAgentAsOf.Equal(old) || c.Stale {
		t.Fatalf("one old list: %+v", c)
	}
	f.listRepo(t, now)
	f.groups(t, old)
	f.sync(t, func(g *api.GitHubStatus) { g.LastSuccessAt, g.PauseReason = &old, api.GitHubPauseReserve })
	if _, err := f.e.st.DB.Exec(`UPDATE jobs SET created_at = ?, synced_at = ?`, old.Add(-20*time.Minute).Unix(), old.Unix()); err != nil {
		t.Fatal(err)
	}
	ov := f.overview(t, "")
	g, c := ov.Waiting.Groups[0], ov.Capability[0]
	if !ov.GitHub.Stale || !g.Stale || !g.NoAgentStale || g.EligibleNoAgent != 3 || !c.NoAgentStale || c.RunnersNoAgent != 3 || !c.NoAgentAsOf.Equal(old) {
		t.Fatalf("paused: group %+v row %+v", g, c)
	}
}

// The dry run: an idle VM takes a job, and the VMs that exist leave less
// room under max_vms.
func TestBurstCountsRunnersWithoutAgent(t *testing.T) {
	f := newNoAgentFixture(t)
	now := f.e.now()
	for i := range 4 {
		if _, err := f.e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, created_at, labels_json, synced_at)
			VALUES (?, 1, 'acme/web', 'CI', 'test', 'queued', ?, '["self-hosted","linux","size-s"]', ?)`, 710+i, now.Add(-15*time.Minute).Unix(), now.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	set := burstDryRun()
	set.Pools[0].Labels, set.MaxVMs = sizeS, 6
	f.e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{Burst: &set})
	burst := func(name, want string) {
		t.Helper()
		b := f.overview(t, "").Burst
		if got := fmt.Sprintf("wanted %d unserved %d %q existing %d", b.Wanted, b.Unserved, b.Reason, b.ExistingNoAgent); got != want {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
	}
	burst("three busy VMs", `wanted 3 unserved 2 "max_vms" existing 3`)
	f.vms[202], f.vms[203] = store.RunnerState{Online: true}, store.RunnerState{Online: true}
	f.groups(t, now)
	burst("two of them idle", `wanted 3 unserved 0 "" existing 3`)
	set.MaxVMs = 2
	f.e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{Burst: &set})
	burst("more than the limit", `wanted 0 unserved 3 "max_vms" existing 3`)
	set.MaxVMs = 6
	// VMs of other labels are not the pool's.
	set.Pools[0].Labels = append(slices.Clone(sizeS), "big")
	f.e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{Burst: &set})
	burst("another pool", `wanted 3 unserved 0 "" existing 0`)
	// An old list may name VMs that are gone.
	set.Pools[0].Labels = sizeS
	f.e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{Burst: &set})
	f.groups(t, now.Add(-time.Hour))
	if b := f.overview(t, "").Burst; b.Wanted != 5 || b.ExistingNoAgent != 0 || !b.NoAgentStale || b.NoAgentAsOf == nil || !b.NoAgentAsOf.Equal(now.Add(-time.Hour)) {
		t.Errorf("old list: %+v", b)
	}
	// The recorded sample is the same decision.
	f.groups(t, now)
	if err := f.e.srv.recordQueueSample(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	samples, err := f.e.st.BurstSamples(t.Context(), now, now)
	if err != nil || len(samples) != 1 || samples[0].BurstWanted == nil || *samples[0].BurstWanted != 3 {
		t.Fatalf("sample: %+v, %v", samples, err)
	}
}

// what_needs_attention, fleet_summary and capacity: the group without a
// machine, the separate counts, and no item because such runners exist.
func TestMCPRunnersWithoutAgent(t *testing.T) {
	f := newNoAgentFixture(t)
	items := func() []mcp.AttentionItem {
		t.Helper()
		att, err := f.e.srv.attention(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return att.Items
	}
	with := items()
	i := slices.IndexFunc(with, func(it mcp.AttentionItem) bool { return it.Kind == mcp.KindQueueRising && it.Evidence.WaitS != nil })
	if i < 0 {
		t.Fatalf("no waiting item: %+v", with)
	}
	ev := with[i].Evidence
	if ev.Cause != api.WaitingBusy || len(ev.Matching) != 2 || ev.Matching[0].MachineID != f.build.MachineID || ev.Matching[0].NoAgent ||
		!ev.Matching[1].NoAgent || ev.Matching[1].MachineID != "" || ev.Matching[1].Runners != 3 || ev.Matching[1].Busy != 3 || ev.NoAgentAsOf == nil {
		t.Fatalf("evidence: %+v", ev)
	}
	sum := structured(t, callTool(t, f.e.srv, "fleet_summary", map[string]any{"window": "24h"}))
	row := sum["capability"].([]any)[0].(map[string]any)
	group := sum["waiting"].(map[string]any)["groups"].([]any)[0].(map[string]any)
	if got := fmt.Sprint(row["runners"], row["runners_no_agent"], row["busy_no_agent"], row["idle_no_agent"], group["eligible"], group["eligible_no_agent"], group["eligible_busy_no_agent"]); got != "4 3 3 <nil> 4 3 3" {
		t.Fatalf("fleet_summary: %s", got)
	}
	capa := structured(t, callTool(t, f.e.srv, "capacity", map[string]any{"window": "24h"}))
	for _, p := range []any{capa["fleet"], capa["pools"].([]any)[0]} {
		if p := p.(map[string]any); fmt.Sprint(p["runners_no_agent"], p["busy_no_agent"]) != "3 3" {
			t.Fatalf("capacity pool: %v", p)
		}
	}
	if capa["no_agent_as_of"] == nil {
		t.Fatalf("capacity: %v", capa)
	}
	structured(t, callTool(t, f.e.srv, "what_needs_attention", map[string]any{}))

	f.vms = nil
	f.groups(t, f.e.now())
	if without := items(); len(without) != len(with) {
		t.Fatalf("%d items with, %d without such runners", len(with), len(without))
	}
}

// One sync stores all this needs, from the lists it reads anyway.
func TestPollStoresRunnersWithoutAgent(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	paths := map[string]int{}
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths[r.URL.Path]++
		switch r.URL.Path {
		case "/repos/acme/web/actions/runs":
			fmt.Fprint(w, `{"total_count":0,"workflow_runs":[]}`)
		case "/repos/acme/web/actions/runners":
			fmt.Fprint(w, `{"total_count":1,"runners":[{"id":31,"name":"vm-31","os":"macOS","status":"online","busy":false,"labels":[{"name":"mac"}]}]}`)
		case "/repos/acme/web":
			fmt.Fprint(w, `{"id":100,"full_name":"acme/web","owner":{"type":"Organization"},"default_branch":"main"}`)
		case "/orgs/acme/actions/runner-groups":
			fmt.Fprint(w, `{"total_count":1,"runner_groups":[{"id":1,"name":"ci","inherited":false}]}`)
		case "/orgs/acme/actions/runner-groups/1/runners":
			fmt.Fprint(w, `{"total_count":2,"runners":[{"id":41,"name":"vm-41","os":"Linux","status":"online","busy":true,"labels":[{"name":"big"}]},
				{"id":42,"name":"vm-42","os":"Linux","status":"offline","busy":false,"labels":[{"name":"big"}]}]}`)
		default:
			t.Errorf("unexpected GitHub path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fake.Close()
	configurePollTest(t, e.srv, fake.URL, "asa_TESTPOLL", []string{"acme/web"})
	if _, err := e.srv.pollCycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, l, err := e.srv.loadFleet(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range l.noAgent {
		got = append(got, fmt.Sprintf("%s %d %s %v busy %v for %v fresh %v", r.scope, r.id, listedOS(r.os), r.labels, r.busy, r.repos, r.fresh))
	}
	want := []string{"acme 41 linux [big] busy true for [acme/web] fresh true", "acme/web 31 darwin [mac] busy false for [] fresh true"}
	if !slices.Equal(got, want) || len(l.unread) != 0 {
		t.Fatalf("got %q, unread %v", got, l.unread)
	}
	if paths["/repos/acme/web/actions/runners"] != 1 || paths["/orgs/acme/actions/runner-groups/1/runners"] != 1 {
		t.Fatalf("requests: %v", paths)
	}
}

// four is build-1's runners a to d, as the fixture's lists have them, with
// some left out or others put in their place.
func four(change map[string]*api.RunnerState) []api.RunnerState {
	var out []api.RunnerState
	for i, n := range []string{"a", "b", "c", "d"} {
		r := api.RunnerState{RootHash: fmt.Sprintf("a0000000000%d", i+1), Name: "build-1-" + n, GitHubRunnerID: int64(101 + i), Scope: "acme", Listener: true, Busy: true}
		if to, ok := change[n]; !ok {
			out = append(out, r)
		} else if to != nil {
			out = append(out, *to)
		}
	}
	return out
}

// counts is the label set's row: the agents' runners + those without an agent
// (possible ones), as Overview shows it.
func (f *noAgentFixture) counts(t *testing.T, name, want string) {
	t.Helper()
	c := f.overview(t, "").Capability[0]
	if got := fmt.Sprintf("%d+%d (%d)", c.Runners, c.RunnersNoAgent, c.Possible); got != want {
		t.Errorf("%s: %s, want %s", name, got, want)
	}
}

// A runner its agent has stopped reporting is still on the list GitHub gave
// before: one slot is never counted twice, and a runner that is gone is no
// VM that exists.
func TestDroppedRunnerIsNotWithoutAgent(t *testing.T) {
	z := func(root string) *api.RunnerState {
		return &api.RunnerState{RootHash: root, Name: "build-1-z", GitHubRunnerID: 150, Scope: "acme", Listener: true, Busy: true}
	}
	start := func(t *testing.T) *noAgentFixture {
		f := newNoAgentFixture(t)
		f.vms = nil
		f.groups(t, f.e.now())
		f.beat(t, four(nil)...)
		f.counts(t, "as listed", "4+0 (0)")
		f.e.advance(20 * time.Second)
		return f
	}
	t.Run("one of four replaced", func(t *testing.T) {
		for name, root := range map[string]string{"in its directory": "a00000000001", "in a new one": "a00000000009"} {
			f := start(t)
			f.beat(t, four(map[string]*api.RunnerState{"a": z(root)})...)
			// z's labels are not known until the next list: 3 and 1 possible.
			f.counts(t, name, "3+0 (1)")
			f.e.advance(20 * time.Second)
			f.beat(t, four(map[string]*api.RunnerState{"a": z(root)})...)
			f.counts(t, name+", a beat later", "3+0 (1)")
		}
	})
	t.Run("three removed", func(t *testing.T) {
		f := start(t)
		set := burstDryRun()
		set.Pools[0].Labels, set.MaxVMs = sizeS, 3
		f.e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{Burst: &set})
		f.beat(t, four(map[string]*api.RunnerState{"a": nil, "c": nil, "d": nil})...)
		f.counts(t, "three removed", "1+0 (0)")
		if b := f.overview(t, "").Burst; b.Wanted != 1 || b.ExistingNoAgent != 0 || b.Reason != "" {
			t.Errorf("dry run: %+v", b)
		}
		// The next list still has them: they run, without an agent.
		f.e.advance(20 * time.Second)
		f.groups(t, f.e.now())
		f.counts(t, "still on a newer list", "1+3 (0)")
		// Reported again: the agent's.
		f.beat(t, four(nil)...)
		f.counts(t, "reported again", "4+0 (0)")
	})
	t.Run("in the second the list was read", func(t *testing.T) {
		f := start(t)
		// The drop wins, whichever came first in that second; a second later the
		// list does.
		at := f.e.now().Truncate(time.Second).Add(time.Second)
		f.e.advance(at.Add(100 * time.Millisecond).Sub(f.e.now()))
		f.beat(t, four(map[string]*api.RunnerState{"a": nil})...)
		f.groups(t, at.Add(900*time.Millisecond))
		f.counts(t, "list read after the drop, same second", "3+0 (0)")
		f.groups(t, at)
		f.counts(t, "list read before the drop, same second", "3+0 (0)")
		f.groups(t, at.Add(time.Second))
		f.counts(t, "list read in the next second", "3+1 (0)")
	})
	t.Run("machine removed", func(t *testing.T) {
		f := start(t)
		f.e.mustStatus(http.StatusNoContent, "POST", "/api/ui/machines/"+f.build.MachineID+"/revoke", api.MachineRevoke{Force: true})
		f.counts(t, "machine removed", "0+0 (0)")
		f.e.advance(20 * time.Second)
		f.groups(t, f.e.now())
		f.counts(t, "still on a newer list", "0+4 (0)")
	})
	t.Run("server restart", func(t *testing.T) {
		f := start(t)
		f.beat(t, four(map[string]*api.RunnerState{"a": nil})...)
		again, err := New(f.e.srv.Cfg, f.e.st, f.e.srv.Log)
		if err != nil {
			t.Fatal(err)
		}
		again.Now = f.e.now
		read := func(want int) {
			t.Helper()
			if _, l, err := again.loadFleet(t.Context(), nil); err != nil || len(l.noAgent) != want {
				t.Errorf("after the restart: %+v, %v, want %d", l.noAgent, err, want)
			}
		}
		read(0)
		// Dropped while the server was down: the first heartbeat says so.
		f.e.advance(time.Minute)
		f.beat(t, four(map[string]*api.RunnerState{"a": nil, "b": nil})...)
		read(0)
		f.e.advance(20 * time.Second)
		f.groups(t, f.e.now())
		read(2)
	})
	t.Run("same name elsewhere", func(t *testing.T) {
		f := start(t)
		// Another repo's runner of that name was dropped: not this one.
		f.beat(t, append(four(nil), api.RunnerState{RootHash: "a00000000007", Name: "vm-9", Scope: "acme/api", Listener: true})...)
		f.beat(t, four(nil)...)
		f.listRepo(t, f.e.now().Add(-10*time.Second), "304 vm-9 busy "+strings.Join(sizeS, ","))
		f.counts(t, "another repo's name", "4+1 (0)")
	})
	t.Run("a list older than what is remembered", func(t *testing.T) {
		f := start(t)
		f.beat(t, four(map[string]*api.RunnerState{"a": nil})...)
		f.e.advance(store.SampleRetention + time.Minute)
		if res, err := f.e.st.Janitor(t.Context(), f.e.now()); err != nil || res.DroppedRunners == 0 {
			t.Fatalf("janitor: %+v, %v", res, err)
		}
		_, l, err := f.e.srv.loadFleet(t.Context(), nil)
		if err != nil || len(l.noAgent) != 0 || l.unread["acme"].Reason != api.NoAgentListTooOld || l.unread["acme/web"].Reason != api.NoAgentListTooOld || len(l.lists) != 0 {
			t.Fatalf("%+v, %v, %v", l.noAgent, l.unread, err)
		}
	})
}

// Ephemeral runners: every job brings a new name, and GitHub's list, read
// every fifth sync, nearly always has names that are gone.
func TestEphemeralRunnersAreCountedOnce(t *testing.T) {
	f := newNoAgentFixture(t)
	l := strings.Join(sizeS, ",")
	f.vms = nil
	job := 0
	runners := func() []api.RunnerState {
		var out []api.RunnerState
		for i := range 4 {
			n := job + i
			out = append(out, api.RunnerState{RootHash: fmt.Sprintf("b%011d", n), Name: fmt.Sprintf("eph-%d", n), GitHubRunnerID: int64(1000 + n), Scope: "acme/web", Listener: true, Busy: true})
		}
		return out
	}
	list := func() {
		var on []string
		for _, r := range runners() {
			on = append(on, fmt.Sprintf("%d %s busy %s", r.GitHubRunnerID, r.Name, l))
		}
		// vm-9 has no agent: it stays counted all the time.
		f.listRepo(t, f.e.now(), append(on, "304 vm-9 busy "+l)...)
	}
	f.beat(t, runners()...)
	// Only the repo's list is of interest here.
	if _, err := f.e.st.DB.Exec(`UPDATE github_runner_groups SET groups_json = '[]'`); err != nil {
		t.Fatal(err)
	}
	for sync := range 15 {
		f.e.advance(time.Minute)
		if sync%5 == 0 {
			list()
		}
		f.e.advance(20 * time.Second)
		job++ // one slot's job ended, and its next runner has a new name
		f.beat(t, runners()...)
		c := f.overview(t, "").Capability[0]
		if c.RunnersNoAgent != 1 || c.Runners+c.Possible != 4 {
			t.Fatalf("sync %d: %d runners, %d possible, %d without an agent", sync, c.Runners, c.Possible, c.RunnersNoAgent)
		}
	}
}

// An old list is said to be old also when no runner without an agent is on
// it: one that started since is missing, so its 0 is not sure.
func TestOldListWithoutSuchRunnersIsStale(t *testing.T) {
	f := newNoAgentFixture(t)
	set := burstDryRun()
	set.Pools[0].Labels = sizeS
	f.e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{Burst: &set})
	f.vms = nil
	now := f.e.now()
	old := now.Add(-3 * time.Hour)
	check := func(name string, stale bool, asOf time.Time) {
		t.Helper()
		ov := f.overview(t, "")
		c := decode[api.Capacity](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/capacity?window=24h", nil))
		if ov.GitHub.Stale || ov.Capability[0].RunnersNoAgent != 0 || ov.Burst.ExistingNoAgent != 0 || c.Fleet.RunnersNoAgent != 0 {
			t.Fatalf("%s: stale sync, or counted: %+v", name, ov.Capability[0])
		}
		for where, r := range map[string]api.NoAgentRead{"row": ov.Capability[0].NoAgentRead, "group": ov.Waiting.Groups[0].NoAgentRead, "dry run": ov.Burst.NoAgentRead, "capacity": c.NoAgentRead} {
			if r.NoAgentStale != stale || r.NoAgentAsOf == nil || !r.NoAgentAsOf.Equal(asOf) || r.NoAgentUnknown != nil {
				t.Errorf("%s, %s: %+v, want stale %v as of %v", name, where, r, stale, asOf)
			}
		}
	}
	f.groups(t, now)
	check("both current", false, now)
	f.groups(t, old)
	check("old org list", true, old)
	f.groups(t, now)
	f.listRepo(t, old)
	check("old repo list, empty", true, old)
	sum := structured(t, callTool(t, f.e.srv, "fleet_summary", map[string]any{"window": "24h"}))
	for name, x := range map[string]any{"row": sum["capability"].([]any)[0], "burst": sum["burst"]} {
		if m := x.(map[string]any); m["no_agent_stale"] != true || m["no_agent_as_of"] == nil {
			t.Errorf("fleet_summary %s: %v", name, m)
		}
	}
	// Over 7 days: not used, and said with the time.
	week := now.Add(-8 * 24 * time.Hour)
	f.listRepo(t, week)
	u := f.overview(t, "").Burst.NoAgentUnknown
	if len(u) != 1 || u[0].Scope != "acme/web" || u[0].Reason != api.NoAgentListTooOld || u[0].ReadAt == nil || !u[0].ReadAt.Equal(week) {
		t.Errorf("8 days old: %+v", u)
	}
	sum = structured(t, callTool(t, f.e.srv, "fleet_summary", map[string]any{"window": "24h"}))
	if u, _ := sum["burst"].(map[string]any)["no_agent_unknown"].([]any); len(u) != 1 || u[0].(map[string]any)["read_at"] == nil {
		t.Errorf("fleet_summary, 8 days old: %v", sum["burst"])
	}
}

// The dry run says when a list behind its pools is not known: it may then ask
// for too many VMs.
func TestBurstSaysRunnerListNotKnown(t *testing.T) {
	f := newNoAgentFixture(t)
	set := burstDryRun()
	set.Pools[0].Labels = sizeS
	f.e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{Burst: &set})
	if b := f.overview(t, "").Burst; b.NoAgentUnknown != nil || b.NoAgentStale || b.NoAgentAsOf == nil || b.ExistingNoAgent != 3 {
		t.Fatalf("all read: %+v", b)
	}
	if err := f.e.st.PutState(t.Context(), runnerPollStatusKey+"acme/web", runnerPollStatus{CheckedAt: f.e.now(), Error: "GitHub HTTP 403", Status: 403}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.st.DB.Exec(`DELETE FROM github_runner_groups`); err != nil {
		t.Fatal(err)
	}
	want := []api.NoAgentUnknown{{Scope: "acme", Reason: api.LabelsGroupsUnread}, {Scope: "acme/web", Reason: api.LabelsListRefused}}
	if b := f.overview(t, "").Burst; !slices.Equal(b.NoAgentUnknown, want) || b.ExistingNoAgent != 0 || b.NoAgentAsOf != nil {
		t.Fatalf("not known: %+v", b)
	}
	sum := structured(t, callTool(t, f.e.srv, "fleet_summary", map[string]any{"window": "24h"}))
	if u, _ := sum["burst"].(map[string]any)["no_agent_unknown"].([]any); len(u) != 2 || u[1].(map[string]any)["reason"] != "list_refused" {
		t.Fatalf("fleet_summary: %v", sum["burst"])
	}
}

// Beside "Probably finished" (#556): a runner whose agent reports it idle is
// one idle fleet runner, though GitHub's list and job still say busy, and it
// is never one without an agent too. A job on a runner without an agent is
// never probably finished: no agent says so.
func TestProbablyFinishedBesideRunnersWithoutAgent(t *testing.T) {
	f := newNoAgentFixture(t)
	e := f.e
	set := burstDryRun()
	set.Pools[0].Labels = sizeS
	e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{Burst: &set})
	const onA, onVM, onB = 801, 802, 803
	started := e.now().Add(-5 * time.Minute).Unix()
	for _, j := range []struct {
		id, runner  int64
		name, ranOn string
		machine     any
	}{
		{onA, 101, "build-1-a", api.RanOnFleet, f.build.MachineID},
		{onVM, 201, "vm-201", api.RanOnOther, nil},
		{onB, 102, "build-1-b", api.RanOnFleet, f.build.MachineID},
	} {
		if _, err := e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, created_at, started_at, runner_id, runner_name, ran_on, machine_id, labels_json, synced_at)
			VALUES (?, 2, 'acme/web', 'CI', 'test', 'in_progress', ?, ?, ?, ?, ?, ?, '["self-hosted","linux","size-s"]', ?)`,
			j.id, started, started, j.runner, j.name, j.ranOn, j.machine, e.now().Unix()); err != nil {
			t.Fatal(err)
		}
	}
	idle := func(n string, busy bool) *api.RunnerState {
		return &api.RunnerState{RootHash: "a00000000001", Name: "build-1-" + n, GitHubRunnerID: 101, Scope: "acme", Listener: true, Busy: busy}
	}
	check := func(when, row, live string, finished ...int64) {
		t.Helper()
		ov := f.overview(t, "")
		c, l := ov.Capability[0], ov.Live
		if got := fmt.Sprintf("%d+%d busy %d+%d free %d+%d vms %d wanted %d", c.Runners, c.RunnersNoAgent, c.Busy, c.BusyNoAgent, c.IdleCanTake, c.IdleCanTakeNoAgent, ov.Burst.ExistingNoAgent, ov.Burst.Wanted); got != row {
			t.Errorf("%s: %s, want %s", when, got, row)
		}
		if got := fmt.Sprintf("running %d fleet %d own %d finished %d", l.Running, l.RunningFleet, l.RunningOwnNoAgent, l.ProbablyFinished); got != live {
			t.Errorf("%s: %s, want %s", when, got, live)
		}
		var marked []int64
		for _, j := range decode[api.JobList](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/jobs?status=in_progress", nil)).Items {
			if j.ProbablyFinishedAt != nil {
				marked = append(marked, j.ID)
			}
		}
		if !slices.Equal(marked, finished) {
			t.Errorf("%s: probably finished %v, want %v", when, marked, finished)
		}
	}
	f.beat(t, four(nil)...)
	check("all busy", "4+3 busy 4+3 free 0+0 vms 3 wanted 1", "running 3 fleet 2 own 1 finished 0")

	// a is idle; b was ephemeral and is gone. GitHub's list is from before.
	e.advance(20 * time.Second)
	f.beat(t, four(map[string]*api.RunnerState{"a": idle("a", false), "b": nil})...)
	check("a idle, b gone", "3+3 busy 2+3 free 1+0 vms 3 wanted 0", "running 2 fleet 1 own 1 finished 1", onA)

	// A newer list still says that a is busy and that b is online: a stays the
	// agent's idle runner, b runs without an agent now, and so does its job.
	e.advance(5 * time.Second)
	f.groups(t, e.now())
	check("newer list", "3+4 busy 2+4 free 1+0 vms 4 wanted 0", "running 2 fleet 1 own 1 finished 1", onA)

	// a took its next job, which no sync has told of.
	f.beat(t, four(map[string]*api.RunnerState{"a": idle("a", true), "b": nil})...)
	check("a busy again", "3+4 busy 3+4 free 0+0 vms 4 wanted 1", "running 2 fleet 1 own 1 finished 1", onA)
}

// The Machines page names them, with its project, label and group filters,
// from the lists already read (#582).
func TestMachinesNamesRunnersWithoutAgent(t *testing.T) {
	f := newNoAgentFixture(t)
	now := f.e.now()
	list := func(q string) *api.NoAgentRunners {
		t.Helper()
		return decode[api.MachineList](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/machines?no_agent=1&"+q, nil)).NoAgent
	}
	check := func(name, q, want string) {
		t.Helper()
		n := list(q)
		var got, unread []string
		for _, r := range n.Items {
			got = append(got, fmt.Sprintf("%s %s %s %t", r.Scope, r.Name, strings.Join(r.Labels, "+"), r.Busy))
		}
		for _, u := range n.NoAgentUnknown {
			unread = append(unread, u.Scope+" "+u.Reason)
		}
		if s := strings.Join(got, ", ") + "; " + strings.Join(unread, ", "); s != want {
			t.Errorf("%s:\n got %s\nwant %s", name, s, want)
		}
	}
	const vms = "acme vm-201 self-hosted+Linux+X64+size-s true, acme vm-202 self-hosted+Linux+X64+size-s true, acme vm-203 self-hosted+Linux+X64+size-s true"
	const box = "acme/web tmp-10 self-hosted+linux true, acme/web Tmp-9 self-hosted+gpu false"
	// build-1-e has an agent; vm-204 is offline.
	f.beat(t, api.RunnerState{RootHash: "a00000000001", Name: "build-1-a", GitHubRunnerID: 101, Scope: "acme", Listener: true, Busy: true},
		api.RunnerState{RootHash: "a00000000002", Name: "build-1-b", Scope: "acme", Listener: true},
		api.RunnerState{RootHash: "a00000000003", Name: "build-1-c", Scope: "acme", Listener: true},
		api.RunnerState{RootHash: "a00000000004", Name: "build-1-d", Scope: "acme", Listener: true},
		api.RunnerState{RootHash: "a00000000005", Name: "build-1-e", GitHubRunnerID: 301, Scope: "acme/web", Listener: true})
	f.listRepo(t, now, "301 build-1-e idle self-hosted", "302 tmp-10 busy self-hosted,linux", "303 Tmp-9 idle self-hosted,gpu")
	check("no filter", "", vms+", "+box+"; ")
	if n := list(""); n.More != 0 || n.NoAgentStale || n.NoAgentAsOf == nil || !n.NoAgentAsOf.Equal(now) {
		t.Errorf("read: %+v", n)
	}
	check("project", "repos=acme/web", vms+", "+box+"; ")
	check("label, any case", "runner_labels=SIZE-S", vms+"; ")
	check("two labels", "runner_labels=self-hosted,gpu", "acme/web Tmp-9 self-hosted+gpu false; ")
	check("no such label", "runner_labels=windows", "; ")
	check("group", "runner_groups=acme:7", vms+"; ")
	check("group and label", "runner_groups=acme:7&runner_labels=gpu", "; ")
	check("another group", "runner_groups=acme:8", "; ")
	f.e.mustStatus(http.StatusBadRequest, "GET", "/api/ui/machines?no_agent=1&runner_groups=acme", nil)

	// Every machine stays listed under a runner filter, as before.
	if ms := decode[api.MachineList](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/machines?no_agent=1&runner_labels=gpu", nil)); len(ms.Items) != 1 {
		t.Errorf("machines: %d", len(ms.Items))
	}

	// Only the page that shows them asks for them.
	if ms := decode[api.MachineList](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/machines", nil)); ms.NoAgent != nil || len(ms.Items) != 1 {
		t.Errorf("not asked for: %+v", ms.NoAgent)
	}

	// Another watched repo: its list is not read, and none serves it.
	f.e.watch("acme/web", "acme/api")
	check("not read", "", vms+", "+box+"; acme/api list_not_read")
	check("not read, only its project", "repos=acme/api", "; acme/api list_not_read")
	check("not read, the other project", "repos=acme/web", vms+", "+box+"; ")
	check("a group's runners are on no repo list", "runner_groups=acme:7", vms+"; ")

	if err := f.e.st.PutState(t.Context(), runnerPollStatusKey+"acme/web", runnerPollStatus{CheckedAt: now, Error: "GitHub HTTP 403", Status: 403}); err != nil {
		t.Fatal(err)
	}
	check("refused", "repos=acme/web", vms+"; acme/web list_refused")
	if _, err := f.e.st.DB.Exec(`DELETE FROM github_runner_groups`); err != nil {
		t.Fatal(err)
	}
	check("nothing known", "repos=acme/web", "; acme groups_not_read, acme/web list_refused")
	check("nothing known of the group", "runner_groups=acme:7", "; acme groups_not_read")
}

// A list stays in use until it is 7 days old: what is on it is marked as not
// current, and so is one with nobody on it.
func TestMachinesNamesFromAnOldList(t *testing.T) {
	f := newNoAgentFixture(t)
	old := f.e.now().Add(-6 * 24 * time.Hour)
	check := func(name string, want int) {
		t.Helper()
		n := decode[api.MachineList](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/machines?no_agent=1", nil)).NoAgent
		if len(n.Items) != want || !n.NoAgentStale || n.NoAgentAsOf == nil || !n.NoAgentAsOf.Equal(old) || n.NoAgentUnknown != nil {
			t.Errorf("%s: %+v, want %d of %s, stale", name, n, want, old)
		}
	}
	f.vms = nil
	f.groups(t, old)
	f.listRepo(t, old, "302 tmp-10 busy self-hosted,linux")
	check("one on it", 1)
	f.listRepo(t, old)
	check("none on it", 0)
}

// The list is capped, and says how many it leaves out.
func TestNoAgentNamesAreCapped(t *testing.T) {
	l := fleetListing{unread: map[string]api.NoAgentUnknown{}}
	for i := range api.MaxNoAgentRunners + 12 {
		l.noAgent = append(l.noAgent, listedRunner{scope: "acme", id: int64(i), name: fmt.Sprintf("tmp-%03d", 999-i)})
	}
	n := l.named(nil, runnerFilter{}, false)
	if len(n.Items) != api.MaxNoAgentRunners || n.More != 12 || n.Items[0].Name != "tmp-788" || n.Items[0].Labels == nil {
		t.Fatalf("%d items, %d more, first %+v", len(n.Items), n.More, n.Items[0])
	}
	if l.noAgent = l.noAgent[:api.MaxNoAgentRunners]; l.named(nil, runnerFilter{}, false).More != 0 {
		t.Fatal("a full list leaves none out")
	}
	if (fleetListing{}).named(nil, runnerFilter{}, false) != nil {
		t.Fatal("no list looked at: absent, not empty")
	}
}
