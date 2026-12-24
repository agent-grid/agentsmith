package server

import (
	"encoding/json"
	"fmt"
	"github.com/agent-grid/agentsmith/internal/store"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// newBuiltInEnv is newGHEnv with nothing in server.json: the built-in app.
func newBuiltInEnv(t *testing.T) (*testEnv, *fakeGitHub) {
	e, f, _ := newGHEnv(t)
	e.srv.Cfg.GitHubAppClientID, e.srv.Cfg.GitHubAppSlug = "", ""
	e.srv.gh.builtIn = githubApp{ClientID: testClientID, Slug: "agent-smith-ci", Owner: "agent-grid"}
	return e, f
}

// The binary ships the shared app: a fresh install can connect at once.
func TestBuiltInAppIsTheDefault(t *testing.T) {
	if DefaultGitHubAppClientID == "" || !pastedClientIDRE.MatchString(DefaultGitHubAppClientID) || !appSlugRE.MatchString(DefaultGitHubAppSlug) {
		t.Fatalf("built-in app %q / %q", DefaultGitHubAppClientID, DefaultGitHubAppSlug)
	}
	e := newTestEnv(t)
	e.login()
	c := decode[api.GitHubConnection](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/github/connection", nil))
	if c.State != api.GitHubAppDisconnected || c.ClientID != DefaultGitHubAppClientID || c.ClientIDSource != api.AppSourceBuiltIn {
		t.Fatalf("fresh install: %+v", c)
	}
}

// An override always wins: server.json, then a Client ID set up in Settings.
func TestOverrideWinsOverBuiltIn(t *testing.T) {
	e, f := newBuiltInEnv(t)
	e.srv.Cfg.GitHubAppClientID, e.srv.Cfg.GitHubAppSlug = "Iv1.serverjson00", "own-app"
	if a := e.srv.configuredApp(); a.ClientID != "Iv1.serverjson00" || a.Source != api.AppSourceServerJSON {
		t.Fatalf("server.json: %+v", a)
	}
	e.srv.Cfg.GitHubAppClientID, e.srv.Cfg.GitHubAppSlug = "", ""
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/github/app", api.GitHubAppSetup{ClientID: testUIClientID})
	f.answers("pending", "ok")
	e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device", struct{}{})
	st := e.waitState(api.DeviceAwaiting)
	if !st.ConfirmRequired {
		t.Fatal("a pasted Client ID must be confirmed by a person (B2)")
	}
	c := decode[api.GitHubConnection](t, e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device/confirm", api.GitHubDeviceConfirm{FlowID: st.FlowID}))
	if c.ClientID != testUIClientID || c.ClientIDSource != api.AppSourceDashboard {
		t.Fatalf("pasted app did not win: %+v", c)
	}
}

// The built-in app has nothing to choose: no confirm click is required.
func TestBuiltInFlowNeedsNoConfirmClick(t *testing.T) {
	e, f := newBuiltInEnv(t)
	f.answers("pending", "ok")
	e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device", struct{}{})
	if st := e.waitState(api.DeviceAwaiting); st.ConfirmRequired || st.FlowID == "" {
		t.Fatalf("built-in flow: %+v", st)
	}
}

// The built-in connection learns its slug from /user/installations and
// follows a rename; the compiled-in slug is only the fallback.
func TestBuiltInSlugFromInstallations(t *testing.T) {
	e, f := newBuiltInEnv(t)
	e.connect(f)
	if c := e.ghConn(); c.AppSlug != "agent-smith-ci" {
		t.Fatalf("fallback slug %q", c.AppSlug)
	}
	inner := testutil.Handler(f.ts)
	testutil.SetHandler(f.ts, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user/installations" {
			fmt.Fprint(w, `{"total_count":1,"installations":[{"id":1,"app_slug":"agent-smith-renamed","account":{"login":"acme","type":"Organization"}}]}`)
			return
		}
		inner.ServeHTTP(w, r)
	}))
	list := decode[api.GitHubRepoList](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/github/repos", nil))
	if list.InstallURL != "https://github.com/apps/agent-smith-renamed/installations/new" {
		t.Fatalf("install url %q", list.InstallURL)
	}
	if c := e.ghConn(); c.AppSlug != "agent-smith-renamed" {
		t.Fatalf("learnt slug %q", c.AppSlug)
	}
}

// The first Connect click works even when GitHub's first answer to the
// device-code request is transient: the server asks once more.
func TestDeviceStartRetriesOnce(t *testing.T) {
	old := deviceRetryDelay
	deviceRetryDelay = time.Millisecond
	t.Cleanup(func() { deviceRetryDelay = old })
	for _, first := range []string{"html", "404", "unknown"} {
		t.Run(first, func(t *testing.T) {
			e, f := newBuiltInEnv(t)
			f.mu.Lock()
			f.deviceFail = []string{first}
			f.mu.Unlock()
			start := decode[api.GitHubDeviceStart](t, e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device", struct{}{}))
			if start.UserCode != "WDJB-MJHT" {
				t.Fatalf("start after one %s answer: %+v", first, start)
			}
		})
	}
	// Two failures in a row are reported, with a fixed code that names them.
	e, f := newBuiltInEnv(t)
	f.mu.Lock()
	f.deviceFail = []string{"html", "html"}
	f.mu.Unlock()
	body := string(e.mustStatus(http.StatusBadGateway, "POST", "/api/ui/github/device", struct{}{}))
	if !strings.Contains(body, "non_json_response") || strings.Contains(body, "unicorn") {
		t.Fatalf("second failure: %s", body)
	}
}

// A reload mid-flow shows the same code again, to the session that started
// it only; the device code never leaves the server.
func TestPendingFlowShowsCodeAgain(t *testing.T) {
	e, f := newBuiltInEnv(t)
	f.answers("pending", "pending", "pending", "pending", "pending", "pending", "pending", "pending")
	e.srv.gh.device.unit = time.Second // stay pending while we look
	e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device", struct{}{})
	raw := string(e.mustStatus(http.StatusOK, "GET", "/api/ui/github/device", nil))
	st := decode[api.GitHubDeviceStatus](t, []byte(raw))
	if st.State != api.DevicePending || st.UserCode != "WDJB-MJHT" || st.IntervalS != 5 {
		t.Fatalf("pending status: %s", raw)
	}
	if strings.Contains(raw, sentinelDevice) {
		t.Fatal("the device code left the server")
	}
	// Another session sees only that someone is connecting.
	mine := e.client.Jar
	e.client.Jar = newJar()
	e.login()
	other := decode[api.GitHubDeviceStatus](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/github/device", nil))
	e.client.Jar = mine
	if other.State != api.DeviceOtherSession || other.UserCode != "" {
		t.Fatalf("other session: %+v", other)
	}
	// Once approved, the code is gone.
	e.srv.gh.mu.Lock()
	e.srv.gh.device.flow.end(api.DeviceCancelled, "")
	e.srv.gh.mu.Unlock()
	if st := decode[api.GitHubDeviceStatus](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/github/device", nil)); st.UserCode != "" {
		t.Fatalf("ended flow still shows its code: %+v", st)
	}
}

// A repo tick is one PATCH merged on the server: it never rewrites the
// capacity target or another tab's repo picks, and additions still come
// from the app's discovery.
func TestWatchPatchMergesOneRepo(t *testing.T) {
	e, f, _ := newGHEnv(t)
	e.connect(f)
	e.mustStatus(http.StatusOK, "GET", "/api/ui/github/repos", nil) // discovery: acme/web, acme/api, other/lib
	target := 21.0
	e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{MergesPerDayTarget: &target})
	// Another tab watched other/lib.
	e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{Watch: &api.WatchChange{Repo: "other/lib", Watch: true}})
	// This tab ticks acme/web; its own snapshot knew neither change.
	st := decode[api.Settings](t, e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{Watch: &api.WatchChange{Repo: "Acme/Web", Watch: true}}))
	if st.MergesPerDayTarget != 21 || fmt.Sprint(st.WatchedRepos) != "[other/lib acme/web]" {
		t.Fatalf("after tick: target %v, repos %v", st.MergesPerDayTarget, st.WatchedRepos)
	}
	// Repeating a tick is a no-op; removing touches only that repo.
	e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{Watch: &api.WatchChange{Repo: "acme/web", Watch: true}})
	st = decode[api.Settings](t, e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{Watch: &api.WatchChange{Repo: "other/lib", Watch: false}}))
	if st.MergesPerDayTarget != 21 || fmt.Sprint(st.WatchedRepos) != "[acme/web]" {
		t.Fatalf("after untick: target %v, repos %v", st.MergesPerDayTarget, st.WatchedRepos)
	}
	// Not visible to the app, or not owner/repo: refused, nothing written.
	e.mustStatus(http.StatusBadRequest, "PATCH", "/api/ui/settings", api.SettingsPatch{Watch: &api.WatchChange{Repo: "evil/unseen", Watch: true}})
	e.mustStatus(http.StatusBadRequest, "PATCH", "/api/ui/settings", api.SettingsPatch{Watch: &api.WatchChange{Repo: "../x", Watch: true}})
	if st := decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil)); fmt.Sprint(st.WatchedRepos) != "[acme/web]" {
		t.Fatalf("refused tick wrote: %v", st.WatchedRepos)
	}
}

// A Client ID saved while connected: Connect with this app starts a flow
// with it, the working connection stays until that flow is confirmed (B2),
// and then the pasted app replaces it.
func TestCandidateWhileConnectedKeepsConnectionUntilConfirm(t *testing.T) {
	e, f := newBuiltInEnv(t)
	e.connect(f)
	c := e.mustStatus(http.StatusOK, "PUT", "/api/ui/github/app", api.GitHubAppSetup{ClientID: testUIClientID})
	if conn := decode[api.GitHubConnection](t, c); conn.State != api.GitHubAppConnected || conn.Candidate == nil || conn.ClientID != testClientID {
		t.Fatalf("after saving the candidate: %+v", conn)
	}
	f.answers("pending", "ok")
	e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device", struct{}{})
	st := e.waitState(api.DeviceAwaiting)
	if !st.ConfirmRequired {
		t.Fatal("the pasted app's flow must be confirmed by a person")
	}
	if conn := e.ghConn(); conn.State != api.GitHubAppConnected || conn.ClientID != testClientID {
		t.Fatalf("connection replaced before confirm: %+v", conn)
	}
	conn := decode[api.GitHubConnection](t, e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device/confirm", api.GitHubDeviceConfirm{FlowID: st.FlowID}))
	if conn.ClientID != testUIClientID || conn.ClientIDSource != api.AppSourceDashboard || conn.Candidate != nil {
		t.Fatalf("after confirm: %+v", conn)
	}
}

// A combined target + watch PATCH that fails validation writes nothing.
func TestCombinedPatchRejectedWritesNothing(t *testing.T) {
	e, f, _ := newGHEnv(t)
	e.connect(f)
	e.mustStatus(http.StatusOK, "GET", "/api/ui/github/repos", nil)
	saved, next, bad := 21.0, 8.0, -1.0
	e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{MergesPerDayTarget: &saved})
	e.mustStatus(http.StatusBadRequest, "PATCH", "/api/ui/settings", api.SettingsPatch{MergesPerDayTarget: &next, Watch: &api.WatchChange{Repo: "evil/unseen", Watch: true}})
	e.mustStatus(http.StatusBadRequest, "PATCH", "/api/ui/settings", api.SettingsPatch{MergesPerDayTarget: &bad, Watch: &api.WatchChange{Repo: "acme/web", Watch: true}})
	st := decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil))
	if st.MergesPerDayTarget != 21 || len(st.WatchedRepos) != 0 {
		t.Fatalf("a rejected PATCH wrote: target %v, repos %v", st.MergesPerDayTarget, st.WatchedRepos)
	}
	// Both valid: both written.
	st = decode[api.Settings](t, e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{MergesPerDayTarget: &next, Watch: &api.WatchChange{Repo: "acme/web", Watch: true}}))
	if st.MergesPerDayTarget != 8 || fmt.Sprint(st.WatchedRepos) != "[acme/web]" {
		t.Fatalf("valid combined PATCH: target %v, repos %v", st.MergesPerDayTarget, st.WatchedRepos)
	}
}

// LIVE: the built-in app's Client ID saved as a candidate (pasted by hand
// before the built-in app shipped) is the built-in app: dropped on the next
// read and at start, and its flow needs no confirm. Another ID stays.
func TestBuiltInIDCandidateHeals(t *testing.T) {
	e, f := newBuiltInEnv(t)
	put := func(id string) {
		if err := e.st.PutSetting(t.Context(), store.SettingGitHubAppCandidate, appCandidate{ClientID: id, Slug: "agent-smith-ci", SavedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	saved := func() bool {
		var c appCandidate
		found, err := e.st.GetSetting(t.Context(), store.SettingGitHubAppCandidate, &c)
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	put(testClientID)
	e.srv.healBuiltInCandidate(t.Context()) // at start
	if saved() {
		t.Fatal("start kept the built-in ID as a candidate")
	}
	put(testClientID)
	if c := e.ghConn(); c.Candidate != nil || c.ClientIDSource != api.AppSourceBuiltIn || saved() {
		t.Fatalf("settings read: %+v, still saved %v", c, saved())
	}
	put(testClientID)
	f.answers("pending", "ok")
	e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device", struct{}{})
	if st := e.waitState(api.DeviceAwaiting); st.ConfirmRequired {
		t.Fatal("the built-in app's flow asked for a confirm")
	}
	e.mustStatus(http.StatusNoContent, "DELETE", "/api/ui/github/device", nil)
	// Pasting the built-in ID saves nothing.
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/github/app", api.GitHubAppSetup{ClientID: testClientID})
	if saved() {
		t.Fatal("pasting the built-in ID saved a candidate")
	}
	// Another ID is left alone.
	put(testUIClientID)
	if c := e.ghConn(); c.Candidate == nil || c.Candidate.ClientID != testUIClientID {
		t.Fatalf("own app candidate dropped: %+v", c)
	}
}

// A pending confirm (your own app) never reads as connected: Overview says
// so and is not configured, and the connection reports it.
func TestPendingConfirmIsNotConnected(t *testing.T) {
	e, f := newBuiltInEnv(t)
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/github/app", api.GitHubAppSetup{ClientID: testUIClientID})
	f.answers("pending", "ok")
	e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device", struct{}{})
	st := e.waitState(api.DeviceAwaiting)
	if !st.ConfirmRequired {
		t.Fatal("own app needs a confirm")
	}
	var ov api.Overview
	if err := json.Unmarshal(e.mustStatus(http.StatusOK, "GET", "/api/ui/overview", nil), &ov); err != nil {
		t.Fatal(err)
	}
	if ov.GitHub.Configured || !ov.GitHub.ConfirmPending {
		t.Fatalf("overview while pending: %+v", ov.GitHub)
	}
	if c := e.ghConn(); c.State == api.GitHubAppConnected || !c.ConfirmPending {
		t.Fatalf("connection while pending: %+v", c)
	}
	e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device/confirm", api.GitHubDeviceConfirm{FlowID: st.FlowID})
	ov = api.Overview{}
	if err := json.Unmarshal(e.mustStatus(http.StatusOK, "GET", "/api/ui/overview", nil), &ov); err != nil {
		t.Fatal(err)
	}
	if !ov.GitHub.Configured || ov.GitHub.ConfirmPending {
		t.Fatalf("overview after confirm: %+v", ov.GitHub)
	}
}

// LIVE: Overview read "GitHub disconnected" while jobs synced, because its
// configured flag looked at the poll token only. It now follows the same
// effective credential as the poller: the app connection, else the poll
// token; an unusable connection or a pending confirm is not configured.
func TestOverviewGitHubFollowsThePollersCredential(t *testing.T) {
	overview := func(e *testEnv) api.GitHubStatus {
		var ov api.Overview
		if err := json.Unmarshal(e.mustStatus(http.StatusOK, "GET", "/api/ui/overview", nil), &ov); err != nil {
			t.Fatal(err)
		}
		return ov.GitHub
	}
	e, f := newBuiltInEnv(t)
	if g := overview(e); g.Configured {
		t.Fatalf("nothing connected: %+v", g)
	}
	e.connect(f) // app only, no poll token: what LIVE runs
	if g := overview(e); !g.Configured || g.ConfirmPending {
		t.Fatalf("app connection: %+v", g)
	}
	if cred, err := e.srv.pollingCredential(t.Context()); err != nil || cred.Source != api.SourceApp {
		t.Fatalf("poller credential: %+v %v", cred, err)
	}
	// A connection that needs reconnecting is not configured.
	c, _, err := e.srv.loadAppCredential(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.srv.updateAppIf(t.Context(), c.version(), func(c *appCredential) { c.Broken = "refresh_rejected" }); err != nil {
		t.Fatal(err)
	}
	if g := overview(e); g.Configured {
		t.Fatalf("reconnect needed: %+v", g)
	}

	// Poll token only.
	p, _ := newBuiltInEnv(t)
	if err := p.st.PutSecret(t.Context(), store.SecretGitHubToken, "github_pat_TESTTOKEN"); err != nil {
		t.Fatal(err)
	}
	if g := overview(p); !g.Configured {
		t.Fatalf("poll token: %+v", g)
	}
}
