package server

import (
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

func TestDemoShowsEveryDriftAndARefusal(t *testing.T) {
	s := jobTestServer(t, true)
	if err := s.seedDemo(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.RefreshJobDemo(t.Context(), s.Now().Add(10*time.Second)); err != nil {
		t.Fatal(err)
	}
	request := jobEndpointRequests(t, s)
	var list api.List[api.Machine]
	decodeEndpoint(t, request("/api/ui/machines"), &list)
	drifts := map[string]bool{}
	refused := 0
	for _, m := range list.Items {
		drifts[m.Agent.Drift] = true
		if m.Agent.Rejected != nil {
			refused++
			if m.Agent.Rejected.Reason != api.ReasonAgentTooNew || m.Agent.Drift != api.DriftAhead || m.Status != api.MachineOffline {
				t.Fatalf("refused demo machine: %+v", m)
			}
		}
	}
	for _, d := range []string{api.DriftCurrent, api.DriftBehind, api.DriftAhead, api.DriftUnknown} {
		if !drifts[d] {
			t.Errorf("demo lacks a %s agent: %v", d, drifts)
		}
	}
	var ov api.Overview
	decodeEndpoint(t, request("/api/ui/overview?window=1h"), &ov)
	if refused != 1 || ov.Agents != (api.AgentCounts{Behind: 1, Ahead: 1, Rejected: 1}) {
		t.Fatalf("refused %d, agents %+v", refused, ov.Agents)
	}
}

func TestDemoAgentVersions(t *testing.T) {
	type want struct{ behind, ahead string }
	for server, w := range map[string]want{
		"v0.4.0":            {"v0.3.0", "v0.5.0"},
		"v1.2.3-4-gabcdef1": {"v1.2.2", "v1.3.0"},
		"v1.0.0":            {"v0.0.0", "v1.1.0"},
		"v0.0.0":            {"", "v0.1.0"},
	} {
		got := demoAgentVersions(server)
		if got.Behind != w.behind || got.Ahead != w.ahead || got.Current != server {
			t.Errorf("%s: %+v", server, got)
		}
	}
}
