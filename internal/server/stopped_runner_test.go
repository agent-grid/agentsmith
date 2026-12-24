package server

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
)

// #603: a runner without a listener whose service is disabled is stopped on
// purpose. It leaves offline, every warning and the eligible runners. With an
// enabled or unknown service (an older agent) it is offline, as before.
func TestStoppedOnPurpose(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	e.login()
	er := e.mustEnroll()
	beat := func(state string, managed, listener bool) {
		t.Helper()
		e.advance(10 * time.Second)
		now := e.now()
		online := intp(1)
		if listener {
			online = intp(2)
		}
		// Ten minutes with one runner fewer than the hour's peak.
		samples := []api.Sample{sampleAt(now.Add(-20*time.Minute), intp(2), intp(0))}
		for i := 10; i >= 0; i-- {
			samples = append(samples, sampleAt(now.Add(-time.Duration(i)*time.Minute), online, intp(0)))
		}
		hb := api.Heartbeat{SentAt: now, Host: testHost("build-1"), RunnersOK: true, Samples: samples, Runners: []api.RunnerState{
			{RootHash: "00000000000a", Name: "build-1-a", Scope: "acme/web", Managed: true, Listener: true, Labels: []string{"ci"}},
			{RootHash: "00000000000b", Name: "build-1-b", Scope: "acme/web", Managed: managed, Listener: listener, ServiceState: state, Labels: []string{"gpu"}},
		}}
		if code, out := e.heartbeat(er.AgentToken, hb); code != http.StatusOK {
			t.Fatalf("heartbeat: %d %s", code, out)
		}
	}
	for _, tc := range []struct {
		name, state string
		managed     bool
		listener    bool
		want        api.Counts
		attention   bool
	}{
		{"disabled", api.ServiceDisabled, false, false, api.Counts{Total: 2, Online: 1, Stopped: 1}, false},
		{"enabled", api.ServiceEnabled, false, false, api.Counts{Total: 2, Online: 1, Offline: 1}, false},
		{"old agent", "", false, false, api.Counts{Total: 2, Online: 1, Offline: 1}, false},
		{"a later agent's state", "paused\x1b[31m", false, false, api.Counts{Total: 2, Online: 1, Offline: 1}, false},
		{"managed", api.ServiceDisabled, true, false, api.Counts{Total: 2, Online: 1, Offline: 1}, true},
		{"disabled but listening", api.ServiceDisabled, false, true, api.Counts{Total: 2, Online: 2}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A fresh history: the samples of the case before are not this one's.
			if _, err := e.st.DB.Exec(`DELETE FROM samples`); err != nil {
				t.Fatal(err)
			}
			beat(tc.state, tc.managed, tc.listener)
			m := decode[api.List[api.Machine]](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines", nil)).Items[0]
			if m.Runners != tc.want {
				t.Errorf("machine %+v, want %+v", m.Runners, tc.want)
			}
			ov := decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
			if ov.Runners != tc.want {
				t.Errorf("overview %+v, want %+v", ov.Runners, tc.want)
			}
			scoped := decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h&runner_labels=gpu", nil))
			if one := scoped.Runners; one.Total != 1 || one.Stopped != tc.want.Stopped || one.Offline != tc.want.Offline {
				t.Errorf("scoped overview %+v", one)
			}
			match := decode[api.RunnerLabels](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/runner-labels?runner_labels=gpu", nil)).Matching
			if match.Total != 1 || match.Stopped != tc.want.Stopped || (match.Online == 1) != tc.listener {
				t.Errorf("matching %+v", match)
			}
			d := decode[api.MachineDetail](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines/"+er.MachineID+"?window=1h", nil))
			if got := d.RunnerList[1].StoppedOnPurpose(); got != (tc.want.Stopped == 1) {
				t.Errorf("runner row stopped on purpose: %v", got)
			}
			if s := d.RunnerList[1].ServiceState; s != api.KnownServiceState(tc.state) {
				t.Errorf("service_state %q reached the UI", s)
			}
			status := map[bool]string{true: "online", false: "offline"}[tc.listener]
			if tc.want.Stopped == 1 {
				status = "stopped"
			}
			page := e.repoRunners().Runners
			if i := slices.IndexFunc(page, func(r api.RepoRunner) bool { return r.Name == "build-1-b" }); i < 0 || page[i].Status != status {
				t.Errorf("repo page %+v, want build-1-b %s", page, status)
			}
			found := false
			for _, it := range items(structured(t, callTool(t, e.srv, "what_needs_attention", nil)), "items") {
				found = found || strings.HasPrefix(it.(map[string]any)["id"].(string), mcp.KindRunnerFailing)
			}
			if found != tc.attention {
				t.Errorf("attention %v, want %v", found, tc.attention)
			}
		})
	}
	// After a failed scan its state is not known: counted once, as unknown.
	beat(api.ServiceDisabled, false, false)
	e.advance(time.Second)
	if code, out := e.heartbeat(er.AgentToken, api.Heartbeat{SentAt: e.now(), Host: testHost("build-1")}); code != http.StatusOK {
		t.Fatalf("failed scan: %d %s", code, out)
	}
	match := decode[api.RunnerLabels](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/runner-labels?runner_labels=gpu", nil)).Matching
	if want := (api.RunnerLabelCounts{Total: 1, Unknown: 1}); match != want {
		t.Errorf("after a failed scan %+v, want %+v", match, want)
	}
	// Offline machine: the disabled service stays what it was.
	beat(api.ServiceDisabled, false, false)
	e.advance(time.Minute)
	m := decode[api.List[api.Machine]](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines", nil)).Items[0]
	if want := (api.Counts{Total: 2, Offline: 1, Stopped: 1}); m.Runners != want {
		t.Errorf("offline machine %+v, want %+v", m.Runners, want)
	}
}

// A stopped runner is never eligible; one that is merely down still is.
func TestRouteLineStopped(t *testing.T) {
	gpu := []string{"gpu"}
	off := routeRunner{labels: gpu, stopped: true}
	line := func(rs ...routeRunner) api.RoutingMachine {
		return routeLine(routeMachine{current: true, runners: rs}, gpu)
	}
	if l := line(off); l.EligibleRunners != 0 || l.PossibleRunners != 0 || l.Reason != api.RoutingStopped {
		t.Errorf("only a stopped one: %+v", l)
	}
	if l := line(off, routeRunner{labels: gpu}); l.EligibleRunners != 1 || l.Reason != "" {
		t.Errorf("beside a serving one: %+v", l)
	}
	if l := line(off, routeRunner{labels: gpu, possible: true}); l.PossibleRunners != 1 || l.Reason != api.RoutingOrgRunner {
		t.Errorf("beside a possible one: %+v", l)
	}
	if l := line(routeRunner{labels: []string{"ci"}, stopped: true}); l.Reason != api.RoutingLabelMismatch {
		t.Errorf("a stopped one without the label: %+v", l)
	}
}

// Stopped on purpose is no answer to an exposed folder: the security item stays.
func TestStoppedRunnerStaysExposed(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	er := e.mustEnroll()
	host := testHost("build-1")
	host.OS = "windows"
	hb := api.Heartbeat{SentAt: e.now(), Host: host, RunnersOK: true, Runners: []api.RunnerState{
		{RootHash: "00000000000a", Name: "build-1-a", Scope: "acme/web", ServiceState: api.ServiceDisabled, Exposed: []string{api.ExposedWrite}},
	}}
	if code, out := e.heartbeat(er.AgentToken, hb); code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, out)
	}
	got := items(structured(t, callTool(t, e.srv, "what_needs_attention", nil)), "items")
	want := mcp.KindObservedRunnerExposed + ":" + er.MachineID + ":00000000000a"
	if !slices.ContainsFunc(got, func(it any) bool { return it.(map[string]any)["id"] == want }) {
		t.Fatalf("items %v, want %s among them", got, want)
	}
}
