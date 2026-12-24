package server

import (
	"net/http"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// #683: a drain undone on the machine itself holds nothing, so fork code
// reaches that machine again. The exposed repo's warning must not call it
// draining, or the page would not offer to drain it. Draining it from there is
// a new drain although the old intent is still set: a new rev, which the agent
// has not undone.
func TestExposedRepoLocallyUndrainedMachine(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	f, er := provisionRegistered(t, e)
	d := &drainEnv{testEnv: e, id: er.MachineID, tok: er.AgentToken}
	f.mu.Lock()
	f.visibility = "public"
	f.mu.Unlock()
	e.advance(exposureEvery)
	e.exposureCycle()
	runners := []api.RunnerState{{RootHash: "aaaaaaaaaaa1", Name: "build-1-a", Scope: "acme/web", Managed: true, Listener: true}}
	check := func(when string, draining bool) {
		t.Helper()
		x := e.exposed()
		if len(x) != 1 || x[0].State != api.ExposurePublic || len(x[0].Machines) != 1 || x[0].Machines[0].ID != d.id {
			t.Fatalf("%s: exposed %+v", when, x)
		}
		if got := x[0].Machines[0].Draining; got != draining {
			t.Errorf("%s: draining %v, want %v", when, got, draining)
		}
	}
	d.beat(nil, runners, true)
	check("serving", false)
	old := d.drain(api.UntilUndrain)
	check("drain requested", true)
	d.beat(&api.DrainReport{Rev: &old, State: api.ReportDraining}, runners, true)
	check("draining", true)
	undone := &api.DrainReport{Rev: &old, State: api.ReportServing, Override: true}
	d.beat(undone, runners, true)
	check("undrained locally", false)
	d.advance(5 * time.Minute)
	check("undrained locally, offline", false)

	// The button's request, while the old intent is still there.
	d.beat(undone, runners, true)
	d.mustStatus(http.StatusOK, "PUT", "/api/ui/machines/"+d.id+"/drain", api.DrainRequest{Until: api.UntilUndrain})
	m := d.machine()
	if m.Drain == nil || m.Drain.Rev <= old || m.Drain.State != api.DrainPending {
		t.Fatalf("drained again: %+v, want a pending drain with a rev after %d", m.Drain, old)
	}
	check("drained again", true)
	// The agent still reports the old rev: its reply orders the new drain.
	order := d.beat(undone, runners, true)
	if order.Desired != api.DesiredDrain || order.Rev != m.Drain.Rev {
		t.Fatalf("order %+v, want a drain of rev %d", order, m.Drain.Rev)
	}
	check("drained again, not yet applied", true)
	d.beat(&api.DrainReport{Rev: &order.Rev, State: api.ReportDraining}, runners, true)
	if m := d.machine(); m.Drain == nil || m.Drain.State != api.DrainDraining {
		t.Fatalf("applied: %+v", m.Drain)
	}
	check("drained again, applied", true)
}
