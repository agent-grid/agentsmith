package server

import (
	"context"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
	"net/http"
	"strings"
	"testing"
	"time"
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
			h.OS = "linux"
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
			all, err := e.srv.mcpMachines(context.Background())
			if err != nil || len(all) != 1 || all[0].row.AdmissionClosed != reason {
				t.Fatalf("MCP machine list: %v %+v", err, all)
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
			if d.Machine.RunnerOrders.State != api.RunnerOrdersOff || len(d.Machine.RunnerOrders.Degraded) != 0 {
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

func TestAdmissionWithholdsOrdersAndAcceptsFinalReports(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	e.watch("acme/web")
	er := e.mustEnroll()
	e.login()
	e.provBeat(er.AgentToken, []string{"acme/web"})
	e.fakeProvisionGitHub(&fakeGitHubRepo{visibility: "private"})
	st := decode[api.ProvisionRequestState](t, e.mustStatus(http.StatusAccepted, "POST", "/api/ui/repos/acme/web/provision", api.ProvisionRequest{Token: testPasted, Machines: []api.ProvisionChoice{{MachineID: er.MachineID, Count: 1}}}))
	hb := api.Heartbeat{Host: testHost("build-1"), SentAt: e.now(), RunnersOK: true, Provision: &api.ProvisionCapability{Allow: []string{"acme/web"}, Roles: defaultRoles([]string{"acme/web"}), AdmissionClosed: "managed_disabled"}}
	if out := e.heartbeatOrders(er.AgentToken, hb); len(out) != 0 {
		t.Fatal("closed delivered credential")
	}
	// An older open request racing the newer stored closure cannot deliver.
	open := *hb.Provision
	open.AdmissionClosed = ""
	if out, err := e.srv.provisionHeartbeat(context.Background(), er.MachineID, &open); err != nil || len(out) != 0 {
		t.Fatalf("race: %v %+v", err, out)
	}
	held := decode[api.ProvisionRequestState](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/provision-requests/"+st.ID, nil))
	if held.Machines[0].State != api.ProvisionWaiting {
		t.Fatal("closure acknowledged work")
	}
	hb.Provision.AdmissionClosed = ""
	hb.Host.OS = "windows"
	if orders := e.heartbeatOrders(er.AgentToken, hb); len(orders) != 0 {
		t.Fatal("OS change delivered Windows credential")
	}
	hb.Host.OS = "linux"
	orders := e.heartbeatOrders(er.AgentToken, hb)
	if len(orders) != 1 || orders[0].RegistrationToken == "" {
		t.Fatal("not delivered after reopening")
	}
	hb.Provision.Reports = []api.ProvisionReport{{ID: orders[0].ID, State: api.ProvisionAccepted}}
	hb.Host.OS = "windows"
	if orders := e.heartbeatOrders(er.AgentToken, hb); len(orders) != 0 {
		t.Fatal("accepted order delivered to Windows")
	}
	hb.Provision.AdmissionClosed = "managed_disabled"
	hb.Provision.Reports = []api.ProvisionReport{{ID: orders[0].ID, State: api.ProvisionFailed, Error: "interrupted"}}
	e.heartbeatOrders(er.AgentToken, hb)
	e.heartbeatOrders(er.AgentToken, hb)
	final := decode[api.ProvisionRequestState](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/provision-requests/"+st.ID, nil))
	if final.Machines[0].State != api.ProvisionFailed {
		t.Fatal("final report lost")
	}
}

func TestAdmissionSuppressesConsent(t *testing.T) {
	f := newWaitingFixtureWithRole(t, "size-m")
	e := f.e
	er := e.mustEnroll()
	h := testHost("build-1")
	h.OS = "darwin"
	h.Arch = "arm64"
	for _, reason := range admissionReasons {
		hb := api.Heartbeat{Host: h, SentAt: e.now(), RunnersOK: true, Provision: &api.ProvisionCapability{AdmissionClosed: reason, Allow: []string{"acme/web"}, Roles: map[string][]string{"acme/web": {"size-s"}}}}
		e.heartbeatOrders(er.AgentToken, hb)
		ov := decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
		for _, g := range ov.Waiting.Groups {
			for _, c := range g.Consent {
				if c.MachineID == er.MachineID {
					t.Fatalf("closed consent %s", reason)
				}
			}
		}
	}
}

func TestWindowsAdmissionNeverOrders(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	e.watch("acme/web")
	er := e.mustEnroll()
	e.login()
	gh := &fakeGitHubRepo{visibility: "private"}
	e.fakeProvisionGitHub(gh)
	h := testHost("win-test-1")
	h.OS = "windows"
	p := &api.ProvisionCapability{Allow: []string{"acme/web"}, Roles: defaultRoles([]string{"acme/web"})}
	hb := api.Heartbeat{Host: h, SentAt: e.now(), RunnersOK: true, Provision: p}
	for _, reason := range append([]string{""}, admissionReasons...) {
		p.AdmissionClosed = reason
		if orders := e.heartbeatOrders(er.AgentToken, hb); len(orders) != 0 {
			t.Fatalf("Windows delivered: %+v", orders)
		}
		m := machineLine(t, e.repoRunners(), er.MachineID)
		want := reason
		if want == "" {
			want = reasonWindows
		}
		if m.Eligible || m.Default || m.Reason != want || m.Fix != "" {
			t.Fatalf("%s: %+v", reason, m)
		}
		d := decode[api.MachineDetail](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines/"+er.MachineID, nil))
		o := d.Machine.RunnerOrders
		if o.State != api.RunnerOrdersUnsupported || o.AdmissionClosed != reason || o.AllowCommand != "" || len(o.DenyCommands) != 0 || len(o.Allow) != 0 {
			t.Fatalf("orders: %+v", o)
		}
		out := e.mustStatus(http.StatusConflict, "POST", "/api/ui/repos/acme/web/provision", api.ProvisionRequest{Token: testPasted, Machines: []api.ProvisionChoice{{MachineID: er.MachineID, Count: 1}}})
		if reason != "" && (!strings.Contains(string(out), admissionWords(reason)) || strings.Contains(string(out), reason)) {
			t.Fatalf("raw refusal: %s", out)
		}
		p.AdmissionClosed = ""
		e.heartbeatOrders(er.AgentToken, hb)
		if m := machineLine(t, e.repoRunners(), er.MachineID); m.Eligible || m.Default || m.Reason != reasonWindows {
			t.Fatalf("cleared reopened Windows: %+v", m)
		}
	}
	if gh.mints.Load() != 0 || gh.reads.Load() != 0 {
		t.Fatal("Windows reached GitHub")
	}
	var n int
	if err := e.st.DB.QueryRow("SELECT COUNT(*) FROM provision_orders").Scan(&n); err != nil || n != 0 {
		t.Fatalf("orders stored: %d %v", n, err)
	}
	f, err := e.st.SetupFacts(context.Background(), []string{"acme/web"})
	if err != nil || f.ProvisionAllowed {
		t.Fatalf("Windows setup eligibility: %+v %v", f, err)
	}
}

func TestAdmissionFactsIgnoreOlderReceiptInSameSecond(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	er := e.mustEnroll()
	ctx := context.Background()
	at := e.now().Truncate(time.Second).Add(time.Second)
	hb := api.Heartbeat{Host: testHost("build-1"), SentAt: at, Provision: &api.ProvisionCapability{Allow: []string{"acme/web"}, AdmissionClosed: api.AdmissionManagedDisabled}, Degraded: []string{api.AdmissionAdminPipeTaken}}
	if _, err := e.st.ApplyHeartbeat(ctx, er.MachineID, at.Add(200*time.Millisecond), hb); err != nil {
		t.Fatal(err)
	}
	for _, p := range []*api.ProvisionCapability{nil, {Allow: []string{"acme/web"}}} {
		hb.Provision = p
		hb.Degraded = nil
		if _, err := e.st.ApplyHeartbeat(ctx, er.MachineID, at.Add(100*time.Millisecond), hb); err != nil {
			t.Fatal(err)
		}
		facts, err := e.st.ProvisionFacts(ctx)
		if err != nil {
			t.Fatal(err)
		}
		f := facts[er.MachineID]
		if f.AdmissionClosed != api.AdmissionManagedDisabled || len(f.Degraded) != 1 || !f.Advertised {
			t.Fatalf("stale overwrite: %+v", f)
		}
	}
	if _, err := e.st.ApplyHeartbeat(ctx, er.MachineID, at.Add(300*time.Millisecond), hb); err != nil {
		t.Fatal(err)
	}
	facts, err := e.st.ProvisionFacts(ctx)
	if err != nil || facts[er.MachineID].AdmissionClosed != "" || len(facts[er.MachineID].Degraded) != 0 {
		t.Fatalf("new receipt failed: %+v %v", facts, err)
	}
}

func TestAdmissionWordTableMatchesContract(t *testing.T) {
	if len(admissionWordTable) != len(admissionReasons) {
		t.Fatal("word table size")
	}
	for _, code := range admissionReasons {
		word, ok := admissionWordTable[code]
		if !ok || !api.ValidAdmissionClosed(code) || word.Short == "" || word.Full == "" {
			t.Fatalf("word table missing %s", code)
		}
	}
}
