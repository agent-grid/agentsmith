package server

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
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
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/actions/runs"):
			fmt.Fprint(w, `{"total_count":0,"workflow_runs":[]}`)
		case strings.HasSuffix(r.URL.Path, "/actions/runners"):
			fmt.Fprint(w, `{"total_count":0,"runners":[]}`)
		case strings.HasPrefix(r.URL.Path, "/repos/"):
			fmt.Fprintf(w, `{"id":100,"full_name":%q,"owner":{"type":"Organization"},"default_branch":"main"}`, strings.TrimPrefix(r.URL.Path, "/repos/"))
		case r.URL.Path == "/orgs/other/actions/runner-groups":
			// An owner whose groups are never readable: never verified.
			w.WriteHeader(http.StatusForbidden)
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
	configurePollTest(t, e.srv, fake.URL, "asa_TESTPOLL", []string{"acme/web", "other/api"})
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
	// A fleet-wide queue sample: 3 idle runners couldn't take waiting jobs.
	if err := e.st.AddQueueSample(t.Context(), store.QueueSample{T: e.now().Add(-time.Minute), Waiting: 2, IdleCantTake: 3}, nil); err != nil {
		t.Fatal(err)
	}
	cantTake := func(ov api.Overview) (n int) {
		for _, p := range ov.Timeseries {
			if p.IdleCantTake != nil {
				n = max(n, *p.IdleCantTake)
			}
		}
		return
	}
	all := overview("")
	if all.RunnerScope != nil || all.Runners.Total != 13 || all.Machines.Total != 3 {
		t.Fatalf("unscoped: %+v %+v %+v", all.RunnerScope, all.Runners, all.Machines)
	}
	if online, busy := peak(all); online != 13 || busy != 13 || cantTake(all) != 3 {
		t.Fatalf("unscoped series peak %v/%v, idle can't take %d", online, busy, cantTake(all))
	}

	matching := decode[api.RunnerLabels](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/runner-labels?runner_groups=acme:1", nil))
	if want := (api.RunnerLabelCounts{Total: 10, Online: 10, Busy: 4}); matching.Matching != want {
		t.Fatalf("matching runners now: %+v, want %+v", matching.Matching, want)
	}
	// Seven are busy, none on the second machine. A runner filter does not
	// narrow the jobs, so not the busy runners here either.
	if want := (api.LiveRunners{Busy: 7, IdleMachines: 1}); all.LiveRunners == nil || *all.LiveRunners != want {
		t.Fatalf("live runners: %+v, want %+v", all.LiveRunners, want)
	}
	ci := overview("runner_groups=acme:1")
	if ci.LiveRunners == nil || *ci.LiveRunners != *all.LiveRunners {
		t.Fatalf("live runners under a runner filter: %+v", ci.LiveRunners)
	}
	s := ci.RunnerScope
	if s == nil || !s.Scoped || s.GroupsStatus != "partial" || s.SharedMachines != 1 ||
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
	// idle_cant_take is known fleet-wide only: never shown as ci's.
	for _, p := range ci.Timeseries {
		if p.IdleCantTake != nil {
			t.Fatalf("scoped series kept fleet-wide idle_cant_take at %v: %d", p.T, *p.IdleCantTake)
		}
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
	// "other" was never verified: its membership is unknown, so the numbers
	// stay fleet-wide and say so, never a confirmed 0 of 0.
	if other := overview("runner_groups=other:1"); other.RunnerScope == nil || other.RunnerScope.Scoped ||
		other.RunnerScope.GroupsStatus != "partial" || other.Runners.Total != 13 {
		t.Fatalf("unverified owner: %+v %+v", other.RunnerScope, other.Runners)
	}
	// A group a verified owner doesn't have (removed or empty): a real zero.
	if gone := overview("runner_groups=acme:99"); gone.RunnerScope == nil || !gone.RunnerScope.Scoped ||
		gone.Runners.Total != 0 || gone.Machines.Total != 0 {
		t.Fatalf("missing group: %+v %+v %+v", gone.RunnerScope, gone.Runners, gone.Machines)
	}
	// Labels alone scope too.
	if lab := overview("runner_labels=Self-Hosted"); lab.RunnerScope == nil || !lab.RunnerScope.Scoped ||
		lab.RunnerScope.GroupsStatus != "" || lab.Runners.Total != 13 {
		t.Fatalf("label scope: %+v %+v", lab.RunnerScope, lab.Runners)
	}
	if none := overview("runner_labels=gpu"); none.Runners.Total != 0 || none.Machines.Total != 0 {
		t.Fatalf("unmatched label: %+v %+v", none.Runners, none.Machines)
	}
	for _, bad := range []string{"runner_groups=acme:0", "runner_groups=acme/web:1", "runner_groups=acme:1,",
		"runner_labels=l0,l1,l2,l3,l4,l5,l6,l7,l8,l9,l10,l11,l12,l13,l14,l15,l16,l17,l18,l19,l20"} {
		e.mustStatus(http.StatusBadRequest, "GET", "/api/ui/overview?window=1h&"+bad, nil)
	}
	// Membership goes stale: the last verified membership still scopes,
	// with live counts, labelled stale; never 0 of 0.
	e.advance(2 * runnerGroupRefreshInterval)
	beat()
	stale := overview("runner_groups=acme:1")
	if s := stale.RunnerScope; s == nil || !s.Scoped || s.GroupsStatus != "stale" {
		t.Fatalf("stale scope: %+v", s)
	}
	if want := (api.Counts{Total: 10, Online: 10, Busy: 4}); stale.Runners != want {
		t.Fatalf("stale runners: %+v, want %+v", stale.Runners, want)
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
	// A name match must stand for one GitHub runner (fleet runners below
	// have no id unless set).
	inv.members["acme"][10] = runnerGroupMember{key: "acme:1", fresh: true}
	inv.names["acme"]["c"] = 10
	inv.members["acme-web"] = map[int64]runnerGroupMember{5: {key: "acme-web:1", fresh: true}}
	inv.names["acme-web"] = map[string]int64{"w": 5}
	inv.watched = map[string][]string{"acme": {"acme/web"}}
	run := func(machine, scope, hint, name string, id int64) store.RunnerLabelSnapshot {
		return store.RunnerLabelSnapshot{MachineID: machine, Scope: scope, ServiceHint: hint, RunnerID: id, Name: name,
			Serving: true, Current: true, Listener: true}
	}
	for _, tc := range []struct {
		name  string
		fleet []store.RunnerLabelSnapshot
		want  int
	}{
		{"unique name", []store.RunnerLabelSnapshot{run("m1", "acme", "", "c", 0)}, 1},
		// The member's id reported by another runner: that runner is it.
		{"claimed id", []store.RunnerLabelSnapshot{run("m1", "acme", "", "renamed", 7), run("m2", "acme", "", "a", 0)}, 1},
		// A re-registration's old row, or a service identity, with the same
		// owner and name: either could be the member, so neither counts.
		{"two rows, one name", []store.RunnerLabelSnapshot{run("m1", "acme", "", "c", 0), run("m2", "acme", "", "c", 0)}, 0},
		{"config and service rows", []store.RunnerLabelSnapshot{run("m1", "acme", "", "c", 0), run("m2", "", "acme", "c", 0)}, 0},
		// "acme-web" is also acme/web's flattened systemd slug.
		{"flattened repo slug", []store.RunnerLabelSnapshot{run("m1", "acme-web", "", "w", 0)}, 0},
		{"service owner", []store.RunnerLabelSnapshot{run("m1", "", "acme", "c", 0)}, 1},
	} {
		groups := map[string]bool{"acme:1": true, "acme-web:1": true}
		if got := runnerLabelInventory(placeRunners(tc.fleet, inv), nil, nil, groups, inv).Matching.Total; got != tc.want {
			t.Errorf("%s: %d matching, want %d", tc.name, got, tc.want)
		}
	}
}
