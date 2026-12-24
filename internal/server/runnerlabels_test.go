package server

import (
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
)

func TestRunnerLabelFilter(t *testing.T) {
	f := newWaitingFixture(t)
	rf := &routingFixture{e: f.e}
	rf.beat(f.build1, "linux", "amd64",
		api.RunnerState{RootHash: "ccccccccccc1", Name: "build-1-a", Scope: "acme/web", GitHubRunnerID: 1, Listener: true, Labels: []string{"Fast"}},
		api.RunnerState{RootHash: "ccccccccccc2", Name: "build-1-b", Scope: "acme/web", Listener: true, Labels: []string{"Linux"}},
		api.RunnerState{RootHash: "ccccccccccc3", Name: "build-1-c", Scope: "acme/api", Listener: true, Labels: []string{"fast", "LINUX"}},
		api.RunnerState{RootHash: "ccccccccccc4", Name: "build-1-d", Scope: "acme", Listener: true, Labels: []string{"fast", "linux"}},
	)
	rf.beat(f.build2, "linux", "amd64",
		api.RunnerState{RootHash: "ddddddddddd1", Name: "build-1-a", Scope: "acme/web", Labels: []string{"fast", "Linux"}},
	)
	runners := decode[[]github.Runner](t, []byte(`[{"id":1,"name":"build-1-a","labels":[{"name":"Fast"},{"name":"gpu"}]}]`))
	if err := f.e.st.SaveGitHubRunners(t.Context(), "acme/web", runners, f.e.now()); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		query string
		want  api.RunnerLabelCounts
	}{
		{"", api.RunnerLabelCounts{}},
		{"?repos=Acme/Web&runner_labels=FAST,liNUX,fast", api.RunnerLabelCounts{Total: 1, LabelsUnknown: 1}},
		{"?repos=acme/api&runner_labels=fast,linux", api.RunnerLabelCounts{Total: 1, Online: 1}},
		{"?runner_labels=fast,linux", api.RunnerLabelCounts{Total: 3, Online: 2, LabelsUnknown: 1}},
		{"?repos=acme/web&runner_labels=gpu", api.RunnerLabelCounts{Total: 1, Online: 1, LabelsUnknown: 2}},
		// The three AgentSmith registered have it; the other four, whose labels
		// GitHub never gave, only might.
		{"?runner_labels=self-hosted", api.RunnerLabelCounts{Total: 3, Online: 3, Busy: 2, Reserved: 1, LabelsUnknown: 4}},
		{"?runner_labels=MAC-CI", api.RunnerLabelCounts{Total: 2, Online: 2, Busy: 2, LabelsUnknown: 4}},
		{"?runner_labels=acme-release", api.RunnerLabelCounts{Total: 1, Online: 1, Reserved: 1, LabelsUnknown: 4}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			got := decode[api.RunnerLabels](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/runner-labels"+tc.query, nil))
			if got.Matching != tc.want {
				t.Fatalf("matching: %+v want %+v", got.Matching, tc.want)
			}
			if want := []string{"acme-release", "arm64", "fast", "gpu", "linux", "mac-ci", "macos", "self-hosted"}; !reflect.DeepEqual(got.Options, want) {
				t.Fatalf("options: %v want %v", got.Options, want)
			}
			if tc.want.Total == 1 && tc.want.Online == 0 {
				if got.ByMachine[f.build2.MachineID] != (api.RunnerLabelCounts{Total: 1}) || got.ByMachine[f.build1.MachineID] != (api.RunnerLabelCounts{LabelsUnknown: 1}) || len(got.ByMachine) != 2 {
					t.Fatalf("per machine: %+v", got.ByMachine)
				}
			}
		})
	}
	f.e.mustStatus(http.StatusBadRequest, "GET", "/api/ui/runner-labels?repos=acme/unwatched&runner_labels=fast", nil)
}

func TestRunnerLabelFilterStaleAndEmpty(t *testing.T) {
	f := newWaitingFixture(t)
	f.e.advance(500 * time.Millisecond)
	if code, out := f.e.heartbeat(f.mac.AgentToken, api.Heartbeat{SentAt: f.e.now(), Host: testHost("mac-1")}); code != http.StatusOK {
		t.Fatalf("failed discovery heartbeat: %d %s", code, out)
	}
	get := func(label string) api.RunnerLabelCounts {
		return decode[api.RunnerLabels](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/runner-labels?runner_labels="+label, nil)).Matching
	}
	if got := get("mac-ci"); got != (api.RunnerLabelCounts{Total: 2, Unknown: 2}) {
		t.Fatalf("stale runner state: %+v", got)
	}
	rf := &routingFixture{e: f.e}
	rf.beat(f.mac, "darwin", "arm64",
		api.RunnerState{RootHash: "aaaaaaaaaaa1", Name: "mac-1-a", Scope: "acme/web", GitHubRunnerID: 1, Listener: true, Labels: []string{"mac-ci"}},
	)
	if got := get("mac-ci"); got != (api.RunnerLabelCounts{Total: 1, Online: 1}) {
		t.Fatalf("recovered discovery: %+v", got)
	}
	// A delayed failed heartbeat from the same second cannot invalidate a
	// newer, successful discovery.
	older := f.e.now().Add(-100 * time.Millisecond)
	if _, err := f.e.st.ApplyHeartbeat(t.Context(), f.mac.MachineID, older, api.Heartbeat{SentAt: older, Host: testHost("mac-1")}); err != nil {
		t.Fatal(err)
	}
	if got := get("mac-ci"); got != (api.RunnerLabelCounts{Total: 1, Online: 1}) {
		t.Fatalf("delayed failure changed newer snapshot: %+v", got)
	}
	confirmed := decode[[]github.Runner](t, []byte(`[{"id":1,"name":"mac-1-a","labels":[]}]`))
	if err := f.e.st.SaveGitHubRunners(t.Context(), "acme/web", confirmed, f.e.now()); err != nil {
		t.Fatal(err)
	}
	if got := get("mac-ci"); got != (api.RunnerLabelCounts{}) {
		t.Fatalf("confirmed empty labels: %+v", got)
	}
}

func TestRunnerLabelFilterOutOfOrderSameSecond(t *testing.T) {
	f := newWaitingFixture(t)
	er := f.mac
	f.e.advance(500 * time.Millisecond)
	current := f.e.now()
	send := func(sent time.Time, label string) {
		t.Helper()
		hb := api.Heartbeat{SentAt: sent, Host: testHost("mac-1"), RunnersOK: true, Runners: []api.RunnerState{
			{RootHash: "aaaaaaaaaaa1", Name: "mac-1-a", Scope: "acme/web", Labels: []string{label}, Listener: true, Busy: true},
		}}
		if code, out := f.e.heartbeat(er.AgentToken, hb); code != http.StatusOK {
			t.Fatalf("heartbeat: %d %s", code, out)
		}
	}
	get := func(label string) api.RunnerLabelCounts {
		t.Helper()
		return decode[api.RunnerLabels](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/runner-labels?runner_labels="+label, nil)).Matching
	}

	send(current, "current-ci")
	f.e.advance(100 * time.Millisecond)
	send(current.Add(-100*time.Millisecond), "old-ci")
	if got := get("current-ci"); got != (api.RunnerLabelCounts{Total: 1, Unknown: 1}) {
		t.Errorf("latest scan should remain visible with unknown live status: %+v", got)
	}
	if got := get("old-ci"); got != (api.RunnerLabelCounts{LabelsUnknown: 1}) {
		t.Errorf("superseded scan should not contribute labels or counts: %+v", got)
	}

	send(f.e.now(), "current-ci")
	if got := get("current-ci"); got != (api.RunnerLabelCounts{Total: 1, Online: 1, Busy: 1}) {
		t.Errorf("newer scan should restore live counts: %+v", got)
	}
}

// Held on purpose is counted by the server, each runner once, the same in
// the runner filter's counts, the Overview (with the filter and without) and
// the machine's row: a drain holds every runner of the machine, also while it
// is offline; a stop mark holds every runner of an offline machine; a service
// stopped on purpose holds its runner. A failed scan is unknown, never held,
// and an offline machine with neither drain nor mark has its runners offline.
func TestHeldRunnerCounts(t *testing.T) {
	f := newWaitingFixture(t)
	e := f.e
	beat := func(ok bool) {
		t.Helper()
		labels := []string{"held"}
		if code, out := e.heartbeat(f.build1.AgentToken, api.Heartbeat{SentAt: e.now(), Host: testHost("build-1"), RunnersOK: ok, Runners: []api.RunnerState{
			{RootHash: "ccccccccccc1", Name: "build-1-a", Scope: "acme/web", Listener: true, Labels: labels},
			{RootHash: "ccccccccccc2", Name: "build-1-b", Scope: "acme/web", ServiceState: api.ServiceDisabled, Labels: labels},
			{RootHash: "ccccccccccc3", Name: "build-1-c", Scope: "acme/web", Labels: labels},
		}}); code != http.StatusOK {
			t.Fatalf("heartbeat: %d %s", code, out)
		}
	}
	machine := "/api/ui/machines/" + f.build1.MachineID
	before := decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil)).Runners
	check := func(when string, want api.RunnerLabelCounts) {
		t.Helper()
		got := decode[api.RunnerLabels](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/runner-labels?runner_labels=held", nil))
		if got.Matching != want || got.ByMachine[f.build1.MachineID] != want {
			t.Errorf("%s: runner filter counts %+v, by machine %+v, want %+v", when, got.Matching, got.ByMachine[f.build1.MachineID], want)
		}
		// The Overview has no unknown: a draining machine's runners are draining there.
		offline := want.Total - want.Online - want.Stopped - want.Draining - want.MachineStopped - want.Unknown
		held := api.Counts{Total: 3, Online: want.Online, Offline: offline, Draining: want.Draining + want.Unknown, Stopped: want.Stopped, MachineStopped: want.MachineStopped}
		scoped := decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h&runner_labels=held", nil)).Runners
		if scoped != held {
			t.Errorf("%s: Overview under the filter %+v, want %+v", when, scoped, held)
		}
		// Without a filter the other machines' runners are counted too: only
		// what this machine's three add is compared, so it is read while the
		// others are in the state they were in before.
		all := decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil)).Runners
		if all.Total != all.Online+all.Offline+all.Draining+all.Stopped+all.MachineStopped || all.Stopped != held.Stopped || all.MachineStopped != held.MachineStopped || all.Draining != held.Draining {
			t.Errorf("%s: Overview %+v (before: %+v), want this machine's %+v in it", when, all, before, held)
		}
		for _, m := range decode[api.List[api.Machine]](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines", nil)).Items {
			if r := m.Runners; m.ID == f.build1.MachineID && (r.MachineStopped != want.MachineStopped || r.Total != r.Online+r.Offline+r.Stopped+r.MachineStopped || ((m.Stopped != nil) != (want.MachineStopped > 0) && want.Draining == 0)) {
				t.Errorf("%s: the machine's row %+v, mark %v", when, r, m.Stopped)
			}
		}
		runners := toolResult(t, e, "fleet_summary")["runners"].(map[string]any)
		if n, _ := runners["machine_stopped"].(float64); int(n) != want.MachineStopped {
			t.Errorf("%s: fleet_summary runners %v", when, runners)
		}
	}
	beat(true)
	check("serving", api.RunnerLabelCounts{Total: 3, Online: 1, Stopped: 1})
	e.mustStatus(http.StatusOK, "PUT", machine+"/drain", api.DrainRequest{Until: api.UntilUndrain})
	check("draining", api.RunnerLabelCounts{Total: 3, Draining: 3})
	beat(false)
	check("draining, the scan failed", api.RunnerLabelCounts{Total: 3, Unknown: 3})
	beat(true)
	e.advance(3 * time.Minute)
	check("draining and offline", api.RunnerLabelCounts{Total: 3, Draining: 3})
	e.mustStatus(http.StatusOK, "DELETE", machine+"/drain", nil)
	check("offline, neither drain nor mark", api.RunnerLabelCounts{Total: 3, Stopped: 1})
	e.mustStatus(http.StatusOK, "POST", machine+"/stop-mark", map[string]any{})
	check("marked stopped", api.RunnerLabelCounts{Total: 3, MachineStopped: 3})
	// Drained and marked: the drain comes first, on every page.
	e.mustStatus(http.StatusOK, "PUT", machine+"/drain", api.DrainRequest{Until: api.UntilUndrain})
	check("marked stopped and draining", api.RunnerLabelCounts{Total: 3, Draining: 3})
	e.mustStatus(http.StatusOK, "DELETE", machine+"/drain", nil)
	check("marked stopped again", api.RunnerLabelCounts{Total: 3, MachineStopped: 3})
	beat(true)
	check("back", api.RunnerLabelCounts{Total: 3, Online: 1, Stopped: 1})
}
