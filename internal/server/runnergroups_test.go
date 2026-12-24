package server

import (
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

func TestRunnerGroupsPollingAndFilter(t *testing.T) {
	e, oauth, _ := newGHEnv(t)
	e.freeze()
	e.connect(oauth)
	f := &routingFixture{e: e}
	build1, build2 := e.mustEnroll(), e.mustEnroll()
	runner := func(root, scope string, id int64, label string) api.RunnerState {
		return api.RunnerState{RootHash: root, Name: "shared", Scope: scope, GitHubRunnerID: id, Labels: []string{label}, Listener: true}
	}
	beat := func() {
		f.beat(build1, "linux", "amd64",
			runner("aaaaaaaaaaa1", "Acme", 41, "local"),
			runner("aaaaaaaaaaa2", "acme", 42, "local"),
			runner("aaaaaaaaaaa3", "acme/web", 41, "repo-only"),
			runner("aaaaaaaaaaa4", "acme", 0, "unresolved"))
		f.beat(build2, "linux", "amd64", runner("bbbbbbbbbbb1", "other", 41, "other-local"))
	}
	// Each stage is a complete poll. Stages 0 and 2 exercise an app
	// permission denial and a failure after a partial successful read, and
	// stage 5 a denial after a good answer.
	var stage atomic.Int32
	var laterPage atomic.Int32
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer "+sentinelAccess {
			t.Error("poll did not use the existing GitHub App credential")
			http.Error(w, "unexpected request", http.StatusUnauthorized)
			return
		}
		n := stage.Load()
		query := r.URL.Query()
		switch {
		case strings.HasSuffix(r.URL.Path, "/actions/runs"):
			fmt.Fprint(w, `{"total_count":0,"workflow_runs":[]}`)
		case strings.HasPrefix(r.URL.Path, "/repos/") && strings.HasSuffix(r.URL.Path, "/actions/runners"):
			fmt.Fprint(w, `{"total_count":0,"runners":[]}`)
		case strings.HasPrefix(r.URL.Path, "/repos/"):
			fmt.Fprintf(w, `{"id":100,"full_name":%q,"owner":{"type":"Organization"},"default_branch":"main"}`, strings.TrimPrefix(r.URL.Path, "/repos/"))
		case r.URL.Path == "/orgs/other/actions/runner-groups":
			if n == 2 || n == 5 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			fmt.Fprint(w, `{"total_count":1,"runner_groups":[{"id":9,"name":"Shared","inherited":false}]}`)
		case r.URL.Path == "/orgs/other/actions/runner-groups/9/runners":
			fmt.Fprint(w, `{"total_count":1,"runners":[{"id":41,"labels":[{"name":"other-label"}]}]}`)
		case r.URL.Path == "/orgs/acme/actions/runner-groups":
			if n == 0 || n == 5 {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if n == 4 {
				fmt.Fprint(w, `{"total_count":0,"runner_groups":[]}`)
				return
			}
			name9 := "Shared"
			if n >= 2 {
				name9 = "Renamed"
			}
			group9 := fmt.Sprintf(`{"id":9,"name":%q,"inherited":false}`, name9)
			group10 := `{"id":10,"name":"Second","inherited":false}`
			switch {
			case query.Get("visible_to_repository") == "web":
				fmt.Fprintf(w, `{"total_count":1,"runner_groups":[%s]}`, group9)
			case query.Get("visible_to_repository") == "api":
				fmt.Fprintf(w, `{"total_count":1,"runner_groups":[%s]}`, group10)
			case query.Get("page") == "2":
				laterPage.Add(1)
				fmt.Fprintf(w, `{"total_count":2,"runner_groups":[%s]}`, group10)
			default:
				w.Header().Set("Link", "<"+testutil.FakeURL(r)+`/orgs/acme/actions/runner-groups?per_page=100&page=2>; rel="next"`)
				fmt.Fprintf(w, `{"total_count":2,"runner_groups":[%s]}`, group9)
			}
		case r.URL.Path == "/orgs/acme/actions/runner-groups/9/runners":
			if n == 3 {
				fmt.Fprint(w, `{"total_count":0,"runners":[]}`)
			} else {
				fmt.Fprint(w, `{"total_count":1,"runners":[{"id":41,"labels":[{"name":"Fast"},{"name":"Linux"}]}]}`)
			}
		case r.URL.Path == "/orgs/acme/actions/runner-groups/10/runners":
			switch n {
			case 2:
				w.WriteHeader(http.StatusServiceUnavailable)
			case 3:
				if query.Get("page") == "2" {
					fmt.Fprint(w, `{"total_count":2,"runners":[{"id":42,"labels":[]}]}`)
				} else {
					w.Header().Set("Link", "<"+testutil.FakeURL(r)+`/orgs/acme/actions/runner-groups/10/runners?per_page=100&page=2>; rel="next"`)
					fmt.Fprint(w, `{"total_count":2,"runners":[{"id":41,"labels":[{"name":"Fast"},{"name":"Linux"}]}]}`)
				}
			default:
				fmt.Fprint(w, `{"total_count":1,"runners":[{"id":42,"labels":[]}]}`)
			}
		default:
			t.Errorf("unexpected GitHub path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fake.Close()
	configurePollTest(t, e.srv, fake.URL, "asa_TESTPOLL", []string{"acme/web", "acme/api", "other/web"})
	if err := e.st.PutSecret(t.Context(), store.SecretGitHubProvisionToken, "asa_TESTPROVISION"); err != nil {
		t.Fatal(err)
	}

	poll := func(n int32) {
		t.Helper()
		stage.Store(n)
		e.advance(runnerGroupRefreshInterval)
		beat()
		if _, err := e.srv.pollCycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		status, err := e.st.JobGitHubStatus(t.Context())
		if err != nil || status.LastError != "" || status.LastSuccessAt == nil {
			t.Fatalf("group failure affected job polling: %+v, %v", status, err)
		}
	}
	get := func(query, status string, want api.RunnerLabelCounts) api.RunnerLabels {
		t.Helper()
		got := decode[api.RunnerLabels](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/runner-labels?"+query, nil))
		if got.GroupsStatus != status || got.Matching != want {
			t.Fatalf("%s: status=%s counts=%+v, want %s %+v", query, got.GroupsStatus, got.Matching, status, want)
		}
		return got
	}
	empty := api.RunnerLabelCounts{}
	one := api.RunnerLabelCounts{Total: 1, Online: 1}
	get("runner_groups=acme:9", "unavailable", empty)
	poll(0)
	get("runner_groups=acme:9", "partial", empty)
	get("repos=acme/web&runner_labels=repo-only", "partial", one)
	poll(1)
	verified := e.now()
	all := get("", "available", empty)
	if want := []api.RunnerGroupOption{
		{Key: "acme:10", Owner: "acme", ID: 10, Name: "Second"},
		{Key: "acme:9", Owner: "acme", ID: 9, Name: "Shared"},
		{Key: "other:9", Owner: "other", ID: 9, Name: "Shared"},
	}; !reflect.DeepEqual(all.GroupOptions, want) {
		t.Fatalf("group options: %+v", all.GroupOptions)
	}
	matched := get("repos=acme/web&runner_groups=AcMe:9&runner_labels=fast,LINUX", "available", one)
	if len(matched.ByMachine) != 1 || matched.ByMachine[build1.MachineID] != one ||
		!reflect.DeepEqual(all.GroupOptions, matched.GroupOptions) || !reflect.DeepEqual(all.Options, matched.Options) {
		t.Fatalf("per-machine counts or independent options: %+v", matched)
	}
	get("repos=acme/api&runner_groups=acme:9,acme:10&runner_labels=fast", "available", empty)
	get("repos=acme/web&runner_groups=other:9&runner_labels=other-label", "available", empty)
	get("runner_groups=acme:9,other:9", "available", api.RunnerLabelCounts{Total: 2, Online: 2})
	get("runner_groups=acme:10&runner_labels=local", "available", empty)
	get("runner_groups=acme:9&runner_labels=repo-only", "available", empty)
	get("repos=acme/web&runner_labels=repo-only", "available", one)
	get("runner_groups=acme:999", "available", empty)
	e.watch("acme/web", "acme/api", "acme/new", "other/web")
	get("repos=acme/new&runner_groups=acme:9", "partial", empty)
	e.watch("acme/web", "acme/api", "other/web")
	// A 5xx is no answer: the last one still counts, until GitHub refuses.
	poll(2)
	get("runner_groups=acme:9", "partial", one)
	poll(5)
	stale := get("runner_groups=acme:9", "stale", api.RunnerLabelCounts{Total: 1, Online: 1, MembershipLastKnown: 1})
	// Said as of the last success, not of the attempt that failed since.
	if stale.MembershipAsOf == nil || !stale.MembershipAsOf.Equal(verified) || all.MembershipAsOf != nil {
		t.Fatalf("membership as of %v, want %v", stale.MembershipAsOf, verified)
	}
	if !reflect.DeepEqual(stale.GroupOptions, all.GroupOptions) {
		t.Fatalf("partially fetched metadata replaced verified options: %v", stale.GroupOptions)
	}
	get("repos=acme/web&runner_labels=repo-only", "stale", one)
	poll(3)
	moved := get("repos=acme/web&runner_groups=acme:9", "available", empty)
	if moved.GroupOptions[1].Name != "Renamed" {
		t.Fatalf("renamed group lost its identity: %v", moved.GroupOptions)
	}
	get("repos=acme/api&runner_groups=acme:10&runner_labels=fast,linux", "available", one)
	poll(4)
	removed := get("runner_groups=acme:9", "available", empty)
	if len(removed.GroupOptions) != 1 || removed.GroupOptions[0].Key != "other:9" || laterPage.Load() != 3 {
		t.Fatalf("removed groups or missing pagination: %v, %d", removed.GroupOptions, laterPage.Load())
	}
	verified = e.now()
	e.advance(2 * runnerGroupRefreshInterval)
	beat()
	get("runner_groups=other:9", "stale", api.RunnerLabelCounts{Total: 1, Online: 1, MembershipLastKnown: 1})
	// #507: the machine's own counts follow its agent while membership is
	// old, a runner that turns busy included; never "status unknown".
	busy := runner("bbbbbbbbbbb1", "other", 41, "other-local")
	busy.Busy = true
	f.beat(build2, "linux", "amd64", busy)
	live := api.RunnerLabelCounts{Total: 1, Online: 1, Busy: 1, MembershipLastKnown: 1}
	last := get("runner_groups=other:9", "stale", live)
	if last.ByMachine[build2.MachineID] != live || last.MembershipAsOf == nil || !last.MembershipAsOf.Equal(verified) {
		t.Fatalf("per machine on stale membership: %+v as of %v, want as of %v", last.ByMachine, last.MembershipAsOf, verified)
	}
	for _, invalid := range []string{"acme:0", "acme:-1", "acme:9223372036854775808", "acme/web:1", "acme:1,", strings.Repeat("acme:1,", 20) + "acme:1"} {
		e.mustStatus(http.StatusBadRequest, "GET", "/api/ui/runner-labels?runner_groups="+invalid, nil)
	}
}
