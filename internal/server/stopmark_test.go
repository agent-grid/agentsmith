package server

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// A machine is marked by the runner rule only when every runner is stopped on
// purpose or held on GitHub now; the mark keeps it out of the offline counts
// and warnings until it reports.
func TestMachineStopMarks(t *testing.T) {
	f := newNoAgentFixture(t)
	e := f.e
	r := api.RunnerState{RootHash: "b00000000001", Name: "build-1-r", Scope: "acme/web", GitHubRunnerID: 301, Listener: true, Labels: []string{"hold"}}
	f.beat(t, r)
	list := func(labels string) {
		t.Helper()
		f.listRepo(t, e.now(), "301 build-1-r idle "+labels)
	}
	hold := func(labels ...string) {
		t.Helper()
		if err := e.st.PutSetting(t.Context(), "scaler", map[string]any{"hold_labels": labels}); err != nil {
			t.Fatal(err)
		}
	}
	machine := func() api.Machine {
		t.Helper()
		return decode[api.List[api.Machine]](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines", nil)).Items[0]
	}
	mark := func(want, when string) {
		t.Helper()
		if err := e.srv.markStopped(t.Context()); err != nil {
			t.Fatal(err)
		}
		got := ""
		if s := machine().Stopped; s != nil {
			got = s.By
		}
		if got != want {
			t.Fatalf("%s: marked %q, want %q", when, got, want)
		}
	}
	offline := func() (api.Counts, bool) {
		t.Helper()
		ov := decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
		items := items(structured(t, callTool(t, e.srv, "what_needs_attention", nil)), "items")
		return ov.Machines, slices.ContainsFunc(items, func(it any) bool { return it.(map[string]any)["kind"] == "machine_offline" })
	}
	path := "/api/ui/machines/" + f.build.MachineID + "/stop-mark"

	list("self-hosted,hold")
	hold("hold")
	mark("", "online")
	e.mustStatus(http.StatusConflict, "POST", path, map[string]any{})
	e.advance(3 * time.Minute)

	hold()
	list("self-hosted,hold")
	mark("", "no hold labels")
	hold("HOLD")
	list("self-hosted")
	mark("", "label only the agent reports")
	f.listRepo(t, e.now().Add(-2*time.Hour), "301 build-1-r idle self-hosted,hold")
	mark("", "old list")
	if c, warned := offline(); c.Offline != 1 || c.Stopped != 0 || !warned {
		t.Fatalf("unmarked: %+v warned %v", c, warned)
	}
	list("self-hosted,hold")
	mark(api.StoppedByRunners, "held")
	list("self-hosted")
	mark(api.StoppedByRunners, "label removed")
	if m := machine(); m.Status != api.MachineOffline || m.Stopped.At.IsZero() {
		t.Fatalf("marked machine: %+v", m)
	}
	if c, warned := offline(); c.Offline != 0 || c.Stopped != 1 || warned {
		t.Fatalf("marked: %+v warned %v", c, warned)
	}

	// A user's removal holds against the rule; a user's mark names the user.
	list("self-hosted,hold")
	e.mustStatus(http.StatusOK, "DELETE", path, map[string]any{})
	mark("", "cleared by a user")
	e.mustStatus(http.StatusOK, "POST", path, map[string]any{})
	mark(api.StoppedByUser, "marked by a user")

	// Any report ends the mark; then a disabled service marks with no labels.
	hold()
	r.Listener, r.ServiceState = false, api.ServiceDisabled
	f.beat(t, r)
	if by, err := e.st.GetMachine(t.Context(), f.build.MachineID); err != nil || by.Stopped != nil {
		t.Fatalf("after a heartbeat: %+v %v", by.Stopped, err)
	}
	e.advance(store.OnlineAfter + time.Second)
	mark(api.StoppedByRunners, "stopped service")

	// Every runner, not any: one stopped and one not is no mark.
	other := api.RunnerState{RootHash: "b00000000002", Name: "build-1-s", Scope: "acme/web", GitHubRunnerID: 302, Listener: true}
	f.beat(t, r, other)
	e.advance(store.OnlineAfter + time.Second)
	hold("hold")
	list("self-hosted")
	f.listRepo(t, e.now(), "301 build-1-r offline self-hosted", "302 build-1-s offline self-hosted")
	mark("", "one of two runners stopped")
	f.listRepo(t, e.now(), "301 build-1-r offline self-hosted", "302 build-1-s offline self-hosted,hold")
	mark(api.StoppedByRunners, "one stopped, one held")
	e.mustStatus(http.StatusNotFound, "POST", "/api/ui/machines/m_none/stop-mark", map[string]any{})
}
