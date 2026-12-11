package server

import (
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
	"net/http"
	"strings"
	"testing"
)

var admissionReasons = strings.Fields("admin_pipe_taken runners_pipe_taken install_state_unknown teardown_in_progress enable_pending managed_disabled host_unavailable observed_runner_present observed_runner_exposed discovery_incomplete")

func TestAdmissionTransitions(t *testing.T) {
	for _, reason := range admissionReasons {
		t.Run(reason, func(t *testing.T) {
			e := newTestEnv(t)
			e.freeze()
			e.watch("acme/web")
			er := e.mustEnroll()
			e.login()
			h := testHost("win-test-1")
			h.OS = "windows"
			p := &api.ProvisionCapability{Allow: []string{"acme/web"}, Roles: defaultRoles([]string{"acme/web"}), AdmissionClosed: reason}
			hb := api.Heartbeat{SentAt: e.now(), Host: h, RunnersOK: true, Provision: p, Degraded: []string{"admin_pipe_taken"}}
			if code, out := e.heartbeat(er.AgentToken, hb); code != http.StatusOK {
				t.Fatalf("%d %s", code, out)
			}
			m := machineLine(t, e.repoRunners(), er.MachineID)
			if m.Eligible || m.Reason != reason || m.Fix != "" {
				t.Fatalf("closed: %+v", m)
			}
			d := decode[api.MachineDetail](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines/"+er.MachineID, nil))
			o := d.Machine.RunnerOrders
			if o.AdmissionClosed != reason || len(o.Degraded) != 1 || o.AllowCommand != "" {
				t.Fatalf("orders: %+v", o)
			}
			mr := machineRow(d.Machine, nil)
			if mr.AdmissionClosed != reason {
				t.Fatal("MCP lost reason")
			}
			p.AdmissionClosed = ""
			p.Allow = nil
			hb.Degraded = nil
			e.heartbeatOrders(er.AgentToken, hb)
			if machineLine(t, e.repoRunners(), er.MachineID).Eligible {
				t.Fatal("empty allow admitted")
			}
			p.Allow = []string{"acme/web"}
			e.heartbeatOrders(er.AgentToken, hb)
			if !machineLine(t, e.repoRunners(), er.MachineID).Eligible {
				t.Fatal("not reopened")
			}
			hb.Provision = nil
			e.heartbeatOrders(er.AgentToken, hb)
			d = decode[api.MachineDetail](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines/"+er.MachineID, nil))
			if d.Machine.RunnerOrders.State != api.RunnerOrdersUnsupported || len(d.Machine.RunnerOrders.Degraded) != 0 {
				t.Fatal("legacy or clearing")
			}
		})
	}
}

func TestAdmissionIngestBounds(t *testing.T) {
	e := newTestEnv(t)
	er := e.mustEnroll()
	for _, raw := range []string{"unknown", strings.Repeat("x", 4096)} {
		hb := api.Heartbeat{Host: testHost("build-1"), SentAt: e.now(), Provision: &api.ProvisionCapability{AdmissionClosed: raw}}
		if code, _ := e.heartbeat(er.AgentToken, hb); code != http.StatusBadRequest {
			t.Fatal(code)
		}
	}
	for _, codes := range [][]string{{"unknown"}, {"admin_pipe_taken", "admin_pipe_taken"}, {"admin_pipe_taken", "runners_pipe_taken", "admin_pipe_taken"}} {
		hb := api.Heartbeat{Host: testHost("build-1"), SentAt: e.now(), Degraded: codes}
		if code, _ := e.heartbeat(er.AgentToken, hb); code != http.StatusBadRequest {
			t.Fatal(code)
		}
	}
	if !api.ValidDegraded([]string{"admin_pipe_taken", "runners_pipe_taken"}) {
		t.Fatal("valid degraded")
	}
	if runnerOrders(store.MachineRow{}, store.ProvisionFact{AdmissionClosed: "future"}, "", "").AllowCommand != "" {
		t.Fatal("unknown opened")
	}
}
