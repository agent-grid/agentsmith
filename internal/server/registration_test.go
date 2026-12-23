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
)

// #501: build-1's release runner is an org runner of acme on GitHub, with
// custom labels only (no self-hosted), but its observe entry names a repo, so
// the agent reports it as registered to acme/web. One acme/web job waits for
// its label.
func newReportedRepoFixture(t *testing.T) *orgBusyFixture {
	t.Helper()
	f := newOrgBusyFixture(t, false)
	if _, err := f.e.st.DB.Exec(`UPDATE jobs SET labels_json = '["release-linux"]'`); err != nil {
		t.Fatal(err)
	}
	f.beatRelease(t, api.RunnerState{})
	return f
}

// beatRelease reports the release runner; more changes what the agent says.
func (f *orgBusyFixture) beatRelease(t *testing.T, more api.RunnerState, others ...api.RunnerState) {
	t.Helper()
	h := testHost("build-1")
	h.OS, h.Arch, h.Cores, h.MemTotal = "linux", "amd64", 8, 16<<30
	r := api.RunnerState{RootHash: "b00000000001", Name: "build-1-release", Scope: "acme/web", GitHubRunnerID: 101, IdentitySource: "observe", Listener: true}
	if more.Name != "" {
		r.Name = more.Name
	}
	if more.Scope != "" {
		r.Scope = more.Scope
	}
	r.Busy, r.Managed, r.Labels = more.Busy, more.Managed, more.Labels
	if code, out := f.e.heartbeat(f.build.AgentToken, api.Heartbeat{SentAt: f.e.now(), Host: h, RunnersOK: true, Runners: append([]api.RunnerState{r}, others...)}); code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, out)
	}
}

func (f *orgBusyFixture) saveReleaseGroup(t *testing.T, change func(*store.RunnerGroupSnapshot)) {
	t.Helper()
	f.saveGroups(t, func(s *store.RunnerGroupSnapshot) {
		s.Groups = []store.RunnerGroup{{ID: 9, Name: "release", Repos: []string{"acme/web"},
			Members: map[int64][]string{101: {"release-linux", "signing"}}, Names: map[int64]string{101: "build-1-release"}}}
		if change != nil {
			change(s)
		}
	})
}

// GitHub's org runner group membership of the exact runner id wins over the
// repo the agent reports, in every view; stale, the runner is possible, never
// a label mismatch.
func TestReportedRepoRunnerIsOrgRunner(t *testing.T) {
	f := newReportedRepoFixture(t)
	f.saveReleaseGroup(t, nil)
	if got := f.orgAnswers(t); got != orgAbleIdle {
		t.Errorf("fresh:\n got %s\nwant %s", got, orgAbleIdle)
	}
	ov := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
	if ov.Runners.Reserved != 1 || fmt.Sprint(ov.Waiting.ReservedLabels) != "[release-linux]" {
		t.Errorf("reserved %d %v", ov.Runners.Reserved, ov.Waiting.ReservedLabels)
	}
	f.saveReleaseGroup(t, func(s *store.RunnerGroupSnapshot) { s.AttemptAt = s.AttemptAt.Add(time.Second); s.Credential = "other" })
	if got := f.orgAnswers(t); got != orgMayIdle {
		t.Errorf("stale:\n got %s\nwant %s", got, orgMayIdle)
	}
}

// A repo's runner ids and its org's are separate numbers. Another runner with
// the same id, in the repo's own list or claimed by another fleet runner, is
// never this one: the org runner keeps its scope and its own labels.
func TestReportedRepoRunnerIDCollision(t *testing.T) {
	for name, c := range map[string]struct {
		setup func(*testing.T, *orgBusyFixture)
		want  string
	}{
		"the repo's own runner": {func(t *testing.T, f *orgBusyFixture) {
			f.listRunner(t, 101, "web-ci", `["self-hosted","Linux","X64"]`)
		}, orgAbleIdle},
		// The other one's own labels are not known, so Routing counts it apart.
		"another org runner's claim": {func(t *testing.T, f *orgBusyFixture) {
			f.beatRelease(t, api.RunnerState{}, api.RunnerState{RootHash: "b00000000002", Name: "build-1-other", Scope: "acme", GitHubRunnerID: 101})
		}, strings.Replace(orgAbleIdle, "routing 1+0", "routing 1+1", 1)},
	} {
		t.Run(name, func(t *testing.T) {
			f := newReportedRepoFixture(t)
			f.saveReleaseGroup(t, nil)
			f.e.advance(time.Second)
			c.setup(t, f)
			if got := f.orgAnswers(t); got != c.want {
				t.Errorf("\n got %s\nwant %s", got, c.want)
			}
			if ov := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil)); ov.Runners.Reserved != 1 {
				t.Errorf("reserved %d", ov.Runners.Reserved)
			}
			for _, r := range decode[api.MachineDetail](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/machines/"+f.build.MachineID, nil)).RunnerList {
				if r.Name == "build-1-release" && (r.GitHubScope != "acme" || fmt.Sprint(r.GitHubLabels) != "[release-linux signing]") {
					t.Errorf("machine page: %q %v", r.GitHubScope, r.GitHubLabels)
				}
			}
			for q, want := range map[string]int{"runner_labels=release-linux": 1, "runner_labels=release-linux&repos=acme/web": 1, "runner_groups=acme:9": 1, "runner_labels=self-hosted,x64&repos=acme/web": 0} {
				if got := decode[api.RunnerLabels](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/runner-labels?"+q, nil)).ByMachine[f.build.MachineID]; got.Total != want {
					t.Errorf("%s: %+v, want total %d", q, got, want)
				}
			}
		})
	}
}

// Without the org's record, the other runner's labels are still not this
// one's: they are not known.
func TestRunnerIDOfAnotherRunnerInRepoList(t *testing.T) {
	f := newReportedRepoFixture(t)
	f.listRunner(t, 101, "web-ci", `["self-hosted","release-linux"]`)
	if got := f.orgAnswers(t); got != unknownIdle {
		t.Errorf("\n got %s\nwant %s", got, unknownIdle)
	}
}

// An org runner's id is no match for a group member GitHub names differently.
func TestOrgRunnerIDOfAnotherMember(t *testing.T) {
	f := newReportedRepoFixture(t)
	f.beatRelease(t, api.RunnerState{Scope: "acme"})
	f.saveReleaseGroup(t, func(s *store.RunnerGroupSnapshot) { s.Groups[0].Names[101] = "build-9" })
	if got := f.orgAnswers(t); got != unknownIdle {
		t.Errorf("\n got %s\nwant %s", got, unknownIdle)
	}
}

// listRunner puts a runner in GitHub's runner list of acme/web.
func (f *orgBusyFixture) listRunner(t *testing.T, id int, name, labels string) {
	t.Helper()
	if _, err := f.e.st.DB.Exec(`INSERT INTO gh_runners (repo, id, name, os, status, busy, labels_json, seen_at)
		VALUES ('acme/web', ?, ?, 'linux', 'online', 0, ?, ?)`, id, name, labels, f.e.now().Unix()); err != nil {
		t.Fatal(err)
	}
}

// A runner in a project only through its group, with stale evidence: the
// label and group filters keep the agent's state and count its membership as
// last known (#507); Routing says it is not known to serve the project.
func TestProjectFilterStaleGroup(t *testing.T) {
	f := newReportedRepoFixture(t)
	f.saveReleaseGroup(t, func(s *store.RunnerGroupSnapshot) { s.Credential = "other" })
	for q, want := range map[string]api.RunnerLabelCounts{
		"runner_labels=release-linux&repos=acme/web": {Total: 1, Online: 1, Reserved: 1, MembershipLastKnown: 1},
		"runner_groups=acme:9&repos=acme/web":        {Total: 1, Online: 1, Reserved: 1, MembershipLastKnown: 1},
		"runner_labels=release-linux":                {Total: 1, Online: 1, Reserved: 1},
	} {
		if got := decode[api.RunnerLabels](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/runner-labels?"+q, nil)).ByMachine[f.build.MachineID]; got != want {
			t.Errorf("%s: %+v, want %+v", q, got, want)
		}
	}
	if got := f.orgAnswers(t); got != orgMayIdle {
		t.Errorf("\n got %s\nwant %s", got, orgMayIdle)
	}
}

// Machines' project filter goes by where GitHub has the runner too: the
// machine serves the repos its group is verified to allow, not the reported
// one, and with stale evidence neither for sure.
func TestReportedRepoRunnerServes(t *testing.T) {
	f := newReportedRepoFixture(t)
	f.e.watch("acme/web", "acme/api")
	f.beatRelease(t, api.RunnerState{Scope: "acme/api"})
	check := func(when string, want map[string]bool) {
		t.Helper()
		for repo, serves := range want {
			for _, m := range decode[api.List[api.Machine]](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/machines?repos="+repo, nil)).Items {
				if m.ID == f.build.MachineID && (m.ServesFilter == nil || *m.ServesFilter != serves) {
					t.Errorf("%s, %s: want serves_filter %v", when, repo, serves)
				}
			}
		}
	}
	check("no group evidence", map[string]bool{"acme/web": false, "acme/api": true})
	watched := func(s *store.RunnerGroupSnapshot) { s.Watched = []string{"acme/api", "acme/web"} }
	f.saveReleaseGroup(t, watched)
	check("listed by the org", map[string]bool{"acme/web": true, "acme/api": false})
	f.saveReleaseGroup(t, func(s *store.RunnerGroupSnapshot) { watched(s); s.Credential = "other" })
	check("stale", map[string]bool{"acme/web": false, "acme/api": false})
}

// The same for a repo's runner list: an empty set is this runner's, observed
// or registered by AgentSmith, and neither what the agent reports nor its
// past jobs come back.
func TestConfirmedEmptyLabelsInRepoList(t *testing.T) {
	for _, managed := range []bool{false, true} {
		f := newReportedRepoFixture(t)
		f.beatRelease(t, api.RunnerState{Managed: managed, Labels: []string{"release-linux"}})
		f.ranJob(t, 801, "acme/web", "build-1-release", 101, `["release-linux"]`, time.Hour)
		f.listRunner(t, 101, "build-1-release", `[]`)
		for _, m := range decode[api.Routing](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/repos/acme/web/routing", nil)).Items[0].Machines {
			if m.MachineID == f.build.MachineID && (m.Reason != "label_mismatch" || m.EligibleRunners+m.PossibleRunners != 0) {
				t.Errorf("managed %v: routing %+v", managed, m)
			}
		}
		got := decode[api.RunnerLabels](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/runner-labels?runner_labels=release-linux", nil))
		if c := got.ByMachine[f.build.MachineID]; c != (api.RunnerLabelCounts{}) || slices.Contains(got.Options, "release-linux") {
			t.Errorf("managed %v: filter %+v, options %v", managed, c, got.Options)
		}
	}
}

// An empty label set GitHub gave is known, in Routing as in the label filter:
// the runner lacks the label. One GitHub left out is not known.
func TestConfirmedEmptyLabels(t *testing.T) {
	for name, c := range map[string]struct {
		labels   []string
		reason   string
		possible int
	}{
		"empty":      {[]string{}, "label_mismatch", 0},
		"unreported": {nil, "labels_unknown", 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := newReportedRepoFixture(t)
			f.saveReleaseGroup(t, func(s *store.RunnerGroupSnapshot) { s.Groups[0].Members[101] = c.labels })
			rt := decode[api.Routing](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/repos/acme/web/routing", nil)).Items[0]
			if rt.EligibleRunners != 0 || rt.PossibleRunners != c.possible {
				t.Errorf("routing %d+%d", rt.EligibleRunners, rt.PossibleRunners)
			}
			for _, m := range rt.Machines {
				if m.MachineID == f.build.MachineID && m.Reason != c.reason {
					t.Errorf("reason %q, want %q", m.Reason, c.reason)
				}
			}
			got := decode[api.RunnerLabels](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/runner-labels?runner_labels=release-linux", nil)).ByMachine[f.build.MachineID]
			if got.Total != 0 || got.LabelsUnknown != c.possible {
				t.Errorf("filter %+v", got)
			}
		})
	}
}

// The Runner labels filter and the runner group filter find it by GitHub's
// record too, under its repo as well as on its own.
func TestReportedRepoRunnerFilters(t *testing.T) {
	f := newReportedRepoFixture(t)
	f.saveReleaseGroup(t, nil)
	for _, q := range []string{"runner_labels=release-linux,signing", "runner_labels=release-linux&repos=acme/web", "runner_groups=acme:9", "runner_groups=acme:9&repos=acme/web"} {
		want := api.RunnerLabelCounts{Total: 1, Online: 1, Reserved: 1}
		if !strings.Contains(q, "acme") {
			want.LabelsUnknown = 2 // win-1's, registered nobody knows where
		}
		if got := decode[api.RunnerLabels](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/runner-labels?"+q, nil)).Matching; got != want {
			t.Errorf("%s: %+v", q, got)
		}
	}
}

// Only an exact, unambiguous id overrides what the agent reports.
func TestReportedRepoRunnerNotOverridden(t *testing.T) {
	for name, setup := range map[string]func(*testing.T, *orgBusyFixture){
		"the repo's list has it": func(t *testing.T, f *orgBusyFixture) { f.listRunner(t, 101, "build-1-release", `["other"]`) },
		"another id in the group": func(t *testing.T, f *orgBusyFixture) {
			f.saveReleaseGroup(t, func(s *store.RunnerGroupSnapshot) {
				s.Groups[0].Members = map[int64][]string{102: {"release-linux"}}
				s.Groups[0].Names = map[int64]string{102: "build-1-release"}
			})
		},
		"same id, another name": func(t *testing.T, f *orgBusyFixture) {
			f.saveReleaseGroup(t, func(s *store.RunnerGroupSnapshot) { s.Groups[0].Names[101] = "build-9" })
		},
		"another owner's repo": func(t *testing.T, f *orgBusyFixture) { f.beatRelease(t, api.RunnerState{Scope: "zeta/web"}) },
		"two runners claim the id": func(t *testing.T, f *orgBusyFixture) {
			f.beatRelease(t, api.RunnerState{}, api.RunnerState{RootHash: "b00000000002", Name: "build-1-release", Scope: "acme/web", GitHubRunnerID: 101, Listener: true})
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newReportedRepoFixture(t)
			f.saveReleaseGroup(t, nil)
			f.e.advance(time.Second)
			setup(t, f)
			machines, _, err := f.e.srv.loadFleet(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range machines {
				for _, r := range m.runners {
					if m.row.ID == f.build.MachineID && r.name == "build-1-release" && r.listener && r.scope != "acme/web" && r.scope != "zeta/web" {
						t.Errorf("scope %q", r.scope)
					}
				}
			}
		})
	}
}
