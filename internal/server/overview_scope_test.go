package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// #261: 13 runners, 10 in group ci (some without a GitHub runner id), 3 in
// release, one machine hosting both. Selecting ci gives 10 everywhere.
func TestOverviewScopedToRunnerGroup(t *testing.T) {
	e, oauth, _ := newGHEnv(t)
	e.freeze()
	e.connect(oauth)
	machines := []api.EnrollResponse{e.mustEnroll(), e.mustEnroll(), e.mustEnroll()}
	type spec struct {
		machine int
		name    string
		id      int64 // 0: the agent reported none
		busy    bool
	}
	var fleet []spec
	for i := range 10 {
		id := int64(100 + i)
		if i%3 == 0 {
			id = 0 // ci-0, ci-3, ci-6, ci-9 report no id
		}
		fleet = append(fleet, spec{machine: min(i/4, 2), name: fmt.Sprintf("ci-%d", i), id: id, busy: i < 4})
	}
	for i := range 3 {
		fleet = append(fleet, spec{machine: 2, name: fmt.Sprintf("release-%d", i), id: int64(200 + i), busy: true})
	}
	beat := func() {
		at := e.now()
		for m, er := range machines {
			var runners []api.RunnerState
			for i, r := range fleet {
				if r.machine == m {
					runners = append(runners, api.RunnerState{RootHash: fmt.Sprintf("%012x", i+1), Name: r.name, Scope: "acme",
						GitHubRunnerID: r.id, Labels: []string{"self-hosted"}, Listener: true, Busy: r.busy})
				}
			}
			// Every runner on the machine busy in the samples.
			n := intp(len(runners))
			h := testHost("build-1")
			h.OS, h.Arch = "linux", "amd64"
			if code, out := e.heartbeat(er.AgentToken, api.Heartbeat{SentAt: at, Host: h, RunnersOK: true, Runners: runners,
				Samples: []api.Sample{sampleAt(at.Add(-2*time.Minute), n, n), sampleAt(at.Add(-time.Minute), n, n)}}); code != http.StatusOK {
				t.Fatalf("heartbeat: %d %s", code, out)
			}
		}
	}
	members := func(prefix string, from, to int) string {
		var out []string
		for _, r := range fleet[from:to] {
			id := r.id
			if id == 0 {
				id = int64(100 + from + len(out))
			}
			out = append(out, fmt.Sprintf(`{"id":%d,"name":%q,"labels":[{"name":"self-hosted"}]}`, id, r.name))
		}
		return fmt.Sprintf(`{"total_count":%d,"runners":[%s]}`, len(out), strings.Join(out, ","))
	}
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/actions/runs"):
			fmt.Fprint(w, `{"total_count":0,"workflow_runs":[]}`)
		case strings.HasSuffix(r.URL.Path, "/actions/runners"):
			fmt.Fprint(w, `{"total_count":0,"runners":[]}`)
		case strings.HasPrefix(r.URL.Path, "/repos/"):
			fmt.Fprintf(w, `{"id":100,"full_name":%q,"owner":{"type":"Organization"},"default_branch":"main"}`, strings.TrimPrefix(r.URL.Path, "/repos/"))
		case r.URL.Path == "/orgs/acme/actions/runner-groups":
			fmt.Fprint(w, `{"total_count":2,"runner_groups":[{"id":1,"name":"ci","inherited":false},{"id":2,"name":"release","inherited":false}]}`)
		case r.URL.Path == "/orgs/acme/actions/runner-groups/1/runners":
			fmt.Fprint(w, members("ci", 0, 10))
		case r.URL.Path == "/orgs/acme/actions/runner-groups/2/runners":
			fmt.Fprint(w, members("release", 10, 13))
		default:
			t.Errorf("unexpected GitHub path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fake.Close()
	configurePollTest(t, e.srv, fake.URL, "asa_TESTPOLL", []string{"acme/web"})
	if err := e.st.PutSecret(t.Context(), store.SecretGitHubProvisionToken, "asa_TESTPROVISION"); err != nil {
		t.Fatal(err)
	}
	overview := func(query string) api.Overview {
		t.Helper()
		return decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h&"+query, nil))
	}
	peak := func(ov api.Overview) (online, busy float64) {
		for _, p := range ov.Timeseries {
			if p.OnlineRunners != nil {
				online, busy = max(online, *p.OnlineRunners), max(busy, *p.BusyRunners)
			}
		}
		return
	}

	beat()
	// No group inventory yet: fleet-wide numbers, labelled as such.
	before := overview("runner_groups=acme:1")
	if s := before.RunnerScope; s == nil || s.Scoped || s.GroupsStatus != "unavailable" || before.Runners.Total != 13 {
		t.Fatalf("unavailable inventory: %+v %+v", before.RunnerScope, before.Runners)
	}

	e.advance(runnerGroupRefreshInterval)
	beat()
	if _, err := e.srv.pollCycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	all := overview("")
	if all.RunnerScope != nil || all.Runners.Total != 13 || all.Machines.Total != 3 {
		t.Fatalf("unscoped: %+v %+v %+v", all.RunnerScope, all.Runners, all.Machines)
	}
	if online, busy := peak(all); online != 13 || busy != 13 {
		t.Fatalf("unscoped series peak %v/%v", online, busy)
	}

	matching := decode[api.RunnerLabels](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/runner-labels?runner_groups=acme:1", nil))
	if want := (api.RunnerLabelCounts{Total: 10, Online: 10, Busy: 4}); matching.Matching != want {
		t.Fatalf("matching runners now: %+v, want %+v", matching.Matching, want)
	}
	ci := overview("runner_groups=acme:1")
	s := ci.RunnerScope
	if s == nil || !s.Scoped || s.GroupsStatus != "available" || s.SharedMachines != 1 ||
		len(s.Groups) != 1 || s.Groups[0].Name != "ci" {
		t.Fatalf("scope: %+v", s)
	}
	if want := (api.Counts{Total: 10, Online: 10, Busy: 4}); ci.Runners != want {
		t.Fatalf("runners: %+v, want %+v", ci.Runners, want)
	}
	if want := (api.Counts{Total: 3, Online: 3, Busy: 1}); ci.Machines != want {
		t.Fatalf("machines: %+v, want %+v", ci.Machines, want)
	}
	// build-3's samples count its 5 runners; 2 of them are in ci.
	if online, busy := peak(ci); online != 10 || busy != 10 {
		t.Fatalf("scoped series peak %v/%v, want 10/10", online, busy)
	}
	if ci.UtilizationPct == nil || *ci.UtilizationPct != 100 {
		t.Fatalf("scoped utilization %v", ci.UtilizationPct)
	}
	release := overview("runner_groups=acme:2")
	if release.Runners.Total != 3 || release.Machines.Total != 1 {
		t.Fatalf("release: %+v %+v", release.Runners, release.Machines)
	}
	if online, _ := peak(release); online != 3 {
		t.Fatalf("release series peak %v, want 3", online)
	}
	// Under a project filter too, the scoped numbers leave fleet_wide.
	filtered := overview("repos=acme/web&runner_groups=acme:1")
	if filtered.Runners.Total != 10 || slices.Contains(filtered.FleetWide, "runners") {
		t.Fatalf("project + group: %+v %v", filtered.Runners, filtered.FleetWide)
	}
}

func TestRunnerGroupMemberByIDOrName(t *testing.T) {
	inv := runnerGroupsInventory{
		members: map[string]map[int64]runnerGroupMember{
			"acme":  {7: {key: "acme:1", fresh: true}, 8: {key: "acme:1", fresh: true}, 9: {key: "acme:1", fresh: true}},
			"other": {7: {key: "other:1", fresh: true}},
		},
		names: map[string]map[string]int64{"acme": {"a": 7, "b": 8, "dup": -1}, "other": {"x": 7}},
	}
	for _, tc := range []struct {
		owner, name string
		id          int64
		want        string
	}{
		{"acme", "zzz", 7, "acme:1"}, // exact id wins over any name
		{"acme", "a", 0, "acme:1"},   // no id: by name
		{"acme", "a", 99, ""},        // a conflicting id never falls back to the name
		{"other", "a", 0, ""},        // a name in another owner never matches
		{"acme", "dup", 0, ""},       // an ambiguous name never matches
		{"acme", "", 0, ""},
	} {
		if got := inv.member(tc.owner, tc.id, tc.name).key; got != tc.want {
			t.Errorf("member(%q, %d, %q) = %q, want %q", tc.owner, tc.id, tc.name, got, tc.want)
		}
	}
	// An id another fleet runner reported is never taken by name.
	fleet := []store.RunnerLabelSnapshot{
		{MachineID: "m1", Scope: "acme", RunnerID: 7, Name: "renamed", Serving: true, Current: true, Listener: true},
		{MachineID: "m2", Scope: "acme", Name: "a", Serving: true, Current: true, Listener: true},
		{MachineID: "m2", Scope: "acme", Name: "b", Serving: true, Current: true, Listener: true},
		{MachineID: "m3", ServiceHint: "acme", Name: "b", Serving: true, Current: true, Listener: true},
	}
	inv.watched = map[string][]string{}
	got := runnerLabelInventory(fleet, nil, nil, map[string]bool{"acme:1": true}, inv)
	if got.Matching.Total != 3 || got.ByMachine["m1"].Total != 1 || got.ByMachine["m2"].Total != 1 || got.ByMachine["m3"].Total != 1 {
		t.Fatalf("claimed id or service owner: %+v", got)
	}
}
