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

// setGPU reports build-1's org runner again, busy or idle, now with its
// labels, so it matches with or without a group inventory.
func (f *orgBusyFixture) setGPU(t *testing.T, busy bool) {
	t.Helper()
	h := testHost("build-1")
	h.OS, h.Arch, h.Cores, h.MemTotal = "linux", "amd64", 8, 16<<30
	if code, out := f.e.heartbeat(f.build.AgentToken, api.Heartbeat{SentAt: f.e.now(), Host: h, RunnersOK: true, Runners: []api.RunnerState{
		{RootHash: "b00000000001", Name: "build-1-gpu", Scope: "acme", Labels: []string{"gpu"}, Listener: true, Busy: busy}}}); code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, out)
	}
}

// saveGroups stores acme's group discovery as a poll with the configured
// token would have: complete, now, and open to acme/web. change (may be
// nil) spoils it.
func (f *orgBusyFixture) saveGroups(t *testing.T, change func(*store.RunnerGroupSnapshot)) {
	t.Helper()
	const token = "asa_TESTPOLL"
	if err := f.e.st.PutSecret(t.Context(), store.SecretGitHubToken, token); err != nil {
		t.Fatal(err)
	}
	snap := store.RunnerGroupSnapshot{AttemptAt: f.e.now(), Credential: budgetKey(token), Watched: []string{"acme/web"}, LastOK: true,
		Groups: []store.RunnerGroup{{ID: 7, Name: "gpu", Repos: []string{"acme/web"},
			Members: map[int64][]string{101: {"self-hosted", "Linux", "X64", "gpu"}}, Names: map[int64]string{101: "build-1-gpu"}}}}
	if change != nil {
		change(&snap)
	}
	if err := f.e.st.SaveRunnerGroups(t.Context(), "acme", snap); err != nil {
		t.Fatal(err)
	}
}

// orgAnswers is how every view describes the gpu jobs and build-1's org
// runner: they share one matcher, so they must agree.
func (f *orgBusyFixture) orgAnswers(t *testing.T) string {
	t.Helper()
	ov := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
	g, w, c := ov.Waiting.Groups[0], ov.Waiting, ov.Capability[0]
	rt := decode[api.Routing](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/repos/acme/web/routing", nil)).Items[0]
	var mw api.MachineWaiting
	for _, m := range decode[api.List[api.Machine]](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/machines", nil)).Items {
		if m.ID == f.build.MachineID && m.Waiting != nil {
			mw = *m.Waiting
		}
	}
	sum := structured(t, callTool(t, f.e.srv, "fleet_summary", map[string]any{"window": "24h"}))
	row := sum["capability"].([]any)[0].(map[string]any)
	mg := sum["waiting"].(map[string]any)["groups"].([]any)[0].(map[string]any)
	n := func(v any) any {
		if v == nil { // absent when 0
			return 0
		}
		return v
	}
	return fmt.Sprintf("%s able %d/%d possible %d/%d on %d+%d machines; idle can %d may %d; row %d/%d+%d/%d waiting %d+%d/%d unmatched %d idle %d; routing %d+%d; machine %d/%d+%d/%d; mcp %v/%v+%v/%v waiting %v+%v/%v group %v/%v+%v/%v",
		g.Cause, g.Eligible, g.EligibleBusy, g.Possible, g.PossibleBusy, len(g.Matching), len(g.PossibleMatching), w.IdleCanTake, w.IdlePossible,
		c.Runners, c.Busy, c.Possible, c.PossibleBusy, c.WaitingRunners, c.WaitingPossible, c.WaitingPossibleBusy, c.WaitingUnmatched, c.IdleCanTake,
		rt.EligibleRunners, rt.PossibleRunners, mw.MatchRunners, mw.MatchBusy, mw.PossibleRunners, mw.PossibleBusy,
		row["runners"], row["busy"], n(row["possible"]), n(row["possible_busy"]), row["waiting_runners"], n(row["waiting_possible"]), n(row["waiting_possible_busy"]),
		mg["eligible"], mg["eligible_busy"], mg["possible"], mg["possible_busy"])
}

const (
	orgAbleBusy = "busy able 1/1 possible 0/0 on 1+0 machines; idle can 0 may 0; row 1/1+0/0 waiting 1+0/0 unmatched 0 idle 0; routing 1+0; machine 1/1+0/0; mcp 1/1+0/0 waiting 1+0/0 group 1/1+0/0"
	orgAbleIdle = "idle_match able 1/0 possible 0/0 on 1+0 machines; idle can 1 may 0; row 1/0+0/0 waiting 1+0/0 unmatched 0 idle 1; routing 1+0; machine 1/0+0/0; mcp 1/0+0/0 waiting 1+0/0 group 1/0+0/0"
	orgMayBusy  = "org_only able 0/0 possible 1/1 on 0+1 machines; idle can 0 may 0; row 0/0+1/1 waiting 0+1/1 unmatched 2 idle 0; routing 0+1; machine 0/0+1/1; mcp 0/0+1/1 waiting 0+1/1 group 0/0+1/1"
	orgMayIdle  = "org_only able 0/0 possible 1/0 on 0+1 machines; idle can 0 may 1; row 0/0+1/0 waiting 0+1/0 unmatched 2 idle 0; routing 0+1; machine 0/0+1/0; mcp 0/0+1/0 waiting 0+1/0 group 0/0+1/0"
)

// #499: an org runner whose runner group GitHub verified, freshly, to allow
// the job's repo can take the job, in every view.
func TestOrgRunnerVerifiedAccessIsAble(t *testing.T) {
	f := newOrgBusyFixture(t, false)
	f.saveGroups(t, nil)
	for _, busy := range []bool{true, false} {
		f.setGPU(t, busy)
		want := orgAbleIdle
		if busy {
			want = orgAbleBusy
		}
		if got := f.orgAnswers(t); got != want {
			t.Errorf("busy %v:\n got %s\nwant %s", busy, got, want)
		}
	}
}

// Without fresh, matched evidence that names the repo, the same runner stays
// possible, with whether it is busy.
func TestOrgRunnerUnverifiedAccessStaysPossible(t *testing.T) {
	for name, setup := range map[string]func(*testing.T, *orgBusyFixture){
		"no discovery": func(*testing.T, *orgBusyFixture) {},
		"expired": func(t *testing.T, f *orgBusyFixture) {
			f.saveGroups(t, func(s *store.RunnerGroupSnapshot) { s.AttemptAt = s.AttemptAt.Add(-time.Hour) })
		},
		"last refresh failed": func(t *testing.T, f *orgBusyFixture) {
			f.saveGroups(t, nil)
			f.saveGroups(t, func(s *store.RunnerGroupSnapshot) { s.LastOK, s.Groups = false, nil })
		},
		"read with another credential": func(t *testing.T, f *orgBusyFixture) {
			f.saveGroups(t, func(s *store.RunnerGroupSnapshot) { s.Credential = budgetKey("asa_TESTOTHER") })
		},
		"read for other watched repos": func(t *testing.T, f *orgBusyFixture) {
			f.saveGroups(t, func(s *store.RunnerGroupSnapshot) { s.Watched = []string{"acme/api", "acme/web"} })
		},
		"group not verified for the repo": func(t *testing.T, f *orgBusyFixture) {
			f.saveGroups(t, func(s *store.RunnerGroupSnapshot) { s.Groups[0].Repos = nil })
		},
		"no member with its name": func(t *testing.T, f *orgBusyFixture) {
			f.saveGroups(t, func(s *store.RunnerGroupSnapshot) { s.Groups[0].Names[101] = "build-9-gpu" })
		},
		"two members with its name": func(t *testing.T, f *orgBusyFixture) {
			f.saveGroups(t, func(s *store.RunnerGroupSnapshot) {
				s.Groups[0].Members[102], s.Groups[0].Names[102] = s.Groups[0].Members[101], "build-1-gpu"
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOrgBusyFixture(t, false)
			setup(t, f)
			for _, busy := range []bool{true, false} {
				f.setGPU(t, busy)
				want := orgMayIdle
				if busy {
					want = orgMayBusy
				}
				switch name { // nothing gives its labels, either
				case "no discovery", "no member with its name", "two members with its name":
					want = strings.Replace(want, "org_only", "runner_labels_unknown", 1)
				}
				if got := f.orgAnswers(t); got != want {
					t.Errorf("busy %v:\n got %s\nwant %s", busy, got, want)
				}
			}
		})
	}
}

// A fleet of org runners only, in two groups, matched by GitHub runner id:
// group ci is verified for acme/web, group lab for no watched repo. Each row
// counts the first as able and the second as possible, busy and idle apart.
func TestOrgFleetCapability(t *testing.T) {
	f := newOrgBusyFixture(t, false) // two gpu jobs wait, 15 and 14 minutes
	now := f.e.now()
	h := testHost("build-1")
	h.OS, h.Arch = "linux", "amd64"
	members := map[bool]map[int64][]string{true: {}, false: {}} // by verified
	var runners []api.RunnerState
	for i, r := range []struct {
		label          string
		verified, busy bool
	}{{"size-s", true, true}, {"size-s", true, false}, {"mac-ci", true, true}, {"gpu", false, true}, {"gpu", false, false}, {"big", false, true}, {"bench", false, false}} {
		id := int64(501 + i)
		members[r.verified][id] = []string{"self-hosted", "Linux", "X64", r.label}
		runners = append(runners, api.RunnerState{RootHash: fmt.Sprintf("%012x", id), Name: fmt.Sprintf("build-1-%d", i), Scope: "acme",
			GitHubRunnerID: id, Listener: true, Busy: r.busy})
	}
	if code, out := f.e.heartbeat(f.build.AgentToken, api.Heartbeat{SentAt: now, Host: h, RunnersOK: true, Runners: runners}); code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, out)
	}
	f.saveGroups(t, func(s *store.RunnerGroupSnapshot) {
		s.Groups = []store.RunnerGroup{{ID: 21, Name: "ci", Repos: []string{"acme/web"}, Members: members[true]}, {ID: 22, Name: "lab", Members: members[false]}}
	})
	for i, j := range []struct {
		label  string
		min    int
		queued bool
	}{{"mac-ci", 9, true}, {"big", 5, true}, {"size-s", 50, false}, {"bench", 40, false}} {
		status, ranOn := "completed", "fleet"
		if j.queued {
			status, ranOn = "queued", ""
		}
		if _, err := f.e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, created_at, labels_json, synced_at, ran_on)
			VALUES (?, 1, 'acme/web', 'CI', 'test', ?, ?, ?, ?, ?)`, 800+i, status, now.Add(-time.Duration(j.min)*time.Minute).Unix(),
			fmt.Sprintf(`["self-hosted",%q]`, j.label), now.Unix(), ranOn); err != nil {
			t.Fatal(err)
		}
	}
	ov := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
	want := []string{
		"gpu able 0/0 possible 2/1 waiting 2: 0+2/1 unmatched 2",
		"mac-ci able 1/1 possible 0/0 waiting 1: 1+0/0 unmatched 0",
		"big able 0/0 possible 1/1 waiting 1: 0+1/1 unmatched 1",
		"size-s able 2/1 possible 0/0 waiting 0: 0+0/0 unmatched 0",
		"bench able 0/0 possible 1/0 waiting 0: 0+0/0 unmatched 0",
	}
	got := map[string]bool{}
	for _, c := range ov.Capability {
		got[fmt.Sprintf("%s able %d/%d possible %d/%d waiting %d: %d+%d/%d unmatched %d", c.Labels[1], c.Runners, c.Busy, c.Possible, c.PossibleBusy,
			c.Waiting, c.WaitingRunners, c.WaitingPossible, c.WaitingPossibleBusy, c.WaitingUnmatched)] = true
	}
	for _, w := range want {
		if !got[w] {
			t.Errorf("missing row %q in %v", w, got)
		}
	}
	if len(ov.Capability) != len(want) {
		t.Errorf("%d rows, want %d", len(ov.Capability), len(want))
	}
}

// A machine with both kinds counts them apart: the possible org runner is
// neither eligible nor dropped.
func TestRouteLineEligibleBesidePossible(t *testing.T) {
	gpu := []string{"self-hosted", "gpu"}
	line := routeLine(routeMachine{current: true, runners: []routeRunner{{labels: gpu}, {labels: gpu, possible: true}, {labels: gpu[:1], possible: true}}}, gpu)
	if line.EligibleRunners != 1 || line.PossibleRunners != 1 || line.Reason != "" {
		t.Fatalf("line: %+v", line)
	}
}
