package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
)

// jobTools are the read tools built from job data, with arguments that make
// them answer on the waiting fixture. drain_machine and undrain_machine carry
// the field too (TestDrainSaysJobsFrozen).
func jobTools(e *testEnv) map[string]map[string]any {
	ms, err := e.st.ListMachines(e.t.Context())
	if err != nil || len(ms) == 0 {
		e.t.Fatalf("machines: %v %v", ms, err)
	}
	return map[string]map[string]any{
		"fleet_summary": {}, "list_jobs": {}, "queue_times": {}, "get_job": {"job_id": 201}, "what_needs_attention": {},
		"recent_failures": {}, "flaky_jobs": {}, "list_repos": {}, "benchmarks": {}, "capacity": {}, "job_demand": {},
		"get_machine": {"machine": ms[0].ID}, "get_routing": {"repo": "acme/api"},
	}
}

// watchFixtureRepos makes sync something the fixture's fleet is meant to do.
func watchFixtureRepos(t *testing.T, e *testEnv) {
	t.Helper()
	st, err := e.st.Settings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	st.WatchedRepos = []string{"acme/api"}
	if err := e.st.SaveSettings(t.Context(), st); err != nil {
		t.Fatal(err)
	}
}

func attentionKinds(t *testing.T, e *testEnv) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, x := range toolResult(t, e, "what_needs_attention")["items"].([]any) {
		out[x.(map[string]any)["kind"].(string)]++
	}
	return out
}

// #538: while job data is frozen, the reply of every tool built from it, and
// the matching UI replies, start with since when; a current one never has the
// field. The raw JSON is read, so the order is what a client sees.
func TestFrozenJobDataIsSaidFirst(t *testing.T) {
	const field = `"` + mcp.JobsFrozenField + `"`
	for _, c := range []struct {
		name   string
		freeze func(*testEnv)
	}{
		{"current", nil},
		{"paused", func(e *testEnv) { pauseSync(t, e); e.advance(17 * time.Minute) }},
		{"late", func(e *testEnv) { e.advance(6 * time.Minute) }},
		{"credential removed", func(e *testEnv) {
			if err := e.st.PutSecret(t.Context(), store.SecretGitHubToken, ""); err != nil {
				t.Fatal(err)
			}
		}},
		{"never synced", func(e *testEnv) {
			if err := e.st.PutState(t.Context(), "github_status", api.GitHubStatus{Configured: true}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newWaitingFixture(t).e
			watchFixtureRepos(t, e)
			want := field + `:"` + e.now().UTC().Format("2006-01-02T15:04:05Z") + `",`
			if c.name == "never synced" {
				want = field + `:"never_synced",`
			}
			if c.freeze != nil {
				c.freeze(e)
			}
			check := func(what, raw string) {
				t.Helper()
				switch {
				case c.freeze == nil && strings.Contains(raw, field):
					t.Errorf("%s: current data reads as frozen", what)
				case c.freeze != nil && !strings.HasPrefix(raw, "{"+want):
					t.Errorf("%s: starts %.120s, want %s", what, raw, want)
				}
			}
			for name, args := range jobTools(e) {
				var env struct {
					Result struct {
						IsError           bool            `json:"isError"`
						StructuredContent json.RawMessage `json:"structuredContent"`
						Content           []struct{ Text string }
					}
				}
				// A token per tool: calls are limited per token (mcp.CallBurst).
				token := mcp.Principal{TokenID: "tk_" + name}
				raw := callToolRawAs(e.srv, token, name, args)
				if err := json.Unmarshal([]byte(raw), &env); err != nil || env.Result.IsError || len(env.Result.Content) != 1 {
					t.Fatalf("%s: %s %v", name, raw, err)
				}
				callToolAs(t, e.srv, token, name, args) // checks the outputSchema
				check(name, string(env.Result.StructuredContent))
				check(name+" text", env.Result.Content[0].Text)
			}
			for _, path := range []string{"/api/ui/overview?window=1h", "/api/ui/jobs"} {
				check(path, string(e.mustStatus(http.StatusOK, "GET", path, nil)))
			}
			// what_needs_attention never says frozen without the item for it,
			// and fleet_summary's github is not ok then.
			if got := attentionKinds(t, e)[mcp.KindGitHubSyncStale]; (got == 1) != (c.freeze != nil) {
				t.Errorf("%d github_sync_stale items", got)
			}
			if ok := toolResult(t, e, "fleet_summary")["github"].(map[string]any)["ok"]; ok != (c.freeze == nil) {
				t.Errorf("github.ok = %v", ok)
			}
		})
	}
}

// Every tool whose result has the field says to check it first, and only
// those; as_of is described as when the reply was built.
func TestFrozenFieldIsDescribed(t *testing.T) {
	e := newWaitingFixture(t).e
	want := map[string]bool{"drain_machine": true, "undrain_machine": true}
	for name := range jobTools(e) {
		want[name] = true
	}
	for _, tl := range e.srv.mcpTools() {
		props := tl.OutputSchema["properties"].(map[string]any)
		if has := props[mcp.JobsFrozenField] != nil; has != want[tl.Name] || strings.HasSuffix(tl.Description, mcp.FrozenHint) != has {
			t.Errorf("%s: has the field %v, want %v; description %q", tl.Name, has, want[tl.Name], tl.Description)
		}
		if d, _ := props["as_of"].(mcp.Schema)["description"].(string); !strings.HasPrefix(d, "When this reply was built") {
			t.Errorf("%s: as_of is %q", tl.Name, d)
		}
	}
}

// #538: the rows read alone say it too, also under a runner filter.
func TestStaleRowsAreMarked(t *testing.T) {
	e := newWaitingFixture(t).e
	for _, stale := range []bool{false, true} {
		if stale {
			pauseSync(t, e)
		}
		for _, q := range []string{"", "&runner_labels=mac-ci"} {
			ov := decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h"+q, nil))
			if len(ov.Waiting.Groups) == 0 || len(ov.Capability) == 0 {
				t.Fatalf("no rows: %+v %+v", ov.Waiting, ov.Capability)
			}
			for _, g := range ov.Waiting.Groups {
				if g.Stale != stale {
					t.Errorf("%q: waiting group stale %v, want %v", q, g.Stale, stale)
				}
			}
			for _, c := range ov.Capability {
				if c.Stale != stale {
					t.Errorf("%q: capability %v stale %v, want %v", q, c.Labels, c.Stale, stale)
				}
			}
		}
		sum := toolResult(t, e, "fleet_summary")
		for what, rows := range map[string]any{"waiting.groups": sum["waiting"].(map[string]any)["groups"], "capability": sum["capability"]} {
			for _, r := range rows.([]any) {
				if got, has := r.(map[string]any)["stale"]; has != stale || has && got != true {
					t.Errorf("%s: stale %v, want %v", what, got, stale)
				}
			}
		}
	}
}

// The write tools' replies count jobs GitHub showed starting
// (jobs_started_since), so they say it too.
func TestDrainSaysJobsFrozen(t *testing.T) {
	e := newTestEnv(t)
	id := e.seedFleet()[0].MachineID
	_, tok := e.operateToken("drain_machine", "undrain_machine")
	last := e.now().UTC().Truncate(time.Second)
	for _, c := range []struct {
		tool, want string
		status     api.GitHubStatus
	}{
		{"drain_machine", "", api.GitHubStatus{Configured: true, LastSuccessAt: &last}},
		{"undrain_machine", last.Format("2006-01-02T15:04:05Z"), api.GitHubStatus{Configured: true, LastSuccessAt: &last, PauseReason: api.GitHubPauseReserve}},
	} {
		if err := e.st.PutState(t.Context(), "github_status", c.status); err != nil {
			t.Fatal(err)
		}
		if err := e.st.PutSecret(t.Context(), store.SecretGitHubToken, "ghp_TESTTOKEN"); err != nil {
			t.Fatal(err)
		}
		if got, _ := e.mcpCall(tok, c.tool, map[string]any{"machine": id})[mcp.JobsFrozenField].(string); got != c.want {
			t.Errorf("%s: frozen since %q, want %q", c.tool, got, c.want)
		}
	}
}
