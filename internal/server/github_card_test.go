package server

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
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
	inner := f.ts.Config.Handler
	f.ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user/installations" {
			fmt.Fprint(w, `{"total_count":1,"installations":[{"id":1,"app_slug":"agent-smith-renamed","account":{"login":"acme","type":"Organization"}}]}`)
			return
		}
		inner.ServeHTTP(w, r)
	})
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
