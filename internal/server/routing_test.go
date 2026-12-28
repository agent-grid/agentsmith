package server

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// routingFixture: build-1 has two acme/web runners (one with linux, one
// with gpu too), mac-1 has an acme/web runner without linux, and build-3
// only an org runner of acme. Jobs: test on [self-hosted, linux], gpu on
// [self-hosted, gpu], lint on ubuntu-latest.
type routingFixture struct {
	e                    *testEnv
	build1, mac1, build3 api.EnrollResponse
}

func newRoutingFixture(t *testing.T) *routingFixture {
	t.Helper()
	e := newTestEnv(t)
	e.freeze()
	e.watch("acme/web")
	f := &routingFixture{e: e, build1: e.mustEnroll(), mac1: e.mustEnroll(), build3: e.mustEnroll()}
	e.login()
	for _, id := range []string{f.build1.MachineID, f.mac1.MachineID, f.build3.MachineID} {
		name := map[string]string{f.build1.MachineID: "build-1", f.mac1.MachineID: "mac-1", f.build3.MachineID: "build-3"}[id]
		if _, err := e.st.DB.Exec(`UPDATE machines SET display_name = ? WHERE id = ?`, name, id); err != nil {
			t.Fatal(err)
		}
	}
	f.beat(f.build1, "linux", "amd64",
		api.RunnerState{RootHash: "aaaaaaaaaaa1", Name: "build-1-a", Scope: "acme/web", Managed: true, Listener: true},
		api.RunnerState{RootHash: "aaaaaaaaaaa2", Name: "build-1-b", Scope: "acme/web", Managed: true, Listener: true, Labels: []string{"gpu"}})
	f.beat(f.mac1, "darwin", "arm64",
		api.RunnerState{RootHash: "bbbbbbbbbbb1", Name: "mac-1-a", Scope: "acme/web", Listener: true})
	f.beat(f.build3, "linux", "amd64",
		api.RunnerState{RootHash: "ccccccccccc1", Name: "build-3-org", Scope: "acme", Managed: true, Listener: true})
	now := e.now()
	for i, j := range []struct{ name, labels string }{
		{"test", `["self-hosted","linux"]`}, {"gpu", `["self-hosted","gpu"]`}, {"lint", `["ubuntu-latest"]`},
	} {
		if _, err := e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, conclusion, created_at, labels_json)
			VALUES (?, 1, 'acme/web', 'CI', ?, 'completed', 'success', ?, ?)`, 100+i, j.name, now.Add(-time.Hour).Unix(), j.labels); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f *routingFixture) beat(er api.EnrollResponse, goos, arch string, runners ...api.RunnerState) {
	f.e.t.Helper()
	h := testHost("build-1")
	h.OS, h.Arch = goos, arch
	if code, out := f.e.heartbeat(er.AgentToken, api.Heartbeat{SentAt: f.e.now(), Host: h, RunnersOK: true, Runners: runners,
		Samples: []api.Sample{sampleAt(f.e.now().Add(-time.Hour), intp(len(runners)), intp(0))}}); code != http.StatusOK {
		f.e.t.Fatalf("heartbeat: %d %s", code, out)
	}
}

func (f *routingFixture) routing() map[string]api.RoutingJob {
	f.e.t.Helper()
	r := decode[api.Routing](f.e.t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/repos/acme/web/routing", nil))
	out := map[string]api.RoutingJob{}
	for _, it := range r.Items {
		out[it.Job] = it
	}
	return out
}

// listMac puts mac-1's runner in GitHub's runner list for the repo.
func (f *routingFixture) listMac(t *testing.T) {
	t.Helper()
	if _, err := f.e.st.DB.Exec(`INSERT INTO gh_runners (repo, id, name, os, status, busy, labels_json, seen_at)
		VALUES ('acme/web', 501, 'mac-1-a', 'macOS', 'online', 0, '["self-hosted","macOS","ARM64"]', ?)`, f.e.now().Unix()); err != nil {
		t.Fatal(err)
	}
}

func lineFor(t *testing.T, j api.RoutingJob, id string) api.RoutingMachine {
	t.Helper()
	for _, m := range j.Machines {
		if m.MachineID == id {
			return m
		}
	}
	t.Fatalf("no line for %s", id)
	return api.RoutingMachine{}
}

func TestRoutingReasons(t *testing.T) {
	f := newRoutingFixture(t)
	r := f.routing()
	test := r["test"]
	if test.EligibleRunners != 2 || test.Hosted || test.Machines[0].MachineID != f.build1.MachineID {
		t.Fatalf("test: %+v", test)
	}
	if m := lineFor(t, test, f.mac1.MachineID); m.Reason != api.RoutingLabelsUnknown || m.PossibleRunners != 1 || m.PossibleLabelsUnknown != 1 {
		t.Fatalf("mac-1, labels never read: %+v", m)
	}
	if m := lineFor(t, test, f.build3.MachineID); m.Reason != api.RoutingOrgRunner || m.PossibleRunners != 1 || m.EligibleRunners != 0 {
		t.Fatalf("build-3: %+v", m)
	}
	if test.PossibleRunners != 2 || test.PossibleLabelsUnknown != 1 {
		t.Fatalf("possible: %d", test.PossibleRunners)
	}
	if gpu := r["gpu"]; lineFor(t, gpu, f.build1.MachineID).EligibleRunners != 1 {
		t.Fatalf("gpu: %+v", gpu)
	}
	if lint := r["lint"]; !lint.Hosted || lint.EligibleRunners != 0 {
		t.Fatalf("lint: %+v", lint)
	}

	// Its labels read from GitHub's list: a mismatch is one again.
	f.listMac(t)
	if m := lineFor(t, f.routing()["test"], f.mac1.MachineID); m.Reason != api.RoutingLabelMismatch || len(m.MissingLabels) != 1 || m.MissingLabels[0] != "linux" || m.PossibleRunners != 0 {
		t.Fatalf("mac-1: %+v", m)
	}

	// Draining, then offline: matching runners no longer count.
	f.e.mustStatus(http.StatusOK, "PUT", "/api/ui/machines/"+f.build1.MachineID+"/drain", api.DrainRequest{Until: api.UntilUndrain})
	if m := lineFor(t, f.routing()["test"], f.build1.MachineID); m.Reason != api.RoutingDraining || m.EligibleRunners != 0 {
		t.Fatalf("draining: %+v", m)
	}
	f.e.mustStatus(http.StatusOK, "DELETE", "/api/ui/machines/"+f.build1.MachineID+"/drain", nil)
	f.e.advance(3 * time.Minute)
	if m := lineFor(t, f.routing()["test"], f.build1.MachineID); m.Reason != api.RoutingOffline || m.OfflineSince == nil {
		t.Fatalf("offline: %+v", m)
	}
}

func TestRoutingNoRunner(t *testing.T) {
	e := newTestEnv(t)
	e.watch("acme/web")
	er := e.mustEnroll()
	e.login()
	if code, out := e.heartbeat(er.AgentToken, api.Heartbeat{SentAt: e.now(), Host: testHost("build-1"), RunnersOK: true,
		Runners: []api.RunnerState{{RootHash: "aaaaaaaaaaa1", Name: "other", Scope: "acme/api", Listener: true}}}); code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, out)
	}
	if _, err := e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, created_at, labels_json)
		VALUES (1, 1, 'acme/web', 'CI', 'test', 'queued', ?, '["self-hosted"]')`, e.now().Unix()); err != nil {
		t.Fatal(err)
	}
	r := decode[api.Routing](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/repos/acme/web/routing", nil))
	if len(r.Items) != 1 || r.Items[0].Machines[0].Reason != api.RoutingNoRunner {
		t.Fatalf("%+v", r)
	}
}

func TestPlacement(t *testing.T) {
	f := newRoutingFixture(t)
	e := f.e
	created := e.now().Add(-time.Hour)
	ins := func(id int64, runner, machineID, ranOn string, queue time.Duration) {
		t.Helper()
		if _, err := e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, conclusion, created_at, started_at, completed_at,
			runner_name, ran_on, machine_id, labels_json) VALUES (?, 2, 'acme/web', 'CI', 'test', 'completed', 'success', ?, ?, ?, ?, ?, ?, '["self-hosted","linux"]')`,
			id, created.Unix(), created.Add(queue).Unix(), created.Add(queue+time.Minute).Unix(), runner, ranOn, nullIfEmpty(machineID)); err != nil {
			t.Fatal(err)
		}
	}
	get := func(id int64) api.Placement {
		return decode[api.Placement](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/jobs/"+strconv.FormatInt(id, 10)+"/placement", nil))
	}
	ins(201, "build-1-a", f.build1.MachineID, api.RanOnFleet, 5*time.Second)
	p := get(201)
	// build-1's sample at the job's creation shows 2 online, 0 busy.
	if p.Reason != api.PlacementMatched || p.Eligible != 2 || p.Idle == nil || *p.Idle != 2 || !p.IdleApproximate || p.Machine != "build-1" {
		t.Fatalf("matched: %+v", p)
	}
	ins(202, "mac-1-a", f.mac1.MachineID, api.RanOnFleet, 0)
	if p := get(202); p.Reason != api.PlacementObserved {
		t.Fatalf("observed: %+v", p)
	}
	ins(203, "GitHub Actions 2", "", api.RanOnHosted, 0)
	if p := get(203); p.Reason != api.PlacementHosted {
		t.Fatalf("hosted: %+v", p)
	}
	// All busy at creation and a 6-minute wait.
	if _, err := e.st.DB.Exec(`UPDATE samples SET runners_busy = runners_online WHERE machine_id = ?`, f.build1.MachineID); err != nil {
		t.Fatal(err)
	}
	ins(204, "build-1-b", f.build1.MachineID, api.RanOnFleet, 6*time.Minute)
	if p := get(204); p.Reason != api.PlacementWaitedBusy || p.Idle == nil || *p.Idle != 0 {
		t.Fatalf("waited: %+v", p)
	}
	// Held for 5 days and let go 6 minutes before it started (#781): what was idle
	// then counts, not when it was created.
	if _, err := e.st.DB.Exec(`UPDATE jobs SET released_at = created_at, created_at = created_at - 432000 WHERE id = 204`); err != nil {
		t.Fatal(err)
	}
	if p := get(204); p.Reason != api.PlacementWaitedBusy || p.Idle == nil || *p.Idle != 0 || p.QueueS == nil || *p.QueueS != 360 {
		t.Fatalf("let go: %+v", p)
	}
	e.mustStatus(http.StatusNotFound, "GET", "/api/ui/jobs/999/placement", nil)
}

func TestMCPRouting(t *testing.T) {
	f := newRoutingFixture(t)
	f.listMac(t)
	s := f.e.srv
	res := structured(t, callTool(t, s, "get_routing", map[string]any{"repo": "acme/web", "job": "test"}))
	its := items(res, "items")
	if len(its) != 1 {
		t.Fatalf("items: %v", res)
	}
	raw, _ := json.Marshal(its[0])
	for _, want := range []string{`"eligible_runners":2`, `"reason":"label_mismatch"`, `"missing_labels":["linux"]`, `"reason":"org_runner"`, `"name":"mac-1"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("get_routing lacks %s: %s", want, raw)
		}
	}
	if r := callTool(t, s, "get_routing", map[string]any{"repo": "acme/other"}); r["isError"] != true {
		t.Fatalf("unwatched repo: %v", r)
	}
	if _, err := f.e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, conclusion, created_at, started_at, completed_at,
		runner_name, ran_on, machine_id, labels_json) VALUES (301, 3, 'acme/web', 'CI', 'test', 'completed', 'success', ?, ?, ?, 'build-1-a', 'fleet', ?, '["self-hosted","linux"]')`,
		f.e.now().Add(-time.Hour).Unix(), f.e.now().Add(-time.Hour).Unix(), f.e.now().Add(-50*time.Minute).Unix(), f.build1.MachineID); err != nil {
		t.Fatal(err)
	}
	job := structured(t, callTool(t, s, "get_job", map[string]any{"job_id": 301}))
	pl, _ := job["placement"].(map[string]any)
	if pl["reason"] != "matched" || pl["idle_approximate"] != true {
		t.Fatalf("placement: %v", job)
	}
	if m, _ := pl["machine"].(map[string]any); m["name"] != "build-1" {
		t.Fatalf("placement machine: %v", pl)
	}
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
