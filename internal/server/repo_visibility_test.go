package server

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// Only an answer whose two fields agree says anything.
func TestPublicRepo(t *testing.T) {
	for _, tc := range []struct {
		private       bool
		visibility    string
		public, known bool
	}{
		{false, "public", true, true}, {true, "private", false, true}, {true, "internal", false, true},
		{false, "", false, false}, {true, "", false, false}, {true, "public", false, false}, {false, "private", false, false}, {false, "new", false, false},
	} {
		if public, known := publicRepo(github.Repo{Private: tc.private, Visibility: tc.visibility}); known != tc.known || known && public != tc.public {
			t.Errorf("%+v: %v %v", tc, public, known)
		}
	}
}

// The refresh keeps what it read, also when a later repository of the owner
// fails, and asks for nothing more.
func TestRepoVisibilityFromTheRefresh(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	visibility := map[string]string{"acme/api": "private", "acme/docs": "public", "acme/old": "", "acme/web": "public"}
	asked := map[string]int{}
	hub := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked[r.URL.Path]++
		repo := strings.TrimPrefix(r.URL.Path, "/repos/")
		v, ok := visibility[repo]
		switch {
		case r.URL.Path == "/orgs/acme/actions/runner-groups":
			fmt.Fprint(w, `{"total_count":0,"runner_groups":[]}`)
		case !ok:
			w.WriteHeader(http.StatusNotFound)
		default:
			fmt.Fprintf(w, `{"id":1,"full_name":%q,"owner":{"type":"Organization"},"private":%v,"visibility":%q}`, repo, v != "public", v)
		}
	}))
	defer hub.Close()
	client, err := github.New(hub.URL, "asa_TESTTOKEN", "test")
	if err != nil {
		t.Fatal(err)
	}
	client.BeforeRequest = func(context.Context, string) error { return nil }
	refresh := func(after time.Duration, repos ...string) string {
		t.Helper()
		e.advance(after)
		e.srv.refreshRunnerGroups(t.Context(), client, pollCredential{Source: api.SourcePollToken, BudgetKey: "k", GroupKey: "k"}, repos, time.Minute)
		var all map[string]repoVisibility
		if _, err := e.st.GetState(t.Context(), stateRepoVisibility, &all); err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, repo := range []string{"acme/api", "acme/docs", "acme/old", "acme/web"} {
			if v, ok := all[repo]; ok {
				out = append(out, fmt.Sprintf("%s %v %.0fm", repo[5:], v.Public, e.now().Sub(v.ReadAt).Minutes()))
			}
		}
		return strings.Join(out, ", ")
	}
	watched := []string{"Acme/API", "acme/docs", "acme/old", "acme/web"}
	check := func(what, got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("%s: got %q, want %q", what, got, want)
		}
	}
	check("first", refresh(0, watched...), "api false 0m, docs true 0m, web true 0m")
	if len(asked) != 5 || asked["/repos/acme/docs"] != 1 {
		t.Errorf("asked %v", asked)
	}
	check("nothing changed", refresh(10*time.Minute, watched...), "api false 10m, docs true 10m, web true 10m")
	visibility["acme/api"] = "public"
	delete(visibility, "acme/docs")
	check("one changed, the next failed", refresh(10*time.Minute, watched...), "api true 0m, docs true 20m, web true 20m")
	check("old enough", refresh(6*time.Hour, "acme/api", "acme/web"), "api true 0m, web true 0m")
	check("none watched", refresh(10*time.Minute), "")
	for _, bad := range brokenVisibility {
		breakVisibility(t, e, bad)
		check("written anew after "+bad, refresh(10*time.Minute, "acme/api", "acme/web"), "api true 0m, web true 0m")
		breakVisibility(t, e, bad)
		check("none watched after "+bad, refresh(10*time.Minute), "")
	}
	delete(visibility, "acme/web")
	breakVisibility(t, e, brokenVisibility[2])
	check("not even what did decode", refresh(10*time.Minute, "acme/api", "acme/web"), "api true 0m")
}

// The last one decodes in part before it fails.
var brokenVisibility = []string{`{`, `[]`, `{"acme/web":{"public":true,"read_at":"2999-01-01T00:00:00Z"},"acme/zoo":{"public":"yes"}}`}

func breakVisibility(t *testing.T, e *testEnv, value string) {
	t.Helper()
	if err := e.st.PutState(t.Context(), stateRepoVisibility, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.DB.Exec(`UPDATE state SET value_json = ? WHERE key = ?`, value, stateRepoVisibility); err != nil {
		t.Fatal(err)
	}
}

// A stored value that can't be read is taken as not known by all who read it.
func TestBrokenRepoVisibility(t *testing.T) {
	f := newWaitingFixture(t)
	if _, err := f.e.st.DB.Exec(`UPDATE jobs SET labels_json = '["self-hosted","linux","big"]' WHERE status = 'queued'`); err != nil {
		t.Fatal(err)
	}
	logs := f.e.captureLogs()
	for i, bad := range brokenVisibility {
		breakVisibility(t, f.e, bad)
		set := burstDryRun()
		f.e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{Burst: &set})
		b := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil)).Burst
		if b == nil || b.Wanted != 1 || b.Groups[0].Reason != "" {
			t.Errorf("%s: overview %+v", bad, b)
		}
		structured(t, callTool(t, f.e.srv, "fleet_summary", map[string]any{"window": "24h"})) // fails on an error
		at := f.e.now().Add(time.Duration(i) * time.Second)
		if err := f.e.srv.recordQueueSample(t.Context(), at); err != nil {
			t.Errorf("%s: sample: %v", bad, err)
		}
		if got, err := f.e.st.BurstSamples(t.Context(), at, at); err != nil || len(got) != 1 || got[0].BurstWanted == nil || *got[0].BurstWanted != 1 {
			t.Errorf("%s: samples %+v, %v", bad, got, err)
		}
		f.e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", map[string]any{"burst": map[string]any{"mode": "off"}})
	}
	if !strings.Contains(logs.String(), "could not read which repositories are public") {
		t.Errorf("log: %s", logs)
	}
}

// One that turned public after its pool was saved blocks no other change; a
// second one is still refused.
func TestTurnedPublicBlocksNothingElse(t *testing.T) {
	e := newBurstEnv(t, api.BurstDryRun)
	pool := func(label, group string, repos ...string) api.BurstPool {
		return api.BurstPool{Repos: repos, Group: group, Labels: []string{label}}
	}
	first := []api.BurstPool{pool("big", "ci", "acme/web", "acme/api"), pool("gpu", "gpu", "acme/app")}
	for _, tc := range []struct {
		name  string
		pools []api.BurstPool
		code  string
	}{
		{"labels and group", []api.BurstPool{pool("huge", "other", "acme/web", "acme/api"), first[1]}, ""},
		{"moved to another pool", []api.BurstPool{pool("big", "ci", "acme/api"), pool("gpu", "gpu", "acme/app", "acme/web")}, ""},
		{"in a pool of its own", append([]api.BurstPool{pool("new", "new", "acme/web")}, first...), ""},
		{"a second public one", []api.BurstPool{pool("big", "ci", "acme/web", "acme/docs"), first[1]}, "burst_public_repo"},
	} {
		if err := e.st.PutState(t.Context(), stateRepoVisibility, map[string]repoVisibility{}); err != nil {
			t.Fatal(err)
		}
		if _, code := e.patch(e.fields(map[string]any{"pools": first}), nil); code != "" {
			t.Fatalf("%s: before: %s", tc.name, code)
		}
		now := e.now()
		if err := e.st.PutState(t.Context(), stateRepoVisibility, map[string]repoVisibility{"acme/web": {true, now}, "acme/docs": {true, now}}); err != nil {
			t.Fatal(err)
		}
		if _, code := e.patch(e.fields(map[string]any{"pools": tc.pools}), nil); code != tc.code {
			t.Errorf("%s: %q, want %q", tc.name, code, tc.code)
		}
	}
}

// The dry run and Settings: public, private and unknown, and a repository that
// turns public after its pool was saved.
func TestBurstPublicRepo(t *testing.T) {
	f := newWaitingFixture(t)
	if _, err := f.e.st.DB.Exec(`UPDATE jobs SET labels_json = '["self-hosted","linux","big"]' WHERE status = 'queued'`); err != nil {
		t.Fatal(err)
	}
	reading := func(public bool, age time.Duration) {
		t.Helper()
		if err := f.e.st.PutState(t.Context(), stateRepoVisibility, map[string]repoVisibility{"acme/web": {public, f.e.now().Add(-age)}}); err != nil {
			t.Fatal(err)
		}
	}
	set := burstDryRun()
	save := func(status int) {
		t.Helper()
		resp, body := f.e.do("PATCH", "/api/ui/settings", api.SettingsPatch{Burst: &set})
		if resp.StatusCode != status || status == http.StatusConflict && !strings.Contains(string(body), "burst_public_repo") {
			t.Errorf("save: %d %s, want %d", resp.StatusCode, body, status)
		}
	}
	reading(true, time.Hour)
	save(http.StatusConflict)
	if b, err := f.e.st.BurstSettings(t.Context()); err != nil || len(b.Pools) != 0 {
		t.Fatalf("stored: %+v, %v", b, err)
	}
	reading(false, time.Hour)
	save(http.StatusOK)

	says := func(what, reason string, wanted int) {
		t.Helper()
		b := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil)).Burst
		if b == nil || len(b.Groups) != 1 || b.Groups[0].Reason != reason || b.Wanted != wanted {
			t.Errorf("%s: %+v, want %q", what, b, reason)
		}
	}
	says("private", "", 1)
	reading(true, 23*time.Hour)
	says("turned public", api.BurstReasonPublicRepo, 0)
	set.MaxVMs = 3
	save(http.StatusOK) // its pool is stored, and blocks nothing
	reading(true, 25*time.Hour)
	says("an old reading", "", 1)
	set.Pools = nil
	save(http.StatusOK)
	says("unknown, no pool", api.BurstReasonNoPool, 0)
	set = burstDryRun()
	save(http.StatusOK)
}
