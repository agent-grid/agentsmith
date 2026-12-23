package server

import (
	"fmt"
	"net/http"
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
	listed := func(t *testing.T, f *orgBusyFixture, id int) {
		if _, err := f.e.st.DB.Exec(`INSERT INTO gh_runners (repo, id, name, os, status, busy, labels_json, seen_at)
			VALUES ('acme/web', ?, 'build-1-release', 'linux', 'online', 0, '["other"]', ?)`, id, f.e.now().Unix()); err != nil {
			t.Fatal(err)
		}
	}
	for name, setup := range map[string]func(*testing.T, *orgBusyFixture){
		"the repo's list has it": func(t *testing.T, f *orgBusyFixture) { listed(t, f, 101) },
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
			f.beatRelease(t, api.RunnerState{}, api.RunnerState{RootHash: "b00000000002", Name: "build-1-other", Scope: "acme", GitHubRunnerID: 101})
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
