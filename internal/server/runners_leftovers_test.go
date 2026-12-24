package server

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
)

// #655: an offline machine with a drain is still down, and
// what_needs_attention says so: a warning, since its runners are held on
// purpose and count as draining, never as lost capacity.
func TestDrainedOfflineMachineIsAnOfflineItem(t *testing.T) {
	d := newDrainEnv(t)
	runners := []api.RunnerState{{RootHash: "aaaaaaaaaaa1", Name: "build-1-a", Scope: "acme/web", Listener: true}}
	d.beat(nil, runners, true)
	offline := func() map[string]any {
		t.Helper()
		for _, it := range items(structured(t, callTool(t, d.srv, "what_needs_attention", nil)), "items") {
			if m := it.(map[string]any); m["id"] == mcp.KindMachineOffline+":"+d.id {
				return m
			}
		}
		return nil
	}
	d.mustStatus(http.StatusOK, "PUT", "/api/ui/machines/"+d.id+"/drain", api.DrainRequest{Until: api.UntilUndrain})
	if it := offline(); it != nil {
		t.Fatalf("draining and current: %v", it)
	}
	d.advance(5 * time.Minute)
	it := offline()
	if it == nil || it["severity"] != mcp.SeverityWarning || !strings.Contains(it["summary"].(string), "draining") {
		t.Fatalf("draining and offline: %v", it)
	}
	if r := toolResult(t, d.testEnv, "fleet_summary")["runners"].(map[string]any); r["draining"] != float64(1) || r["offline"] != float64(0) {
		t.Errorf("fleet_summary runners %v", r)
	}
}

// #655: a drain undone on the machine itself holds nothing. Under a runner
// filter its runners are counted by what they do, online and busy, not as
// draining; once the machine is offline the drain intent is all that is known.
func TestLocallyUndrainedMachineServes(t *testing.T) {
	d := newDrainEnv(t)
	labels := []string{"undrained"}
	runners := []api.RunnerState{
		{RootHash: "aaaaaaaaaaa1", Name: "build-1-a", Scope: "acme/web", Listener: true, Busy: true, Labels: labels},
		{RootHash: "aaaaaaaaaaa2", Name: "build-1-b", Scope: "acme/web", Listener: true, Labels: labels},
	}
	check := func(when string, want api.RunnerLabelCounts, state string) {
		t.Helper()
		got := decode[api.RunnerLabels](t, d.mustStatus(http.StatusOK, "GET", "/api/ui/runner-labels?runner_labels=undrained", nil))
		if got.Matching != want || got.ByMachine[d.id] != want {
			t.Errorf("%s: runner filter counts %+v, by machine %+v, want %+v", when, got.Matching, got.ByMachine[d.id], want)
		}
		m := decode[api.List[api.Machine]](t, d.mustStatus(http.StatusOK, "GET", "/api/ui/machines", nil)).Items[0]
		if got := ""; m.Drain == nil && state != got || m.Drain != nil && m.Drain.State != state {
			t.Errorf("%s: drain %+v, want state %q", when, m.Drain, state)
		}
	}
	d.beat(nil, runners, true)
	check("serving", api.RunnerLabelCounts{Total: 2, Online: 2, Busy: 1}, "")
	d.mustStatus(http.StatusOK, "PUT", "/api/ui/machines/"+d.id+"/drain", api.DrainRequest{Until: api.UntilUndrain})
	order := d.beat(nil, runners, true)
	d.beat(&api.DrainReport{Rev: &order.Rev, State: api.ReportDraining}, runners, true)
	check("draining", api.RunnerLabelCounts{Total: 2, Draining: 2}, api.DrainDraining)
	d.beat(&api.DrainReport{Rev: &order.Rev, State: api.ReportServing, Override: true}, runners, true)
	check("undrained locally", api.RunnerLabelCounts{Total: 2, Online: 2, Busy: 1}, api.DrainOverridden)
	d.beat(&api.DrainReport{Rev: &order.Rev, State: api.ReportServing, Override: true}, nil, false)
	check("undrained locally, the scan failed", api.RunnerLabelCounts{Total: 2, Unknown: 2}, api.DrainOverridden)
	d.beat(&api.DrainReport{Rev: &order.Rev, State: api.ReportServing, Override: true}, runners, true)
	d.advance(5 * time.Minute)
	check("undrained locally, then offline", api.RunnerLabelCounts{Total: 2, Draining: 2}, api.DrainOverridden)
}
