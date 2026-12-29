package server

import (
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// testUIClientID is a Client ID pasted in Settings (a dashboard-created app).
const testUIClientID = "Iv23liTESTUIAPP0"

// newUIAppEnv is newGHEnv with no app in server.json and none built in: the
// owner sets one up from the dashboard.
func newUIAppEnv(t *testing.T) (*testEnv, *fakeGitHub, *syncBuffer) {
	e, f, logs := newGHEnv(t)
	e.srv.Cfg.GitHubAppClientID, e.srv.Cfg.GitHubAppSlug = "", ""
	e.srv.gh.builtIn = githubApp{}
	return e, f, logs
}

func (e *testEnv) ghConn() api.GitHubConnection {
	e.t.Helper()
	return decode[api.GitHubConnection](e.t, e.mustStatus(http.StatusOK, "GET", "/api/ui/github/connection", nil))
}

func TestPastedClientIDValidated(t *testing.T) {
	e, _, _ := newUIAppEnv(t)
	for _, id := range []string{"abc", "Iv", "iv1.abc", "Iv1 abc", "Iv1<script>", `Iv1.abc"><img src=x>`, "Iv1/../x", "Iv1-abc", "Iv1." + strings.Repeat("a", 64)} {
		e.mustStatus(http.StatusBadRequest, "PUT", "/api/ui/github/app", api.GitHubAppSetup{ClientID: id})
	}
	e.mustStatus(http.StatusBadRequest, "PUT", "/api/ui/github/app", api.GitHubAppSetup{})
	e.mustStatus(http.StatusBadRequest, "PUT", "/api/ui/github/app", api.GitHubAppSetup{ClientID: testUIClientID, AppURL: "https://github.com/apps/x"})
	if c := e.ghConn(); c.Candidate != nil || c.State != api.GitHubAppNotConfigured {
		t.Fatalf("a rejected ID was kept: %+v", c)
	}
	c := decode[api.GitHubConnection](t, e.mustStatus(http.StatusOK, "PUT", "/api/ui/github/app", api.GitHubAppSetup{ClientID: testUIClientID}))
	if c.Candidate == nil || c.Candidate.ClientID != testUIClientID || c.State != api.GitHubAppNotConfigured || c.ClientID != "" {
		t.Fatalf("candidate: %+v", c)
	}
}

// The candidate is only a candidate: nothing changes until a device flow
// made with it is confirmed.
func TestCandidateBecomesActiveOnlyOnConfirm(t *testing.T) {
	e, f, _ := newUIAppEnv(t)
	e.mustStatus(http.StatusBadRequest, "POST", "/api/ui/github/device", struct{}{})
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/github/app", api.GitHubAppSetup{ClientID: testUIClientID})

	f.answers("pending", "ok")
	e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device", struct{}{})
	e.waitState(api.DeviceAwaiting)
	if _, found, _ := e.srv.loadAppCredential(t.Context()); found {
		t.Fatal("published before confirm")
	}
	if c := e.ghConn(); c.State != api.GitHubAppNotConfigured || c.Candidate == nil {
		t.Fatalf("before confirm: %+v", c)
	}
	// Cancelling leaves the candidate and no connection.
	e.mustStatus(http.StatusNoContent, "DELETE", "/api/ui/github/device", struct{}{})
	if c := e.ghConn(); c.State != api.GitHubAppNotConfigured || c.Candidate == nil {
		t.Fatalf("after cancel: %+v", c)
	}

	conn := e.connect(f)
	if conn.State != api.GitHubAppConnected || conn.ClientID != testUIClientID || conn.ClientIDSource != api.AppSourceDashboard || conn.Candidate != nil {
		t.Fatalf("after confirm: %+v", conn)
	}
	if _, err := e.srv.appToken(t.Context()); err != nil {
		t.Fatalf("token: %v", err)
	}
	// Disconnect: the app goes back to being the candidate.
	e.mustStatus(http.StatusNoContent, "DELETE", "/api/ui/github/connection", struct{}{})
	if c := e.ghConn(); c.State != api.GitHubAppNotConfigured || c.Candidate == nil || c.Candidate.ClientID != testUIClientID {
		t.Fatalf("after disconnect: %+v", c)
	}
}

func TestActiveConnectionSurvivesBadCandidate(t *testing.T) {
	e, f, _ := newUIAppEnv(t)
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/github/app", api.GitHubAppSetup{ClientID: testUIClientID})
	e.connect(f)

	// A flow started under the working app is voided by a newer candidate.
	f.answers("pending", "ok")
	e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device", struct{}{})
	st := e.waitState(api.DeviceAwaiting)
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/github/app", api.GitHubAppSetup{ClientID: "Iv1.hostile0000"})
	e.mustStatus(http.StatusConflict, "POST", "/api/ui/github/device/confirm", api.GitHubDeviceConfirm{FlowID: st.FlowID})

	c := e.ghConn()
	if c.State != api.GitHubAppConnected || c.ClientID != testUIClientID || c.Candidate == nil || c.Candidate.ClientID != "Iv1.hostile0000" {
		t.Fatalf("connection after a bad candidate: %+v", c)
	}
	if _, err := e.srv.appToken(t.Context()); err != nil {
		t.Fatalf("the working connection stopped: %v", err)
	}
	cred, err := e.srv.pollingCredential(t.Context())
	if err != nil || cred.Source != api.SourceApp {
		t.Fatalf("polling: %+v %v", cred, err)
	}
	// Dropping the candidate leaves the connection alone.
	e.mustStatus(http.StatusNoContent, "DELETE", "/api/ui/github/app", struct{}{})
	if c := e.ghConn(); c.State != api.GitHubAppConnected || c.Candidate != nil {
		t.Fatalf("after dropping the candidate: %+v", c)
	}
}

// server.json's app wins: the dashboard cannot set one beside it.
func TestServerJSONAppWinsOverPasted(t *testing.T) {
	e, f, _ := newGHEnv(t)
	e.mustStatus(http.StatusConflict, "PUT", "/api/ui/github/app", api.GitHubAppSetup{ClientID: testUIClientID})
	if c := e.connect(f); c.ClientIDSource != api.AppSourceServerJSON || c.ClientID != testClientID {
		t.Fatalf("connection: %+v", c)
	}
}

func TestParseAppURL(t *testing.T) {
	good := map[string]string{
		"https://github.com/apps/agent-smith-1a2b":                           "agent-smith-1a2b",
		"https://github.com/apps/agent-smith-1a2b/":                          "agent-smith-1a2b",
		" https://github.com/settings/apps/agent-smith-1a2b ":                "agent-smith-1a2b",
		"https://github.com/organizations/acme/settings/apps/agent-smith-x9": "agent-smith-x9",
	}
	for in, want := range good {
		if got, err := parseAppURL(in); err != nil || got != want {
			t.Errorf("parseAppURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"", "agent-smith", "github.com/apps/x",
		"http://github.com/apps/x", "javascript:alert(1)", "ftp://github.com/apps/x",
		"https://github.com.evil.example/apps/x", "https://evil.example/github.com/apps/x",
		"https://user@github.com/apps/x", "https://github.com@evil.example/apps/x", "https://github.com:8443/apps/x",
		"https://www.github.com/apps/x", "https://GITHUB.com/apps/x",
		"https://github.com/apps/x?next=https://evil.example", "https://github.com/apps/x?", "https://github.com/apps/x#y",
		"https://github.com/apps/x/installations/new", "https://github.com/apps", "https://github.com/apps//x",
		"https://github.com/apps/X", "https://github.com/apps/x%2Fy", "https://github.com/apps/../settings",
		"https://github.com/organizations/-bad/settings/apps/x", "https://github.com/organizations/acme/apps/x",
		"https://github.com/settings/apps/x/advanced", "https://github.com/apps/" + strings.Repeat("a", 65),
	} {
		if got, err := parseAppURL(in); err == nil {
			t.Errorf("parseAppURL(%q) accepted %q", in, got)
		}
	}
}

func TestAppURLSetsTheSlug(t *testing.T) {
	e, _, _ := newUIAppEnv(t)
	e.mustStatus(http.StatusConflict, "PUT", "/api/ui/github/app", api.GitHubAppSetup{AppURL: "https://github.com/apps/agent-smith-1a2b"})
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/github/app", api.GitHubAppSetup{ClientID: testUIClientID})
	e.mustStatus(http.StatusBadRequest, "PUT", "/api/ui/github/app", api.GitHubAppSetup{AppURL: "https://github.com.evil.example/apps/x"})
	c := decode[api.GitHubConnection](t, e.mustStatus(http.StatusOK, "PUT", "/api/ui/github/app", api.GitHubAppSetup{AppURL: "https://github.com/apps/agent-smith-1a2b"}))
	if c.Candidate == nil || c.Candidate.AppSlug != "agent-smith-1a2b" {
		t.Fatalf("candidate: %+v", c.Candidate)
	}
}

// installations answers /user/installations with body and passes the rest
// through.
func installations(f *fakeGitHub, body string) {
	inner := testutil.Handler(f.ts)
	testutil.SetHandler(f.ts, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user/installations" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, body)
			return
		}
		inner.ServeHTTP(w, r)
	}))
}

func TestInstallationPermissionWarning(t *testing.T) {
	e, f, logs := newGHEnv(t)
	e.connect(f)
	list := decode[api.GitHubRepoList](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/github/repos", nil))
	if list.ExtraPermissions != nil || e.ghConn().ExtraPermissions != nil {
		t.Fatalf("no permissions reported, yet a warning: %+v", list.ExtraPermissions)
	}
	installations(f, `{"total_count":2,"installations":[`+
		`{"id":1,"app_slug":"agent-smith-test","permissions":{"actions":"read","administration":"write","metadata":"read","organization_self_hosted_runners":"read"}},`+
		`{"id":2,"app_slug":"agent-smith-test","permissions":{"metadata":"read","contents":"read","<b>x</b>":"admin"}}]}`)
	list = decode[api.GitHubRepoList](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/github/repos", nil))
	want := []string{"administration:write", "contents:read", "other:admin"}
	if !reflect.DeepEqual(list.ExtraPermissions, want) {
		t.Fatalf("repo list warning %v, want %v", list.ExtraPermissions, want)
	}
	if got := e.ghConn().ExtraPermissions; !reflect.DeepEqual(got, want) {
		t.Fatalf("connection warning %v, want %v", got, want)
	}
	if !strings.Contains(logs.String(), "can do more than AgentSmith needs") || strings.Contains(logs.String(), "<b>") {
		t.Fatalf("log: %s", logs.String())
	}
}

// A dashboard-created app learns its slug from the installations.
func TestUIAppLearnsSlugFromInstallations(t *testing.T) {
	e, f, _ := newUIAppEnv(t)
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/github/app", api.GitHubAppSetup{ClientID: testUIClientID})
	e.connect(f)
	if c := e.ghConn(); c.AppSlug != "" {
		t.Fatalf("slug before discovery: %q", c.AppSlug)
	}
	installations(f, `{"total_count":1,"installations":[{"id":1,"app_slug":"agent-smith-q7x2","permissions":{"metadata":"read"}}]}`)
	list := decode[api.GitHubRepoList](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/github/repos", nil))
	if list.InstallURL != "https://github.com/apps/agent-smith-q7x2/installations/new" {
		t.Fatalf("install url %q", list.InstallURL)
	}
	if c := e.ghConn(); c.AppSlug != "agent-smith-q7x2" {
		t.Fatalf("slug %q", c.AppSlug)
	}
}

func TestAppSetupNeedsSessionBrowserWriteAndNoDemo(t *testing.T) {
	e, _, _ := newUIAppEnv(t)
	e.client.Jar = newJar()
	e.mustStatus(http.StatusUnauthorized, "PUT", "/api/ui/github/app", api.GitHubAppSetup{ClientID: testUIClientID})
	e.mustStatus(http.StatusUnauthorized, "DELETE", "/api/ui/github/app", struct{}{})
	e.login()
	e.mustStatus(http.StatusForbidden, "PUT", "/api/ui/github/app", api.GitHubAppSetup{ClientID: testUIClientID}, withHeader("Origin", "https://evil.example.com"))
	e.srv.Cfg.Demo = true
	e.mustStatus(http.StatusForbidden, "PUT", "/api/ui/github/app", api.GitHubAppSetup{ClientID: testUIClientID})
	e.mustStatus(http.StatusForbidden, "DELETE", "/api/ui/github/app", struct{}{})
	if _, have, _ := e.srv.loadCandidate(t.Context()); have {
		t.Fatal("a candidate was saved")
	}
}

// A PAT-only dashboard keeps polling with its token while a dashboard app is
// set up; the app takes over only on the confirmed connection.
func TestPollTokenKeepsPollingUntilAppConfirmed(t *testing.T) {
	e, f, _ := newUIAppEnv(t)
	ctx := t.Context()
	if err := e.st.PutSecret(ctx, store.SecretGitHubToken, "github_pat_TESTPOLL"); err != nil {
		t.Fatal(err)
	}
	source := func() string {
		t.Helper()
		c, err := e.srv.pollingCredential(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return c.Source
	}
	if got := source(); got != api.SourcePollToken {
		t.Fatalf("before setup: %s", got)
	}
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/github/app", api.GitHubAppSetup{ClientID: testUIClientID})
	f.answers("pending", "ok")
	e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device", struct{}{})
	st := e.waitState(api.DeviceAwaiting)
	if got := source(); got != api.SourcePollToken {
		t.Fatalf("awaiting confirmation: %s", got)
	}
	e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device/confirm", api.GitHubDeviceConfirm{FlowID: st.FlowID})
	if got := source(); got != api.SourceApp {
		t.Fatalf("after confirm: %s", got)
	}
}

// What we ask an owner for is never what we warn about: the docs' table, the
// link that is prefilled on the dashboard and the Overview's warning about jobs
// that no runner took, against the permissions that are allowed.
func TestAskedPermissionsAreAllowed(t *testing.T) {
	read := func(path, pattern string) map[string]bool {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(path)))
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, m := range regexp.MustCompile(pattern).FindAllStringSubmatch(string(raw), -1) {
			out[strings.ToLower(strings.ReplaceAll(m[1], " ", "_"))] = true
		}
		return out
	}
	docs := read("docs/github-app.md", `(?m)^\| ([A-Z][a-z ]+) \| [a-z]`)
	docs["organization_self_hosted_runners"] = len(read("docs/github-app.md", `(Self-hosted runners): Read-only`)) == 1
	if !maps.Equal(docs, readPermissions) {
		t.Errorf("the docs ask for %v, allowed are %v", docs, readPermissions)
	}
	link := read("web/static/js/ghstate.js", `([a-z_]+): 'read'`)
	warning := read("web/static/js/pages/overview.js", `needs ([A-Z][a-z]+): read`)
	if len(link) < 3 || !warning["checks"] {
		t.Fatalf("not found in the source: %v, %v", link, warning)
	}
	asked := map[string]string{}
	for name := range link {
		asked[name] = "read"
	}
	for name := range warning {
		asked[name] = "read"
	}
	if extra := extraPermissions([]github.Installation{{Permissions: asked}}); extra != nil {
		t.Errorf("asked for and warned about: %v", extra)
	}
}
