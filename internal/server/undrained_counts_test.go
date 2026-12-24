package server

import (
	"net/http"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// #678: a drain undone on the machine itself holds nothing, in every count: the
// Overview's (with a runner filter and without), the capacity pools',
// fleet_summary's and list_machines'. The machine and its runners are online,
// busy or offline. The scaler and routing still read the intent.
func TestLocallyUndrainedMachineCounts(t *testing.T) {
	d := newDrainEnv(t)
	runners := func(second bool) []api.RunnerState {
		return []api.RunnerState{
			{RootHash: "aaaaaaaaaaa1", Name: "build-1-a", Scope: "acme/web", Listener: true, Busy: true, Labels: []string{"undrained"}},
			{RootHash: "aaaaaaaaaaa2", Name: "build-1-b", Scope: "acme/web", Listener: second, Labels: []string{"undrained"}},
		}
	}
	check := func(when string, machines, runners api.Counts) {
		t.Helper()
		for _, path := range []string{"/api/ui/overview", "/api/ui/overview?runner_labels=undrained"} {
			ov := decode[api.Overview](t, d.mustStatus(http.StatusOK, "GET", path, nil))
			if ov.Machines != machines || ov.Runners != runners {
				t.Errorf("%s: %s: machines %+v, runners %+v, want %+v, %+v", when, path, ov.Machines, ov.Runners, machines, runners)
			}
			// The drain itself stays listed, so that somebody can clear it.
			if len(ov.Draining) != 1 {
				t.Errorf("%s: %s: draining %+v, want one", when, path, ov.Draining)
			}
		}
		c := decode[api.Capacity](t, d.mustStatus(http.StatusOK, "GET", "/api/ui/capacity", nil))
		for _, p := range append([]api.CapacityPool{c.Fleet}, c.Pools...) {
			if p.Machines != 1-machines.Draining || p.MachinesDraining != machines.Draining {
				t.Errorf("%s: pool %s: %d machines, %d draining", when, p.Name, p.Machines, p.MachinesDraining)
			}
		}
		fs := toolResult(t, d.testEnv, "fleet_summary")
		for name, want := range map[string]api.Counts{"machines": machines, "runners": runners} {
			got := fs[name].(map[string]any)
			for k, n := range map[string]int{"total": want.Total, "online": want.Online, "busy": want.Busy, "offline": want.Offline, "draining": want.Draining} {
				if got[k] != float64(n) {
					t.Errorf("%s: fleet_summary %s %v, want %+v", when, name, got, want)
					break
				}
			}
		}
		if got := items(structured(t, callTool(t, d.srv, "list_machines", map[string]any{"status": "draining"})), "items"); len(got) != machines.Draining {
			t.Errorf("%s: list_machines draining: %v, want %d", when, got, machines.Draining)
		}
		// What the scaler, burst and routing read: the intent, as before.
		fleet, _, err := d.srv.loadFleet(t.Context(), nil)
		if err != nil || len(fleet) != 1 || !fleet[0].draining || fleet[0].serving() {
			t.Errorf("%s: loadFleet %+v, %v, want it draining", when, fleet, err)
		}
	}
	d.beat(nil, runners(true), true)
	rev := d.drain(api.UntilUndrain)
	d.beat(&api.DrainReport{Rev: &rev, State: api.ReportDraining}, runners(true), true)
	check("draining", api.Counts{Total: 1, Draining: 1}, api.Counts{Total: 2, Draining: 2})
	undone := &api.DrainReport{Rev: &rev, State: api.ReportServing, Override: true}
	d.beat(undone, runners(true), true)
	check("undrained locally", api.Counts{Total: 1, Online: 1, Busy: 1}, api.Counts{Total: 2, Online: 2, Busy: 1})
	d.beat(undone, runners(false), true)
	check("one runner down", api.Counts{Total: 1, Online: 1, Busy: 1}, api.Counts{Total: 2, Online: 1, Busy: 1, Offline: 1})
	d.advance(5 * time.Minute)
	check("offline", api.Counts{Total: 1, Offline: 1}, api.Counts{Total: 2, Offline: 2})
	// A new drain holds again: no longer the rev that was undone.
	d.drain(api.UntilUndrain)
	check("drained again", api.Counts{Total: 1, Draining: 1}, api.Counts{Total: 2, Draining: 2})
}
