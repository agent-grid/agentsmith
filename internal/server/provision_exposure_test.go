package server

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
)

// provisionRegistered runs the flow to a registered order on one machine
// and returns the fake GitHub and the machine.
func provisionRegistered(t *testing.T, e *testEnv) (*fakeGitHubRepo, api.EnrollResponse) {
	t.Helper()
	e.watch("acme/web")
	er := e.mustEnroll()
	e.login()
	e.provBeat(er.AgentToken, []string{"acme/web"})
	f := &fakeGitHubRepo{visibility: "private"}
	e.fakeProvisionGitHub(f)
	e.mustStatus(http.StatusAccepted, "POST", "/api/ui/repos/acme/web/provision",
		api.ProvisionRequest{Token: testPasted, Machines: []api.ProvisionChoice{{MachineID: er.MachineID, Count: 1}}})
	orders := e.provBeat(er.AgentToken, []string{"acme/web"})
	e.provBeat(er.AgentToken, []string{"acme/web"}, api.ProvisionReport{ID: orders[0].ID, State: api.ProvisionRegistered, RunnerNames: []string{"build-1-3f2a"}})
	return f, er
}

// exposureCycle runs the poller's exposure check once, with a read-only
// client for the fake.
func (e *testEnv) exposureCycle() {
	e.t.Helper()
	client, err := github.New(e.srv.jobs.githubBase, testPasted, "test")
	if err != nil {
		e.t.Fatal(err)
	}
	p := &pollCycle{server: e.srv, ctx: context.Background(), client: client, now: e.now().UTC().Truncate(time.Second)}
	if p.checkExposure() {
		e.t.Fatalf("exposure check stopped the cycle: %s", p.status.LastError)
	}
}

func (e *testEnv) exposed() []api.RepoExposure {
	e.t.Helper()
	return decode[api.Overview](e.t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview", nil)).Exposed
}

func (e *testEnv) exposureItem() *mcp.AttentionItem {
	e.t.Helper()
	att, err := e.srv.attention(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	for _, it := range att.Items {
		if it.Kind == mcp.KindRepoExposed {
			return &it
		}
	}
	return nil
}

// A repo with order-created runners that turns public, enables fork-PR
// workflows or can't be read is flagged: critical, or a warning when
// unknown, never treated as safe (security Medium on #159).
func TestRepoExposureWatch(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	f, er := provisionRegistered(t, e)

	// Safe from the checks at mint: nothing flagged, and not re-read within
	// the hour.
	if x := e.exposed(); len(x) != 0 {
		t.Fatalf("flagged right after mint: %+v", x)
	}
	reads := f.reads.Load()
	e.exposureCycle()
	if f.reads.Load() != reads {
		t.Fatal("re-read within the hour")
	}

	// It turns public: the next hourly check flags it as critical, naming
	// the machine to drain.
	f.mu.Lock()
	f.visibility = "public"
	f.mu.Unlock()
	e.advance(exposureEvery)
	e.exposureCycle()
	x := e.exposed()
	if len(x) != 1 || x[0].Repo != "acme/web" || x[0].State != api.ExposurePublic || len(x[0].Machines) != 1 || x[0].Machines[0].ID != er.MachineID {
		t.Fatalf("public: %+v", x)
	}
	it := e.exposureItem()
	if it == nil || it.Severity != mcp.SeverityCritical || it.Evidence.Exposure != api.ExposurePublic || it.Subject.Repo != "acme/web" ||
		strings.Contains(it.Summary, "acme") || it.Next.Args["machine"] != er.MachineID {
		t.Fatalf("attention: %+v", it)
	}

	// Private again but fork-PR workflows on: still critical.
	f.mu.Lock()
	f.visibility, f.forkPR = "private", true
	f.mu.Unlock()
	e.advance(exposureEvery)
	e.exposureCycle()
	if x := e.exposed(); len(x) != 1 || x[0].State != api.ExposureForkPR {
		t.Fatalf("fork PR: %+v", x)
	}

	// A failed read is unknown (a warning), and is retried sooner.
	f.mu.Lock()
	f.forkPR, f.readStatus = false, http.StatusForbidden
	f.mu.Unlock()
	e.advance(exposureEvery)
	e.exposureCycle()
	if x := e.exposed(); len(x) != 1 || x[0].State != api.ExposureUnknown {
		t.Fatalf("read failure: %+v", x)
	}
	if it := e.exposureItem(); it == nil || it.Severity != mcp.SeverityWarning {
		t.Fatalf("unknown attention: %+v", it)
	}
	f.mu.Lock()
	f.readStatus = 0
	f.mu.Unlock()
	e.advance(exposureRetryUnknown)
	e.exposureCycle()
	if x := e.exposed(); len(x) != 0 {
		t.Fatalf("safe again: %+v", x)
	}

	// An answer that doesn't say whether fork PRs run is unknown, not safe,
	// and is retried as soon.
	f.mu.Lock()
	f.forkSilent = true
	f.mu.Unlock()
	e.advance(exposureEvery)
	e.exposureCycle()
	if x := e.exposed(); len(x) != 1 || x[0].State != api.ExposureUnknown {
		t.Fatalf("policy not said: %+v", x)
	}
	f.mu.Lock()
	f.forkSilent = false
	f.mu.Unlock()
	e.advance(exposureRetryUnknown)
	e.exposureCycle()
	if x := e.exposed(); len(x) != 0 {
		t.Fatalf("safe once said: %+v", x)
	}

	// No check for a long time (GitHub disconnected): unknown, not safe.
	e.advance(exposureStale + time.Minute)
	if x := e.exposed(); len(x) != 1 || x[0].State != api.ExposureUnknown {
		t.Fatalf("stale: %+v", x)
	}
}

// An error from setting up the GitHub client never carries the token into
// the response or the logs (security Low on #159).
func TestProvisionClientErrorHidesToken(t *testing.T) {
	e := newTestEnv(t)
	logs := e.captureLogs()
	e.watch("acme/web")
	er := e.mustEnroll()
	e.login()
	e.provBeat(er.AgentToken, []string{"acme/web"})
	e.srv.jobs.githubBase = "ftp://github.example.com"
	resp, out := e.do("POST", "/api/ui/repos/acme/web/provision",
		api.ProvisionRequest{Token: testPasted, Machines: []api.ProvisionChoice{{MachineID: er.MachineID, Count: 1}}})
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	if strings.Contains(string(out), testPasted) || strings.Contains(logs.String(), testPasted) {
		t.Fatal("the token leaked from a client setup error")
	}
	if _, _, _, err := e.srv.provisionMint(context.Background(), testPasted, "acme/web", 1); err == nil || strings.Contains(err.Error(), testPasted) {
		t.Fatalf("mint error: %v", err)
	}
}

// Remember stores the token only once the request exists: a request
// refused at the last step stores nothing (security Low on #159).
func TestProvisionRememberAfterCreate(t *testing.T) {
	e := newTestEnv(t)
	e.watch("acme/web")
	er := e.mustEnroll()
	e.login()
	e.provBeat(er.AgentToken, []string{"acme/web"})
	e.fakeProvisionGitHub(&fakeGitHubRepo{visibility: "private"})
	// Another request for acme/web is stored between the checks and ours.
	e.srv.prov.beforeCreate = func() {
		now := e.now()
		err := e.st.CreateProvisionRequest(context.Background(), store.ProvisionCreate{Actor: store.ActorDashboard, Request: store.ProvisionRequestRow{
			ID: "11111111111111111111111111111111", Repo: "acme/web", CreatedAt: now, CreatedBy: store.ActorDashboard,
			Orders: []store.ProvisionOrderRow{{ID: "22222222222222222222222222222222", MachineID: "m_other", Kind: api.ProvisionAdd, Count: 1, ExpiresAt: now.Add(time.Hour)}},
		}})
		if err != nil {
			t.Error(err)
		}
	}
	resp, out := e.do("POST", "/api/ui/repos/acme/web/provision",
		api.ProvisionRequest{Token: testPasted, Remember: true, Password: testPassword, Machines: []api.ProvisionChoice{{MachineID: er.MachineID, Count: 1}}})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("raced request: %d %s", resp.StatusCode, out)
	}
	if _, found, _ := e.st.GetSecret(context.Background(), store.SecretGitHubProvisionToken); found {
		t.Fatal("remembered for a refused request")
	}
	if len(e.srv.prov.tokens) != 0 {
		t.Fatal("registration tokens kept for a refused request")
	}
}

// An order refused by the server for a drain still takes a late report:
// the agent may have picked it up before the drain (slot 2 on #159).
func TestProvisionLateReportAfterDrain(t *testing.T) {
	e := newTestEnv(t)
	e.watch("acme/web")
	er := e.mustEnroll()
	e.login()
	e.provBeat(er.AgentToken, []string{"acme/web"})
	e.fakeProvisionGitHub(&fakeGitHubRepo{visibility: "private"})
	st := decode[api.ProvisionRequestState](t, e.mustStatus(http.StatusAccepted, "POST", "/api/ui/repos/acme/web/provision",
		api.ProvisionRequest{Token: testPasted, Machines: []api.ProvisionChoice{{MachineID: er.MachineID, Count: 1}}}))
	orders := e.provBeat(er.AgentToken, []string{"acme/web"})
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/machines/"+er.MachineID+"/drain", api.DrainRequest{Until: api.UntilUndrain})
	got := decode[api.ProvisionRequestState](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/provision-requests/"+st.ID, nil))
	if got.Machines[0].State != api.ProvisionRefused {
		t.Fatalf("after drain: %s", got.Machines[0].State)
	}
	e.provBeat(er.AgentToken, []string{"acme/web"}, api.ProvisionReport{ID: orders[0].ID, State: api.ProvisionRegistered, RunnerNames: []string{"build-1-3f2a"}})
	got = decode[api.ProvisionRequestState](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/provision-requests/"+st.ID, nil))
	if got.Machines[0].State != api.ProvisionRegistered || len(got.Machines[0].RunnerNames) != 1 {
		t.Fatalf("late report: %+v", got.Machines[0])
	}
	// A state the agent reported is final: a later different report is ignored.
	e.provBeat(er.AgentToken, []string{"acme/web"}, api.ProvisionReport{ID: orders[0].ID, State: api.ProvisionFailed, Error: "x"})
	got = decode[api.ProvisionRequestState](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/provision-requests/"+st.ID, nil))
	if got.Machines[0].State != api.ProvisionRegistered {
		t.Fatalf("final moved: %s", got.Machines[0].State)
	}
}
