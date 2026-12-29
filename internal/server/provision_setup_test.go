package server

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

func (e *testEnv) setup() api.SetupState {
	e.t.Helper()
	return decode[api.Overview](e.t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview", nil)).Setup
}

func TestSetupChecklist(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	if s := e.setup(); s.GitHub || s.Machine || s.Runners || s.Job || s.Done || s.ProvisionAllowed {
		t.Fatalf("fresh: %+v", s)
	}
	er := e.mustEnroll()
	e.provBeat(er.AgentToken, []string{"acme/web"})
	if s := e.setup(); !s.Machine || !s.ProvisionAllowed || s.Runners || s.Done {
		t.Fatalf("machine: %+v", s)
	}
	// A listening runner for a watched repo counts as "runners".
	e.watch("acme/web")
	hb := api.Heartbeat{SentAt: e.now(), Host: testHost("build-1"), RunnersOK: true,
		Runners: []api.RunnerState{{RootHash: "aaaaaaaaaaaa", Name: "build-1-3f2a", Scope: "acme/web", Managed: true, Listener: true}}}
	if code, out := e.heartbeat(er.AgentToken, hb); code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, out)
	}
	if s := e.setup(); !s.Runners || s.Job {
		t.Fatalf("runners: %+v", s)
	}
	// Dismissed: stored, never shown again.
	e.mustStatus(http.StatusNoContent, "POST", "/api/ui/setup/dismiss", nil)
	if s := e.setup(); !s.Done {
		t.Fatalf("dismissed: %+v", s)
	}
	var done bool
	if found, err := e.st.GetSetting(context.Background(), store.SettingSetupDone, &done); err != nil || !found || !done {
		t.Fatalf("setup_done: %v %v %v", found, err, done)
	}
}

func TestTestWorkflow(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	tw := decode[api.TestWorkflow](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/repos/acme/web/test-workflow", nil))
	if tw.Exists || tw.Path != helloPath || tw.RunURL != "https://github.com/acme/web/actions/workflows/agentsmith-hello.yml" ||
		tw.YAML != "" || // no runner, no line that would reach one
		tw.RunsOn == nil || len(tw.RunsOn) != 0 || tw.Busiest != nil {
		t.Fatalf("%+v", tw)
	}
	yaml := helloYAML("[size-s]")
	if !strings.Contains(yaml, "runs-on: [size-s]") || !strings.Contains(yaml, "on: workflow_dispatch") || strings.Contains(yaml, "push") {
		t.Fatalf("hello workflow:\n%s", yaml)
	}
	if n := strings.Count(strings.TrimSpace(yaml), "\n") + 1; n > 10 {
		t.Fatalf("hello workflow is %d lines", n)
	}
	e.mustStatus(http.StatusNotFound, "GET", "/api/ui/repos/..%2F/x/test-workflow", nil)
}
