package server

import (
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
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

// A runner that is down on a machine with a drain is counted as draining, not
// left to read as offline; one whose service is stopped stays stopped.
func TestRunnerLabelCountsDraining(t *testing.T) {
	r := func(name string, draining, listener, stopped bool) filterRunner {
		return filterRunner{RunnerLabelSnapshot: store.RunnerLabelSnapshot{MachineID: "m_1", Name: name, Scope: "acme/web", Labels: []string{"linux"}, LabelsRead: true,
			Serving: true, Current: true, Draining: draining, Listener: listener, Stopped: stopped}}
	}
	fleet := []filterRunner{r("a", true, true, false), r("b", true, false, false), r("c", true, false, true), r("d", false, false, false)}
	got := runnerLabelInventory(fleet, nil, []string{"linux"}, nil, runnerGroupsInventory{}).Matching
	if want := (api.RunnerLabelCounts{Total: 4, Online: 1, Stopped: 1, Draining: 1}); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}
