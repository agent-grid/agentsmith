package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/runnername"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

const (
	testPasted = "asa_TESTPASTEDTOKEN"
	testRegTok = "asa_TESTREGISTRATION"
)

// fakeGitHubRepo serves acme/web's repo read, fork-PR policy and runner
// registration for the pasted token only.
type fakeGitHubRepo struct {
	visibility string
	forkPR     bool
	forkSilent bool     // the policy answer lacks its field
	mintStatus int      // 0: mint succeeds
	readStatus int      // 0: the repo read succeeds
	runners    []string // names GitHub lists for the repo
	reads      atomic.Int32
	mints      atomic.Int32
	mu         sync.Mutex
	auth       []string
}

func (e *testEnv) fakeProvisionGitHub(f *fakeGitHubRepo) {
	e.t.Helper()
	ts := testutil.NewServer(e.t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.auth = append(f.auth, r.Header.Get("Authorization"))
		f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+testPasted {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		visibility, forkPR, forkSilent, readStatus := f.visibility, f.forkPR, f.forkSilent, f.readStatus
		f.mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/web":
			f.reads.Add(1)
			if readStatus != 0 {
				w.WriteHeader(readStatus)
				return
			}
			testJSON(e.t, w, map[string]any{"default_branch": "main", "private": visibility != "public", "visibility": visibility})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/web/actions/permissions/fork-pr-workflows-private-repos":
			if forkSilent {
				testJSON(e.t, w, map[string]any{})
				return
			}
			testJSON(e.t, w, map[string]any{"run_workflows_from_fork_pull_requests": forkPR})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/web/actions/runners":
			f.mu.Lock()
			list := []map[string]any{}
			for i, n := range f.runners {
				list = append(list, map[string]any{"id": i + 1, "name": n, "status": "online", "labels": []any{}})
			}
			f.mu.Unlock()
			testJSON(e.t, w, map[string]any{"total_count": len(list), "runners": list})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/web/actions/runners/registration-token":
			if f.mintStatus != 0 {
				w.WriteHeader(f.mintStatus)
				return
			}
			n := f.mints.Add(1)
			testJSON(e.t, w, github.Registration{Token: testRegTok + string(rune('A'+n-1)), Expires: e.now().Add(time.Hour)})
		default:
			http.NotFound(w, r)
		}
	}))
	e.t.Cleanup(ts.Close)
	e.srv.jobs.githubBase = ts.URL
}

func (e *testEnv) watch(repos ...string) {
	e.t.Helper()
	if err := e.st.PutSetting(context.Background(), store.SettingWatchedRepos, repos); err != nil {
		e.t.Fatal(err)
	}
}

// provBeat sends a heartbeat with a provision capability (nil allow: none)
// and returns the orders of the reply.
func (e *testEnv) provBeat(token string, allow []string, reports ...api.ProvisionReport) []api.ProvisionOrder {
	e.t.Helper()
	hb := api.Heartbeat{SentAt: e.now(), Host: testHost("build-1"), RunnersOK: true}
	if allow != nil {
		if reports == nil {
			reports = []api.ProvisionReport{}
		}
		hb.Provision = &api.ProvisionCapability{Allow: allow, Reports: reports, Roles: defaultRoles(allow)}
	}
	code, out := e.heartbeat(token, hb)
	if code != http.StatusOK {
		e.t.Fatalf("heartbeat: %d %s", code, out)
	}
	return decode[api.HeartbeatResponse](e.t, out).Provision
}

// defaultRoles is what a current agent reports for an allowlist without
// --labels: ci for every entry.
func defaultRoles(allow []string) map[string][]string {
	out := map[string][]string{}
	for _, a := range allow {
		out[a] = []string{"ci"}
	}
	return out
}

func (e *testEnv) repoRunners() api.RepoRunners {
	e.t.Helper()
	return decode[api.RepoRunners](e.t, e.mustStatus(http.StatusOK, "GET", "/api/ui/repos/acme/web/runners", nil))
}

func machineLine(t *testing.T, rr api.RepoRunners, id string) api.ProvisionMachine {
	t.Helper()
	for _, m := range rr.Machines {
		if m.ID == id {
			return m
		}
	}
	t.Fatalf("machine %s not listed", id)
	return api.ProvisionMachine{}
}

// assertNoToken checks that no registration or pasted token reached the
// database file (orders, audit rows, settings, anything).
func (e *testEnv) assertNoToken(tokens ...string) {
	e.t.Helper()
	if _, err := e.st.DB.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		e.t.Fatal(err)
	}
	matches, _ := filepath.Glob(filepath.Join(e.srv.Cfg.DataDir, dbFileName+"*"))
	for _, p := range matches {
		raw, err := os.ReadFile(p)
		if err != nil {
			e.t.Fatal(err)
		}
		for _, tok := range tokens {
			if strings.Contains(string(raw), tok) {
				e.t.Fatalf("%s holds a token", filepath.Base(p))
			}
		}
	}
}

func TestProvisionEligibility(t *testing.T) {
	e := newTestEnv(t)
	e.watch("acme/web")
	er := e.mustEnroll()
	e.login()

	// No capability: provisioning is off, with the repo-first fix.
	e.provBeat(er.AgentToken, nil)
	m := machineLine(t, e.repoRunners(), er.MachineID)
	if m.Eligible || m.Reason != reasonProvOff || m.Fix != "sudo agentsmith agent provision allow acme/web --labels <size>" {
		t.Fatalf("no capability: %+v", m)
	}
	// Another repo allowed only.
	e.provBeat(er.AgentToken, []string{"acme/api"})
	if m := machineLine(t, e.repoRunners(), er.MachineID); m.Reason != reasonNotAllowed {
		t.Fatalf("other repo allowed: %+v", m)
	}
	// An entry that isn't lower case is dropped at ingest (real agents
	// lower-case their file): still not allowed.
	e.provBeat(er.AgentToken, []string{"ACME"})
	if m := machineLine(t, e.repoRunners(), er.MachineID); m.Reason != reasonNotAllowed {
		t.Fatalf("upper-case entry kept: %+v", m)
	}
	// The owner allowed: eligible and ticked by default.
	e.provBeat(er.AgentToken, []string{"acme"})
	if m := machineLine(t, e.repoRunners(), er.MachineID); !m.Eligible || !m.Default || m.Reason != "" {
		t.Fatalf("owner allowed: %+v", m)
	}
	// Draining wins over an allowed repo.
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/machines/"+er.MachineID+"/drain", api.DrainRequest{Until: api.UntilUndrain})
	e.provBeat(er.AgentToken, []string{"acme/web"})
	if m := machineLine(t, e.repoRunners(), er.MachineID); m.Reason != reasonDraining {
		t.Fatalf("draining: %+v", m)
	}
	e.mustStatus(http.StatusOK, "DELETE", "/api/ui/machines/"+er.MachineID+"/drain", nil)
	// Offline after two minutes of silence.
	e.advance(3 * time.Minute)
	if m := machineLine(t, e.repoRunners(), er.MachineID); m.Reason != reasonOffline || m.OfflineSince == nil {
		t.Fatalf("offline: %+v", m)
	}
}

func TestProvisionTrustWarnings(t *testing.T) {
	e := newTestEnv(t)
	e.watch("acme/web")
	er := e.mustEnroll()
	e.login()
	beat := func(scope string) {
		hb := api.Heartbeat{SentAt: e.now(), Host: testHost("build-1"), RunnersOK: true,
			Runners:   []api.RunnerState{{RootHash: "aaaaaaaaaaaa", Name: "old-1", Scope: scope, Managed: true}},
			Provision: &api.ProvisionCapability{Allow: []string{"acme/web"}, Reports: []api.ProvisionReport{}, Roles: defaultRoles([]string{"acme/web"})}}
		if code, out := e.heartbeat(er.AgentToken, hb); code != http.StatusOK {
			t.Fatalf("heartbeat: %d %s", code, out)
		}
	}
	beat("acme/api")
	m := machineLine(t, e.repoRunners(), er.MachineID)
	if m.TrustWarning != trustSameOwner || !m.Default || len(m.OtherRepos) != 1 || m.OtherRepos[0] != "acme/api" {
		t.Fatalf("same owner: %+v", m)
	}
	e.advance(time.Second)
	beat("other-org/site")
	m = machineLine(t, e.repoRunners(), er.MachineID)
	if m.TrustWarning != trustOtherOwner || m.Default || !m.Eligible {
		t.Fatalf("other owner: %+v", m)
	}

	// Choosing it needs the acknowledgement; nothing is minted without it.
	f := &fakeGitHubRepo{visibility: "private"}
	e.fakeProvisionGitHub(f)
	body := api.ProvisionRequest{Token: testPasted, Machines: []api.ProvisionChoice{{MachineID: er.MachineID, Count: 1}}}
	resp, out := e.do("POST", "/api/ui/repos/acme/web/provision", body)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(out), "trust_ack") || f.mints.Load() != 0 {
		t.Fatalf("no ack: %d %s mints=%d", resp.StatusCode, out, f.mints.Load())
	}
	body.Machines[0].AckTrust = true
	e.mustStatus(http.StatusAccepted, "POST", "/api/ui/repos/acme/web/provision", body)
	rows, err := e.st.ProvisionAudit(context.Background())
	if err != nil || len(rows) != 1 || !strings.Contains(rows[0].Detail, `"ack_trust":true`) {
		t.Fatalf("audit: %v %+v", err, rows)
	}
}

// The whole loop: submit with a pasted token, one mint per machine, the
// token only in that machine's heartbeat reply until its first report,
// then id only until a final report, and never in the database.
func TestProvisionFlow(t *testing.T) {
	e := newTestEnv(t)
	e.watch("acme/web")
	a := e.mustEnroll()
	b := e.mustEnroll()
	c := e.mustEnroll()
	e.login()
	e.provBeat(a.AgentToken, []string{"acme/web"})
	e.provBeat(b.AgentToken, []string{"acme"})
	e.provBeat(c.AgentToken, []string{"acme"})
	// GitHub already lists linux-x64-1 (anyone's): the server skips it.
	f := &fakeGitHubRepo{visibility: "private", runners: []string{"linux-x64-1", "build-9-3f2a"}}
	e.fakeProvisionGitHub(f)

	resp, out := e.do("POST", "/api/ui/repos/acme/web/provision", api.ProvisionRequest{Token: testPasted, Machines: []api.ProvisionChoice{
		{MachineID: a.MachineID, Count: 2}, {MachineID: b.MachineID, Count: 1}, {MachineID: c.MachineID, Count: 1},
	}})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("submit: %d %s", resp.StatusCode, out)
	}
	if strings.Contains(string(out), testPasted) || strings.Contains(string(out), testRegTok) {
		t.Fatal("a token was echoed")
	}
	st := decode[api.ProvisionRequestState](t, out)
	if f.mints.Load() != 3 || len(st.Machines) != 3 || !st.Open || len(st.RunsOn) != 1 || st.RunsOn[0] != "[self-hosted, Linux, X64, ci]" || !reflect.DeepEqual(st.Labels, []string{"ci"}) {
		t.Fatalf("state: mints=%d %+v", f.mints.Load(), st)
	}
	for _, m := range st.Machines {
		if m.State != api.ProvisionWaiting || m.ExpiresAt.After(e.now().Add(provOrderTTL)) {
			t.Fatalf("machine line: %+v", m)
		}
	}
	// A second request for the same repo while this one is open: 409.
	e.mustStatus(http.StatusConflict, "POST", "/api/ui/repos/acme/web/provision",
		api.ProvisionRequest{Token: testPasted, Machines: []api.ProvisionChoice{{MachineID: a.MachineID, Count: 1}}})
	// The machines are now "in progress".
	if m := machineLine(t, e.repoRunners(), a.MachineID); m.Reason != reasonInProgress {
		t.Fatalf("in progress: %+v", m)
	}

	// Machine a gets its own order with a token, every beat, until it reports.
	var orders []api.ProvisionOrder
	for range 2 {
		orders = e.provBeat(a.AgentToken, []string{"acme/web"})
		if len(orders) != 1 || orders[0].Count != 2 || orders[0].Repo != "acme/web" || orders[0].Kind != api.ProvisionAdd ||
			!strings.HasPrefix(orders[0].RegistrationToken, testRegTok) || !reflect.DeepEqual(orders[0].Labels, []string{"ci"}) ||
			!reflect.DeepEqual(orders[0].RunnerIndexes, []int{2, 3}) {
			t.Fatalf("orders for a: %+v", orders)
		}
	}
	id := orders[0].ID
	// A report from machine b for a's order is ignored; b gets only its own.
	bOrders := e.provBeat(b.AgentToken, []string{"acme"}, api.ProvisionReport{ID: id, State: api.ProvisionFailed, Error: "nope"})
	if len(bOrders) != 1 || bOrders[0].ID == id || bOrders[0].RegistrationToken == orders[0].RegistrationToken ||
		!reflect.DeepEqual(bOrders[0].RunnerIndexes, []int{4}) {
		t.Fatalf("orders for b: %+v", bOrders)
	}
	// The first report ends delivery: id only from then on.
	orders = e.provBeat(a.AgentToken, []string{"acme/web"}, api.ProvisionReport{ID: id, State: api.ProvisionCreating})
	if len(orders) != 1 || orders[0].ID != id || orders[0].RegistrationToken != "" {
		t.Fatalf("after first report: %+v", orders)
	}
	// A final report: the order leaves the reply, so the agent acknowledges.
	orders = e.provBeat(a.AgentToken, []string{"acme/web"}, api.ProvisionReport{ID: id, State: api.ProvisionRegistered,
		RunnerNames: []string{"build-1-3f2a", "build-1-9c01"}, RunnerIDs: []int64{11, 12}})
	if len(orders) != 0 {
		t.Fatalf("after final report: %+v", orders)
	}
	got := decode[api.ProvisionRequestState](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/provision-requests/"+st.ID, nil))
	for _, m := range got.Machines {
		switch m.MachineID {
		case a.MachineID:
			if m.State != api.ProvisionRegistered || len(m.RunnerNames) != 2 {
				t.Fatalf("a: %+v", m)
			}
		case b.MachineID, c.MachineID:
			if m.State != api.ProvisionWaiting {
				t.Fatalf("b: %+v", m)
			}
		}
	}
	// The runners come online in a's snapshot: shown as online.
	hb := api.Heartbeat{SentAt: e.now().Add(time.Second), Host: testHost("build-1"), RunnersOK: true, Runners: []api.RunnerState{
		{RootHash: "aaaaaaaaaaaa", Name: "build-1-3f2a", Scope: "acme/web", Managed: true, Listener: true},
		{RootHash: "bbbbbbbbbbbb", Name: "build-1-9c01", Scope: "acme/web", Managed: true, Listener: true},
	}, Provision: &api.ProvisionCapability{Allow: []string{"acme/web"}, Reports: []api.ProvisionReport{}, Roles: defaultRoles([]string{"acme/web"})}}
	e.advance(time.Second)
	if code, out := e.heartbeat(a.AgentToken, hb); code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, out)
	}
	rr := e.repoRunners()
	var aLine api.ProvisionMachineState
	for _, m := range rr.Requests[0].Machines {
		if m.MachineID == a.MachineID {
			aLine = m
		}
	}
	if len(rr.Requests) != 1 || aLine.State != api.ProvisionOnline || len(rr.Runners) != 2 {
		t.Fatalf("repo runners: %+v", rr)
	}

	// Cancel: c's undelivered order ends and its token is dropped; b's was
	// delivered and runs on.
	e.mustStatus(http.StatusNoContent, "DELETE", "/api/ui/provision-requests/"+st.ID, nil)
	if orders := e.provBeat(c.AgentToken, []string{"acme"}); len(orders) != 0 {
		t.Fatalf("cancelled order delivered: %+v", orders)
	}
	if orders := e.provBeat(b.AgentToken, []string{"acme"}, api.ProvisionReport{ID: bOrders[0].ID, State: api.ProvisionAccepted}); len(orders) != 1 || orders[0].RegistrationToken != "" {
		t.Fatalf("delivered order after cancel: %+v", orders)
	}
	if len(e.srv.prov.tokens) != 0 {
		t.Fatalf("tokens left in memory: %d", len(e.srv.prov.tokens))
	}
	audit, err := e.st.ProvisionAudit(context.Background())
	if err != nil || len(audit) != 5 { // 3 requests + a registered + c cancelled
		t.Fatalf("audit rows: %v %d", err, len(audit))
	}
	e.assertNoToken(testPasted, testRegTok)
}

func TestProvisionRefusesRiskyRepos(t *testing.T) {
	for _, tc := range []struct {
		name string
		f    *fakeGitHubRepo
		code string
	}{
		{"public", &fakeGitHubRepo{visibility: "public"}, "public_repo"},
		{"fork PR workflows", &fakeGitHubRepo{visibility: "private", forkPR: true}, "fork_pr_workflows"},
		{"fork PR workflows not said", &fakeGitHubRepo{visibility: "private", forkSilent: true}, "github_fork_policy"},
		{"mint forbidden", &fakeGitHubRepo{visibility: "internal", mintStatus: http.StatusForbidden}, "github_mint_forbidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			e.watch("acme/web")
			er := e.mustEnroll()
			e.login()
			e.provBeat(er.AgentToken, []string{"acme/web"})
			e.fakeProvisionGitHub(tc.f)
			resp, out := e.do("POST", "/api/ui/repos/acme/web/provision",
				api.ProvisionRequest{Token: testPasted, Machines: []api.ProvisionChoice{{MachineID: er.MachineID, Count: 1}}})
			if resp.StatusCode/100 != 4 || !strings.Contains(string(out), tc.code) {
				t.Fatalf("%d %s", resp.StatusCode, out)
			}
			if tc.f.mintStatus == 0 && tc.f.mints.Load() != 0 {
				t.Fatal("minted for a refused repo")
			}
			if orders := e.provBeat(er.AgentToken, []string{"acme/web"}); len(orders) != 0 {
				t.Fatalf("orders after a refusal: %+v", orders)
			}
		})
	}
}

// The poll token is never used to mint, and a wrong admin password stores
// nothing.
func TestProvisionCredential(t *testing.T) {
	e := newTestEnv(t)
	e.watch("acme/web")
	er := e.mustEnroll()
	e.login()
	e.provBeat(er.AgentToken, []string{"acme/web"})
	f := &fakeGitHubRepo{visibility: "private"}
	e.fakeProvisionGitHub(f)
	if err := e.st.PutSecret(context.Background(), store.SecretGitHubToken, testPasted); err != nil {
		t.Fatal(err)
	}
	choice := []api.ProvisionChoice{{MachineID: er.MachineID, Count: 1}}
	resp, out := e.do("POST", "/api/ui/repos/acme/web/provision", api.ProvisionRequest{Machines: choice})
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(out), "token_required") || len(f.auth) != 0 {
		t.Fatalf("poll token used: %d %s calls=%d", resp.StatusCode, out, len(f.auth))
	}
	e.mustStatus(http.StatusUnauthorized, "POST", "/api/ui/repos/acme/web/provision",
		api.ProvisionRequest{Machines: choice, Token: testPasted, Remember: true, Password: "wrong"})
	if _, found, _ := e.st.GetSecret(context.Background(), store.SecretGitHubProvisionToken); found {
		t.Fatal("remembered without the password")
	}
	e.mustStatus(http.StatusAccepted, "POST", "/api/ui/repos/acme/web/provision",
		api.ProvisionRequest{Machines: choice, Token: testPasted, Remember: true, Password: testPassword})
	if v, found, _ := e.st.GetSecret(context.Background(), store.SecretGitHubProvisionToken); !found || v != testPasted {
		t.Fatal("not remembered")
	}
	if rr := e.repoRunners(); rr.Credential != "provision" {
		t.Fatalf("credential: %q", rr.Credential)
	}
}

func TestProvisionNotWatched(t *testing.T) {
	e := newTestEnv(t)
	er := e.mustEnroll()
	e.login()
	e.provBeat(er.AgentToken, []string{"acme/web"})
	f := &fakeGitHubRepo{visibility: "private"}
	e.fakeProvisionGitHub(f)
	resp, out := e.do("POST", "/api/ui/repos/acme/web/provision",
		api.ProvisionRequest{Token: testPasted, Machines: []api.ProvisionChoice{{MachineID: er.MachineID, Count: 1}}})
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(out), "not_watched") || len(f.auth) != 0 {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
}

// Delivery is held while a check fails, refused on drain, and expired after
// its TTL or a restart.
func TestProvisionDeliveryChecks(t *testing.T) {
	setup := func(t *testing.T) (*testEnv, api.EnrollResponse, string) {
		e := newTestEnv(t)
		e.freeze()
		e.watch("acme/web")
		er := e.mustEnroll()
		e.login()
		e.provBeat(er.AgentToken, []string{"acme/web"})
		e.fakeProvisionGitHub(&fakeGitHubRepo{visibility: "private"})
		st := decode[api.ProvisionRequestState](t, e.mustStatus(http.StatusAccepted, "POST", "/api/ui/repos/acme/web/provision",
			api.ProvisionRequest{Token: testPasted, Machines: []api.ProvisionChoice{{MachineID: er.MachineID, Count: 1}}}))
		return e, er, st.ID
	}
	state := func(e *testEnv, id string) string {
		st := decode[api.ProvisionRequestState](e.t, e.mustStatus(http.StatusOK, "GET", "/api/ui/provision-requests/"+id, nil))
		return st.Machines[0].State
	}

	t.Run("allowlist removed holds it", func(t *testing.T) {
		e, er, id := setup(t)
		if o := e.provBeat(er.AgentToken, []string{"other-org"}); len(o) != 0 {
			t.Fatalf("delivered to a machine that no longer allows the repo: %+v", o)
		}
		if o := e.provBeat(er.AgentToken, nil); len(o) != 0 {
			t.Fatalf("delivered without a capability: %+v", o)
		}
		if state(e, id) != api.ProvisionWaiting {
			t.Fatal("not held")
		}
	})
	t.Run("plain HTTP never sends", func(t *testing.T) {
		e, er, _ := setup(t)
		e.srv.Cfg.PublicURL = "http://dashboard.example.com"
		if o := e.provBeat(er.AgentToken, []string{"acme/web"}); len(o) != 0 {
			t.Fatalf("delivered over plain HTTP: %+v", o)
		}
	})
	t.Run("MCP drain refuses it", func(t *testing.T) {
		e, er, id := setup(t)
		e.provBeat(e.mustEnroll().AgentToken, nil)
		row, tok := e.operateToken("drain_machine")
		e.mcpCall(tok, "drain_machine", map[string]any{"machine": er.MachineID})
		if state(e, id) != api.ProvisionRefused || len(e.srv.prov.tokens) != 0 {
			t.Fatal("waiting order or token survived drain")
		}
		a, err := e.st.LatestAudit(t.Context(), er.MachineID)
		if err != nil || a == nil || a.Action != store.ActionProvisionOutcome || a.Actor != "mcp:"+row.ID ||
			!strings.Contains(a.Detail, `"token_id":"`+row.ID+`"`) || strings.Contains(a.Detail, `"ip"`) {
			t.Fatal("missing or misattributed provision outcome")
		}
	})
	t.Run("drain refuses it", func(t *testing.T) {
		e, er, id := setup(t)
		e.mustStatus(http.StatusOK, "PUT", "/api/ui/machines/"+er.MachineID+"/drain", api.DrainRequest{Until: api.UntilUndrain})
		if o := e.provBeat(er.AgentToken, []string{"acme/web"}); len(o) != 0 {
			t.Fatalf("delivered while draining: %+v", o)
		}
		if s := state(e, id); s != api.ProvisionRefused {
			t.Fatalf("state %s", s)
		}
		if len(e.srv.prov.tokens) != 0 {
			t.Fatal("token kept after drain")
		}
	})
	t.Run("expires", func(t *testing.T) {
		e, er, id := setup(t)
		e.advance(provOrderTTL)
		if o := e.provBeat(er.AgentToken, []string{"acme/web"}); len(o) != 0 {
			t.Fatalf("delivered after expiry: %+v", o)
		}
		if s := state(e, id); s != api.ProvisionExpired {
			t.Fatalf("state %s", s)
		}
	})
	t.Run("restart expires undelivered", func(t *testing.T) {
		e, er, id := setup(t)
		ids, err := e.st.ExpireProvisionOrders(context.Background(), e.now(), true)
		if err != nil || len(ids) != 1 {
			t.Fatalf("%v %v", err, ids)
		}
		if s := state(e, id); s != api.ProvisionExpired {
			t.Fatalf("state %s", s)
		}
		_ = er
	})
}

func TestProvisionHeartbeatBounds(t *testing.T) {
	e := newTestEnv(t)
	er := e.mustEnroll()
	hb := api.Heartbeat{SentAt: e.now(), Host: testHost("build-1"), RunnersOK: true,
		Provision: &api.ProvisionCapability{Allow: []string{"acme"}, Reports: []api.ProvisionReport{{ID: "../etc", State: "registered"}}}}
	if code, _ := e.heartbeat(er.AgentToken, hb); code != http.StatusBadRequest {
		t.Fatalf("bad report id: %d", code)
	}
	hb.Provision.Reports = nil
	hb.Provision.Allow = make([]string, maxProvisionAllow+1)
	if code, _ := e.heartbeat(er.AgentToken, hb); code != http.StatusBadRequest {
		t.Fatalf("long allowlist: %d", code)
	}
}

func TestProvisionRateLimit(t *testing.T) {
	p := &provState{tokens: map[string]string{}, byRepo: map[string][]time.Time{}}
	now := time.Unix(1_800_000_000, 0)
	for i := range provRepoPerHour {
		if w := p.admit("acme/web", now.Add(time.Duration(i)*time.Second)); w != 0 {
			t.Fatalf("request %d limited", i)
		}
	}
	if w := p.admit("acme/web", now.Add(time.Minute)); w <= 0 || w > time.Hour {
		t.Fatalf("11th request: wait %v", w)
	}
	if w := p.admit("acme/web", now.Add(time.Hour+time.Second)); w != 0 {
		t.Fatalf("after an hour: wait %v", w)
	}
	for i := range provDashboardPerHour {
		if w := p.admit("acme/r"+string(rune('a'+i%26))+string(rune('a'+i/26)), now.Add(3*time.Hour)); w != 0 {
			t.Fatalf("dashboard request %d limited", i)
		}
	}
	if w := p.admit("acme/other", now.Add(3*time.Hour)); w <= 0 {
		t.Fatal("dashboard limit not applied")
	}
}

// The capability line: GitHub's default labels per OS/arch pool, the
// request's extra role label last, never the legacy agentsmith label.
func TestRunsOn(t *testing.T) {
	same := []api.ProvisionMachineState{{OS: "linux", Arch: "arm64"}, {OS: "linux", Arch: "arm64"}}
	if got := runsOn(same, []string{"ci"}); len(got) != 1 || got[0] != "[self-hosted, Linux, ARM64, ci]" {
		t.Fatalf("same pool: %v", got)
	}
	mixed := []api.ProvisionMachineState{{OS: "darwin", Arch: "arm64"}, {OS: "linux", Arch: "amd64"}}
	raw, _ := json.Marshal(runsOn(mixed, []string{"ci"}))
	if string(raw) != `["[self-hosted, Linux, X64, ci]","[self-hosted, macOS, ARM64, ci]"]` {
		t.Fatalf("mixed pools: %s", raw)
	}
	if got := runsOn(same, []string{"overflow-ci"}); got[0] != "[self-hosted, Linux, ARM64, overflow-ci]" {
		t.Fatalf("role: %v", got)
	}
	// Never bare defaults: no labels gets ci; a request from before role
	// labels keeps the agentsmith label its runners carry.
	if got := runsOn(same, nil); got[0] != "[self-hosted, Linux, ARM64, ci]" {
		t.Fatalf("no labels: %v", got)
	}
	if got := runsOn(same, []string{"agentsmith"}); got[0] != "[self-hosted, Linux, ARM64, agentsmith]" {
		t.Fatalf("legacy request: %v", got)
	}
}

// The one optional extra role label (SPEC.md §3.5): every refusal, then an
// accepted one reaching the order and the capability line.
func TestProvisionExtraLabel(t *testing.T) {
	e := newTestEnv(t)
	e.watch("acme/web", "acme/billing")
	a := e.mustEnroll()
	e.login()
	e.provBeat(a.AgentToken, []string{"acme/web"})
	f := &fakeGitHubRepo{visibility: "private"}
	e.fakeProvisionGitHub(f)
	// A reserved (release) runner's labels may never be reused.
	rel := github.Runner{ID: 7, Name: "mini-rel", Status: "online"}
	for _, l := range []string{"self-hosted", "release-mac", "mac-mini"} {
		rel.Labels = append(rel.Labels, struct {
			Name string `json:"name"`
		}{l})
	}
	if err := e.st.SaveGitHubRunners(context.Background(), "acme/billing", []github.Runner{rel}, e.now()); err != nil {
		t.Fatal(err)
	}
	req := func(label string) api.ProvisionRequest {
		return api.ProvisionRequest{Token: testPasted, Label: label, Machines: []api.ProvisionChoice{{MachineID: a.MachineID, Count: 1}}}
	}
	for label, want := range map[string]string{
		"Overflow-CI": "lower-case", "ci.fast": "lower-case", "x": "lower-case", "two words": "lower-case",
		"release-ci": "release", "codesign": "sign", "deploy-box": "deploy", "publish": "publish",
		"self-hosted": "default", "linux": "default", "x64": "default", "arm64": "default",
		"build-1": "machine's name", // display name and hostname of the enrolled machine
		"web":     "repository's name", "billing": "repository's name", "acme": "repository's name",
		"mac-mini": "reserved runner", "as-gpu": "set by AgentSmith itself",
		"prod-ci": "word", "ios-release": "word", "notarize": "word", "ship-it": "word",
	} {
		resp, out := e.do("POST", "/api/ui/repos/acme/web/provision", req(label))
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(out), want) {
			t.Errorf("%q: %d %s", label, resp.StatusCode, out)
		}
	}
	if f.mints.Load() != 0 {
		t.Fatal("a refused label still minted")
	}
	// The machine accepts only ci until its allowlist names overflow-ci:
	// 409 with instructions to preserve its current roles, nothing minted.
	resp, out := e.do("POST", "/api/ui/repos/acme/web/provision", req("overflow-ci"))
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(out), "role_not_allowed") ||
		!strings.Contains(string(out), "keep all existing roles") || strings.Contains(string(out), "sudo") || f.mints.Load() != 0 {
		t.Fatalf("role not allowed: %d %s", resp.StatusCode, out)
	}
	hb := api.Heartbeat{SentAt: e.now(), Host: testHost("build-1"), RunnersOK: true, Provision: &api.ProvisionCapability{
		Allow: []string{"acme/web"}, Reports: []api.ProvisionReport{}, Roles: map[string][]string{"acme/web": {"ci", "overflow-ci"}}}}
	if code, out := e.heartbeat(a.AgentToken, hb); code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, out)
	}
	st := decode[api.ProvisionRequestState](t, e.mustStatus(http.StatusAccepted, "POST", "/api/ui/repos/acme/web/provision", req("overflow-ci")))
	if !reflect.DeepEqual(st.Labels, []string{"overflow-ci"}) || !reflect.DeepEqual(st.RunsOn, []string{"[self-hosted, Linux, X64, overflow-ci]"}) {
		t.Fatalf("state: %+v", st)
	}
	orders := e.heartbeatOrders(a.AgentToken, hb)
	if len(orders) != 1 || !reflect.DeepEqual(orders[0].Labels, []string{"overflow-ci"}) || !reflect.DeepEqual(orders[0].RunnerIndexes, []int{1}) {
		t.Fatalf("order: %+v", orders)
	}
}

func (e *testEnv) heartbeatOrders(token string, hb api.Heartbeat) []api.ProvisionOrder {
	e.t.Helper()
	code, out := e.heartbeat(token, hb)
	if code != http.StatusOK {
		e.t.Fatalf("heartbeat: %d %s", code, out)
	}
	return decode[api.HeartbeatResponse](e.t, out).Provision
}

// No role given: ci. An agent from before role labels (its capability
// carries no roles) would refuse a role order, so it is shown as too old.
func TestProvisionDefaultRoleAndOldAgent(t *testing.T) {
	e := newTestEnv(t)
	e.watch("acme/web")
	a := e.mustEnroll()
	old := e.mustEnroll()
	e.login()
	e.provBeat(a.AgentToken, []string{"acme/web"})
	hb := api.Heartbeat{SentAt: e.now(), Host: testHost("build-1"), RunnersOK: true,
		Provision: &api.ProvisionCapability{Allow: []string{"acme/web"}, Reports: []api.ProvisionReport{}}}
	if code, out := e.heartbeat(old.AgentToken, hb); code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, out)
	}
	if m := machineLine(t, e.repoRunners(), old.MachineID); m.Eligible || m.Reason != reasonTooOld {
		t.Fatalf("old agent: %+v", m)
	}
	f := &fakeGitHubRepo{visibility: "private"}
	e.fakeProvisionGitHub(f)
	st := decode[api.ProvisionRequestState](t, e.mustStatus(http.StatusAccepted, "POST", "/api/ui/repos/acme/web/provision",
		api.ProvisionRequest{Token: testPasted, Machines: []api.ProvisionChoice{{MachineID: a.MachineID, Count: 1}}}))
	if !reflect.DeepEqual(st.Labels, []string{"ci"}) || st.RunsOn[0] != "[self-hosted, Linux, X64, ci]" {
		t.Fatalf("%+v", st)
	}
}

// Join tokens get the server's role checks too: never a machine's or a
// repo's name or a reserved runner's label; ci when none is given.
func TestJoinTokenRoleChecks(t *testing.T) {
	e := newTestEnv(t)
	e.watch("acme/web")
	e.mustEnroll() // build-1
	e.login()
	for _, label := range []string{"build-1", "web", "acme", "prod-ci", "ios-release"} {
		req := api.JoinTokenRequest{TTLMinutes: 60, Uses: 1, Runner: &api.RunnerSpec{Repo: "acme/web", Labels: []string{label}}}
		if resp, out := e.do("POST", "/api/ui/join-tokens", req); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: %d %s", label, resp.StatusCode, out)
		}
	}
	e.mustStatus(http.StatusOK, "POST", "/api/ui/join-tokens", api.JoinTokenRequest{TTLMinutes: 60, Uses: 1,
		Runner: &api.RunnerSpec{Repo: "acme/web", Labels: []string{"design-ci"}}})
}

// "Observed" placement matches a runner name only within the job's repo
// (#194's rule): capability names such as linux-x64-1 repeat across repos.
func TestPlacementScopeFits(t *testing.T) {
	for _, tc := range []struct {
		scope, repo string
		want        bool
	}{
		{"acme/web", "acme/web", true}, {"ACME/Web", "acme/web", true}, {"acme/api", "acme/web", false},
		{"", "acme/web", true}, {"acme", "acme/web", true}, {"acme-web", "acme/web", true}, {"a/b/c", "acme/web", true},
	} {
		if got := scopeFits(tc.scope, tc.repo); got != tc.want {
			t.Errorf("scopeFits(%q, %q) = %v", tc.scope, tc.repo, got)
		}
	}
}

// Before submit, the repo's jobs whose labels are all among the new
// runners' full label set ([self-hosted, OS, arch, role]) are listed: a role
// label doesn't keep a job asking for a subset away. A release-lane job
// among them needs an explicit acknowledgement on submit.
func TestProvisionJobMatches(t *testing.T) {
	e := newTestEnv(t)
	e.watch("acme/web")
	a := e.mustEnroll() // linux/amd64
	e.login()
	e.provBeat(a.AgentToken, []string{"acme/web"})
	now := e.now()
	for i, j := range []struct{ wf, name, labels string }{
		{"CI", "test", `["self-hosted","linux"]`},                   // a subset: matches
		{"CI", "role", `["self-hosted","Linux","x64","ci"]`},        // exactly: matches
		{"CI", "overflow", `["self-hosted","linux","overflow-ci"]`}, // another role: no
		{"CI", "gpu", `["self-hosted","gpu"]`},                      // no
		{"Lint", "lint", `["ubuntu-latest"]`},                       // hosted: no
		{"Release", "build-linux", `["self-hosted","linux","x64"]`}, // matches, release lane
		{"Docs", "mac", `["self-hosted","macOS"]`},                  // other platform: no
	} {
		if _, err := e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, conclusion, created_at, labels_json)
			VALUES (?, 1, 'acme/web', ?, ?, 'completed', 'success', ?, ?)`, 300+i, j.wf, j.name, now.Add(-time.Hour).Unix(), j.labels); err != nil {
			t.Fatal(err)
		}
	}
	jm := decode[api.JobMatches](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/repos/acme/web/job-matches?label=ci&platform=linux/amd64", nil))
	var got []string
	for _, m := range jm.Items {
		got = append(got, m.Workflow+"/"+m.Job+":"+m.ReleaseWord)
	}
	if !jm.ReleaseLane || jm.WindowDays != 30 || strings.Join(got, ",") != "Release/build-linux:release,CI/role:,CI/test:" {
		t.Fatalf("matches %v %+v", got, jm)
	}
	// With another role the role job no longer matches; the subsets still do.
	jm = decode[api.JobMatches](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/repos/acme/web/job-matches?label=overflow-ci&platform=linux/amd64", nil))
	if len(jm.Items) != 3 || jm.Items[1].Job != "overflow" {
		t.Fatalf("overflow-ci: %+v", jm.Items)
	}
	e.mustStatus(http.StatusBadRequest, "GET", "/api/ui/repos/acme/web/job-matches?platform=windows/amd64", nil)
	e.mustStatus(http.StatusBadRequest, "GET", "/api/ui/repos/acme/web/job-matches?label=release-x&platform=linux/amd64", nil)

	f := &fakeGitHubRepo{visibility: "private"}
	e.fakeProvisionGitHub(f)
	req := api.ProvisionRequest{Token: testPasted, Machines: []api.ProvisionChoice{{MachineID: a.MachineID, Count: 1}}}
	resp, out := e.do("POST", "/api/ui/repos/acme/web/provision", req)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(out), "release_jobs") || !strings.Contains(string(out), "Release / build-linux") || f.mints.Load() != 0 {
		t.Fatalf("no ack: %d %s", resp.StatusCode, out)
	}
	req.AckReleaseJobs = true
	e.mustStatus(http.StatusAccepted, "POST", "/api/ui/repos/acme/web/provision", req)
}

func TestReleaseLaneNames(t *testing.T) {
	for name, want := range map[string]string{
		"Release / build-linux": "release", "deploy_prod": "deploy", "Publish to npm": "publish", "Code signing": "signing", "Signal relay": "", "Product docs": "",
		"notarize-mac": "notar", "upload-assets": "upload", "Promote": "promote", "Ship it": "ship",
		"CI / test": "", "Design review": "", "build-linux": "",
	} {
		if got := runnername.ReleaseLane(name); got != want {
			t.Errorf("ReleaseLane(%q) = %q, want %q", name, got, want)
		}
	}
}
