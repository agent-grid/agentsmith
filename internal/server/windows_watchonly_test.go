package server

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// Windows is watch-only until managed runners exist there (SPEC.md §3.6,
// #350): a fixed runner-orders state and fleet-list reason, never a command,
// whatever the agent reported. macOS and Linux answers are unchanged.

var windowsOrders = &api.RunnerOrders{State: api.RunnerOrdersUnsupported, Allow: []api.RunnerOrderEntry{}}

func TestRunnerOrdersWindowsUnsupportedUnixUnchanged(t *testing.T) {
	const placeholder = "sudo agentsmith agent provision allow OWNER/REPO --labels <size>"
	deny := []string{"sudo agentsmith agent provision deny acme/web"}
	cases := []struct {
		name  string
		fact  store.ProvisionFact
		root  bool
		state string // on macOS and Linux
		allow string
		deny  []string
	}{
		{"not advertised", store.ProvisionFact{}, false, api.RunnerOrdersOff, placeholder, nil},
		{"advertised", store.ProvisionFact{Advertised: true, Allow: []string{"acme/web"}, Roles: map[string][]string{"acme/web": {"size-s"}}}, false, api.RunnerOrdersOn, "", deny},
		{"before role labels", store.ProvisionFact{Advertised: true, Allow: []string{"acme/web"}}, false, api.RunnerOrdersTooOld, placeholder, deny},
		{"privileged", store.ProvisionFact{}, true, api.RunnerOrdersRoot, placeholder, nil},
		{"draining", store.ProvisionFact{Advertised: true, Allow: []string{"acme/web"}, Roles: map[string][]string{"acme/web": {"size-s"}}, Draining: true}, false, api.RunnerOrdersOn, "", deny},
	}
	row := func(goos, agent string, root bool) store.MachineRow {
		return store.MachineRow{ID: "m1", DisplayName: "build-1", Host: api.Host{OS: goos, Arch: "amd64", AgentVersion: agent, RunsAsRoot: root}}
	}
	for _, tc := range cases {
		for _, goos := range []string{"windows", "Windows", "WINDOWS"} {
			for _, agent := range []string{api.Version, "v0.0.1"} { // v0.0.1: an older agent
				for _, target := range [][2]string{{"", ""}, {"acme/web", "size-m"}} {
					if got := runnerOrders(row(goos, agent, tc.root), tc.fact, target[0], target[1]); !tc.fact.Advertised && !reflect.DeepEqual(got, windowsOrders) {
						t.Errorf("%s on %s (agent %s, repo %q): %+v", tc.name, goos, agent, target[0], got)
					}
				}
			}
		}
		for _, goos := range []string{"linux", "darwin"} {
			got := runnerOrders(row(goos, api.Version, tc.root), tc.fact, "", "")
			if got.State != tc.state || got.AllowCommand != tc.allow || !reflect.DeepEqual(got.DenyCommands, tc.deny) {
				t.Errorf("%s on %s changed: %+v", tc.name, goos, got)
			}
		}
	}
	// With a repo to name, the Unix command names it.
	for _, goos := range []string{"linux", "darwin"} {
		if got := runnerOrders(row(goos, api.Version, false), store.ProvisionFact{}, "acme/web", ""); got.State != api.RunnerOrdersOff || got.Repo != "acme/web" ||
			got.AllowCommand != "sudo agentsmith agent provision allow acme/web --labels <size>" {
			t.Errorf("%s with a repo changed: %+v", goos, got)
		}
	}
	// A suggestion that named a Windows machine all the same is not shown.
	w := waitPicture{consent: map[string]consentSuggestion{"m1": {
		WaitingConsent: api.WaitingConsent{MachineID: "m1", Reason: api.ConsentProvisionOff, Role: "size-m", Command: "sudo agentsmith agent provision allow acme/web --labels size-m"},
		repo:           "acme/web"}}}
	if got := (consentInfo{}).of(row("windows", api.Version, false), w); !reflect.DeepEqual(got, windowsOrders) {
		t.Errorf("suggestion reached a Windows machine: %+v", got)
	}
	if got := (consentInfo{}).of(row("linux", api.Version, false), w); got.AllowCommand != "sudo agentsmith agent provision allow acme/web --labels size-m" {
		t.Errorf("Linux suggestion changed: %+v", got)
	}
}

// Consent suggestions never name a Windows machine, so no waiting-job hint
// carries a sudo line for one; the Linux machine beside it is suggested.
func TestConsentNeverSuggestsWindows(t *testing.T) {
	row := func(id, goos string) routeMachine {
		return routeMachine{current: true, row: store.MachineRow{ID: id, DisplayName: id, Host: api.Host{OS: goos, Arch: "amd64", AgentVersion: api.Version}}}
	}
	machines := []routeMachine{row("win-1", "windows"), row("win-2", "Windows"), row("build-1", "linux")}
	facts := map[string]store.ProvisionFact{"win-2": {Advertised: true, Allow: []string{"acme/api"}, Roles: map[string][]string{"acme/api": {"size-s"}}}}
	calm := func(routeMachine) (pressureFacts, error) { return pressureFacts{}, nil }
	roleOK := func(string, string) (string, error) { return "", nil }
	for askOS, want := range map[string][]string{"": {"build-1"}, "Windows": nil} {
		ag := &api.WaitingGroup{Repo: "acme/web", Labels: []string{"self-hosted", "size-m"}, Cause: api.WaitingNoMatch,
			Ask: &api.WaitingAsk{OS: askOS, Labels: []string{"size-m"}}}
		if err := consentFor(ag, machines, facts, calm, roleOK, nil); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, c := range ag.Consent {
			got = append(got, c.MachineID)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("ask %q: suggested %v, want %v", askOS, got, want)
		}
	}
}

// The fleet list ("Run this repo on my fleet") and the Machines API over
// HTTP: an online Windows machine is listed, not eligible, with the fixed
// reason and no fix in every prior state; an order for it is refused with
// the list's sentence; Linux and macOS lines keep their reasons.
func TestWindowsFleetListAndOrders(t *testing.T) {
	e := newTestEnv(t)
	e.watch("acme/web")
	win, lin, mac := e.mustEnroll(), e.mustEnroll(), e.mustEnroll()
	e.login()
	beat := func(er api.EnrollResponse, goos string, root bool, prov *api.ProvisionCapability) {
		t.Helper()
		h := testHost("build-1")
		h.OS, h.RunsAsRoot = goos, root
		if code, out := e.heartbeat(er.AgentToken, api.Heartbeat{SentAt: e.now(), Host: h, RunnersOK: true, Provision: prov}); code != http.StatusOK {
			t.Fatalf("heartbeat: %d %s", code, out)
		}
	}
	allowed := func(roles map[string][]string) *api.ProvisionCapability {
		return &api.ProvisionCapability{Allow: []string{"acme/web"}, Roles: roles, Reports: []api.ProvisionReport{}}
	}
	check := func(name, unixReason, unixFix string) {
		t.Helper()
		rr := e.repoRunners()
		if m := machineLine(t, rr, win.MachineID); m.Eligible || m.Default || m.Reason != "windows_unsupported" || m.Fix != "" {
			t.Errorf("%s: Windows line %+v", name, m)
		}
		for _, er := range []api.EnrollResponse{lin, mac} {
			if m := machineLine(t, rr, er.MachineID); m.Reason != unixReason || m.Fix != unixFix || m.Eligible != (unixReason == "") {
				t.Errorf("%s: Unix line changed: %+v", name, m)
			}
		}
		for _, m := range decode[api.List[api.Machine]](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines", nil)).Items {
			if m.ID == win.MachineID && !reflect.DeepEqual(m.RunnerOrders, windowsOrders) {
				t.Errorf("%s: Windows runner orders %+v", name, m.RunnerOrders)
			}
		}
		if d := decode[api.MachineDetail](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines/"+win.MachineID, nil)); !reflect.DeepEqual(d.Machine.RunnerOrders, windowsOrders) {
			t.Errorf("%s: Windows machine page %+v", name, d.Machine.RunnerOrders)
		}
	}
	all := func(root bool, prov *api.ProvisionCapability) {
		t.Helper()
		beat(win, "windows", root, nil)
		beat(lin, "linux", root, prov)
		beat(mac, "darwin", root, prov)
	}
	all(false, nil)
	check("not advertised", reasonProvOff, "sudo agentsmith agent provision allow acme/web --labels <size>")
	all(true, nil)
	check("privileged", reasonRoot, rootFixCommand)
	all(false, allowed(defaultRoles([]string{"acme/web"})))
	check("advertised", "", "")

	// An order for the Windows machine is refused with the list's sentence.
	name := machineLine(t, e.repoRunners(), win.MachineID).Name
	out := e.mustStatus(http.StatusConflict, "POST", "/api/ui/repos/acme/web/provision",
		api.ProvisionRequest{Token: testPasted, Machines: []api.ProvisionChoice{{MachineID: win.MachineID, Count: 1}}})
	if want := name + " can't take runners: Runners on Windows aren't available yet."; !strings.Contains(string(out), want) || strings.Contains(string(out), "sudo") {
		t.Errorf("refusal: %s", out)
	}

	for _, er := range []api.EnrollResponse{win, lin, mac} {
		e.mustStatus(http.StatusOK, "PUT", "/api/ui/machines/"+er.MachineID+"/drain", api.DrainRequest{Until: api.UntilUndrain})
	}
	all(false, allowed(defaultRoles([]string{"acme/web"})))
	check("draining", reasonDraining, "")

	// Offline stays the first check, for Windows too.
	e.advance(3 * time.Minute)
	if m := machineLine(t, e.repoRunners(), win.MachineID); m.Reason != reasonOffline || m.OfflineSince == nil {
		t.Errorf("offline Windows machine: %+v", m)
	}
}
