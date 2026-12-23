//go:build !windows

package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
)

const (
	testSignerCredential = "asa_TESTSIGNERCREDENTIAL"
	testLoginToken       = "asa_TESTLOGIN"
)

// appFake is a fake token signer and a fake GitHub that accepts its tokens.
type appFake struct {
	t   *testing.T
	now func() time.Time

	mu     sync.Mutex
	made   int             // tokens given out
	valid  map[string]bool // tokens GitHub accepts
	answer func(w http.ResponseWriter) bool
	used   map[string]int // requests to the repo API by token
	signer *httptest.Server
	github *httptest.Server
}

func newAppFake(t *testing.T, now func() time.Time) *appFake {
	f := &appFake{t: t, now: now, valid: map[string]bool{testLoginToken: true}, used: map[string]int{}}
	f.signer = httptest.NewServer(http.HandlerFunc(f.sign))
	f.github = httptest.NewServer(http.HandlerFunc(f.api))
	t.Cleanup(f.signer.Close)
	t.Cleanup(f.github.Close)
	return f
}

func testAppToken(n int) string { return fmt.Sprintf("ghs_TESTINSTALLATION%d.TESTPART", n) }

func (f *appFake) sign(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer "+testSignerCredential {
		f.t.Errorf("signer called with %s and the wrong credential", r.Method)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if f.answer != nil && f.answer(w) {
		return
	}
	f.made++
	f.valid[testAppToken(f.made)] = true
	_ = json.NewEncoder(w).Encode(map[string]any{"token": testAppToken(f.made), "expires_at": f.now().Add(time.Hour)})
}

func (f *appFake) api(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !f.valid[tok] {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("X-RateLimit-Remaining", "4500")
	switch p := r.URL.Path; {
	case p == "/installation/repositories":
		fmt.Fprint(w, `{"total_count":3,"repositories":[]}`)
		return
	case p == "/repos/acme/web":
		testJSON(f.t, w, github.Repo{DefaultBranch: "main"})
	case p == "/repos/acme/web/actions/runs":
		fmt.Fprint(w, `{"total_count":0,"workflow_runs":[]}`)
	case p == "/repos/acme/web/actions/runners":
		fmt.Fprint(w, `{"total_count":0,"runners":[]}`)
	default:
		http.NotFound(w, r)
	}
	f.used[tok]++
}

func (f *appFake) set(answer func(http.ResponseWriter) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answer = answer
}

// signerDown makes the signer answer 500.
func signerDown(w http.ResponseWriter) bool {
	w.WriteHeader(http.StatusInternalServerError)
	fmt.Fprint(w, "asa_TESTSIGNERBODY")
	return true
}

func (f *appFake) revoke(tok string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.valid, tok)
}

// usedNow returns who asked for repos since the last call.
func (f *appFake) usedNow() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for tok := range f.used {
		out = append(out, tok)
	}
	clear(f.used)
	slices.Sort(out)
	return out
}

// appEnv is a server that polls with tokens from f's signer.
func appEnv(t *testing.T, login bool) (*testEnv, *appFake, *syncBuffer) {
	t.Helper()
	var e *testEnv
	f := newAppFake(t, func() time.Time { return e.now() })
	e = newTestEnvWith(t, func(c *Config) { c.GitHubTokenURL = f.signer.URL + "/token" })
	e.freeze()
	logs := e.captureLogs()
	e.srv.jobs.githubBase = f.github.URL
	ctx := t.Context()
	if err := e.st.PutSetting(ctx, store.SettingWatchedRepos, []string{"acme/web"}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.PutSecret(ctx, store.SecretGitHubTokenURL, testSignerCredential); err != nil {
		t.Fatal(err)
	}
	if login {
		if err := e.st.PutSecret(ctx, store.SecretGitHubToken, testLoginToken); err != nil {
			t.Fatal(err)
		}
	}
	e.login()
	return e, f, logs
}

// cycle polls once and returns the state the dashboard sees.
func (e *testEnv) cycle() api.GitHubStatus {
	e.t.Helper()
	if _, err := e.srv.pollCycle(e.t.Context()); err != nil {
		e.t.Fatal(err)
	}
	st, err := e.srv.githubStatus(e.t.Context())
	if err != nil {
		e.t.Fatal(err)
	}
	return st
}

func (e *testEnv) attentionItem(kind string) *mcp.AttentionItem {
	e.t.Helper()
	att, err := e.srv.attention(e.t.Context())
	if err != nil {
		e.t.Fatal(err)
	}
	for _, it := range att.Items {
		if it.Kind == kind {
			return &it
		}
	}
	return nil
}

func (e *testEnv) woken() bool {
	select {
	case <-e.srv.jobs.wake:
		return true
	default:
		return false
	}
}

// The whole life of a token: in use, renewed 5 minutes before it expires,
// kept while renewing fails, replaced by the login once it has expired, and
// back when renewing works again. Neither a token nor the credential for the
// signer is ever in the logs, an answer of the API, or (the token) on disk.
func TestAppTokenLifecycle(t *testing.T) {
	e, f, logs := appEnv(t, true)
	start := e.now()

	st := e.cycle()
	if got := f.usedNow(); !slices.Equal(got, []string{testAppToken(1)}) {
		t.Fatalf("polled with %v", got)
	}
	src := st.TokenSource
	if st.Source != api.SourceAppToken || !st.Configured || st.LastError != "" || src == nil || !src.InUse || src.Kind != api.TokenSourceURL ||
		src.Error != "" || src.Fallback != api.SourcePollToken || !src.ExpiresAt.Equal(start.Add(time.Hour)) || !src.RenewsAt.Equal(start.Add(55*time.Minute)) {
		t.Fatalf("status %+v token source %+v", st, src)
	}
	if e.woken() {
		t.Fatal("the cycle that got the token asks for another cycle")
	}

	// Not before 5 minutes are left.
	e.advance(54 * time.Minute)
	e.cycle()
	if got := f.usedNow(); !slices.Equal(got, []string{testAppToken(1)}) {
		t.Fatalf("54 minutes in: polled with %v", got)
	}
	e.advance(time.Minute)
	e.cycle()
	if got := f.usedNow(); !slices.Equal(got, []string{testAppToken(2)}) {
		t.Fatalf("55 minutes in: polled with %v", got)
	}

	// Renewing fails: warned at once, the token still works.
	f.set(signerDown)
	e.advance(55 * time.Minute)
	failing := e.now()
	st = e.cycle()
	if got := f.usedNow(); !slices.Equal(got, []string{testAppToken(2)}) {
		t.Fatalf("while renewing fails: polled with %v", got)
	}
	if src = st.TokenSource; !src.InUse || src.Error != api.TokenErrFailed || !src.FailingSince.Equal(failing) || !src.NextAttemptAt.Equal(failing.Add(time.Minute)) {
		t.Fatalf("token source %+v", src)
	}
	it := e.attentionItem(mcp.KindGitHubTokenSource)
	if it == nil || it.Severity != mcp.SeverityWarning || it.Evidence.TokenError != api.TokenErrFailed || it.Evidence.Fallback != api.SourcePollToken {
		t.Fatalf("attention %+v", it)
	}

	// It expires: the login polls, with its own limits.
	e.advance(5 * time.Minute)
	st = e.cycle()
	if got := f.usedNow(); !slices.Equal(got, []string{testLoginToken}) {
		t.Fatalf("after the expiry: polled with %v", got)
	}
	if src = st.TokenSource; st.Source != api.SourcePollToken || st.RequestsPerHour != hourlyGitHubRequestsUser || st.PollIntervalS != minUserPollIntervalS ||
		src.InUse || src.Error == "" || !src.FailingSince.Equal(failing) || st.LastError != "" {
		t.Fatalf("status %+v token source %+v", st, src)
	}
	if it = e.attentionItem(mcp.KindGitHubTokenSource); it == nil || !strings.Contains(it.Summary, "the GitHub login polls") {
		t.Fatalf("attention %+v", it)
	}

	// The signer works again: found by the token loop, which wakes the poller.
	f.set(nil)
	e.advance(tokenRetryMax)
	e.woken()
	e.srv.renewAppToken(t.Context())
	if !e.woken() {
		t.Fatal("the poller is not woken for the new token")
	}
	st = e.cycle()
	if got := f.usedNow(); !slices.Equal(got, []string{testAppToken(3)}) {
		t.Fatalf("after recovery: polled with %v", got)
	}
	if src = st.TokenSource; st.Source != api.SourceAppToken || st.RequestsPerHour != hourlyGitHubRequestsApp || !src.InUse || src.Error != "" || src.FailingSince != nil {
		t.Fatalf("status %+v token source %+v", st, src)
	}
	if it = e.attentionItem(mcp.KindGitHubTokenSource); it != nil {
		t.Fatalf("still in the attention list: %+v", it)
	}

	// Each credential kept its own count.
	for _, key := range []string{e.srv.tokens.key, budgetKey(testLoginToken)} {
		b, err := e.srv.readGitHubBudget(t.Context(), key)
		if err != nil || len(b.Minutes) == 0 {
			t.Fatalf("budget %s: %+v %v", key, b, err)
		}
	}

	answers := string(e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil)) + string(e.mustStatus(http.StatusOK, "GET", "/api/ui/overview", nil)) +
		string(e.mustStatus(http.StatusOK, "GET", "/api/ui/github/sync", nil)) + fmt.Sprint(callTool(t, e.srv, "what_needs_attention", nil), callTool(t, e.srv, "fleet_summary", nil))
	for _, secret := range []string{"TESTINSTALLATION", testSignerCredential, "TESTSIGNERBODY", f.signer.URL} {
		if strings.Contains(logs.String(), secret) || strings.Contains(answers, secret) {
			t.Fatalf("%q in the logs or an answer", secret)
		}
	}
	if !strings.Contains(logs.String(), "GitHub App token could not be renewed") || !strings.Contains(logs.String(), "GitHub App token renewed") {
		t.Fatalf("renewals are not logged: %s", logs)
	}
	files, err := os.ReadDir(e.srv.Cfg.DataDir)
	if err != nil || len(files) == 0 {
		t.Fatal(err)
	}
	stored := false
	for _, file := range files {
		raw, err := os.ReadFile(filepath.Join(e.srv.Cfg.DataDir, file.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte("TESTINSTALLATION")) {
			t.Fatalf("a token is on disk in %s", file.Name())
		}
		stored = stored || bytes.Contains(raw, []byte(testSignerCredential))
	}
	if !stored {
		t.Fatal("the scan does not see what is stored: it proves nothing")
	}
}

// Without a login nothing polls while the App token is down, and both warnings
// say so. A manual retry asks the signer at once.
func TestAppTokenDownWithoutLogin(t *testing.T) {
	e, f, _ := appEnv(t, false)
	f.set(signerDown)
	st := e.cycle()
	if got := f.usedNow(); len(got) != 0 {
		t.Fatalf("polled with %v", got)
	}
	if st.Configured || st.LastError == "" || st.TokenSource.InUse || st.TokenSource.Fallback != api.SourceNone {
		t.Fatalf("status %+v token source %+v", st, st.TokenSource)
	}
	if it := e.attentionItem(mcp.KindGitHubTokenSource); it == nil || it.Severity != mcp.SeverityCritical || !strings.Contains(it.Summary, "nothing polls GitHub") {
		t.Fatalf("attention %+v", it)
	}
	if e.attentionItem(mcp.KindGitHubSyncStale) == nil {
		t.Fatal("no github_sync_stale")
	}
	// Another cycle does not ask before the next attempt is due.
	f.set(func(http.ResponseWriter) bool { t.Error("signer asked again too early"); return false })
	e.cycle()
	f.set(nil)
	e.mustStatus(http.StatusAccepted, "POST", "/api/ui/github/sync", struct{}{})
	if st = e.cycle(); st.Source != api.SourceAppToken || st.LastError != "" || !st.TokenSource.InUse {
		t.Fatalf("after the retry: %+v", st)
	}
	if got := f.usedNow(); !slices.Equal(got, []string{testAppToken(1)}) {
		t.Fatalf("polled with %v", got)
	}
}

// GitHub refuses the token during a cycle (the App was reinstalled, say): a
// new one is fetched and the cycle goes on. When GitHub refuses that one too,
// the login takes over.
func TestAppTokenRefusedByGitHub(t *testing.T) {
	e, f, _ := appEnv(t, true)
	e.cycle()
	e.advance(10 * time.Minute)
	f.usedNow()
	f.revoke(testAppToken(1))
	if st := e.cycle(); st.LastError != "" || !st.TokenSource.InUse {
		t.Fatalf("status %+v", st)
	}
	if got := f.usedNow(); !slices.Equal(got, []string{testAppToken(2)}) {
		t.Fatalf("polled with %v", got)
	}
	f.revoke(testAppToken(2))
	f.set(func(w http.ResponseWriter) bool {
		fmt.Fprintf(w, `{"token":"ghs_TESTREFUSED","expires_at":%q}`, e.now().Add(time.Hour).Format(time.RFC3339))
		return true
	})
	e.advance(10 * time.Minute)
	e.woken()
	e.cycle()
	if !e.woken() {
		t.Fatal("no cycle with the login follows at once")
	}
	st := e.cycle()
	if got := f.usedNow(); !slices.Equal(got, []string{testLoginToken}) {
		t.Fatalf("polled with %v", got)
	}
	if st.Source != api.SourcePollToken || st.TokenSource.InUse || st.TokenSource.Error != api.TokenErrRefused {
		t.Fatalf("status %+v token source %+v", st, st.TokenSource)
	}
}

func TestTokenURLAnswers(t *testing.T) {
	now := jobTestNow
	in := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }
	redirected := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirected = true }))
	defer target.Close()
	for name, tc := range map[string]struct {
		status     int
		body       string
		credential string
		want       string
	}{
		"good":               {200, `{"token":"ghs_TESTA.TESTB-c_d","expires_at":"` + in(time.Hour) + `","permissions":{}}`, "asa_TEST", ""},
		"not 200":            {403, `no`, "asa_TEST", api.TokenErrFailed},
		"redirect":           {302, ``, "asa_TEST", api.TokenErrFailed},
		"not JSON":           {200, `ghs_TESTTOKEN`, "asa_TEST", api.TokenErrAnswer},
		"no expiry":          {200, `{"token":"ghs_TESTTOKEN"}`, "asa_TEST", api.TokenErrAnswer},
		"a person's token":   {200, `{"token":"ghp_TESTTOKEN","expires_at":"` + in(time.Hour) + `"}`, "asa_TEST", api.TokenErrAnswer},
		"token with newline": {200, `{"token":"ghs_TEST\nTOKEN","expires_at":"` + in(time.Hour) + `"}`, "asa_TEST", api.TokenErrAnswer},
		"token too long":     {200, `{"token":"ghs_` + strings.Repeat("T", maxAppTokenLen) + `","expires_at":"` + in(time.Hour) + `"}`, "asa_TEST", api.TokenErrAnswer},
		"answer too long":    {200, `{"token":"ghs_TESTTOKEN","expires_at":"` + in(time.Hour) + `"}` + strings.Repeat(" ", maxTokenAnswer), "asa_TEST", api.TokenErrAnswer},
		"expired":            {200, `{"token":"ghs_TESTTOKEN","expires_at":"` + in(-time.Minute) + `"}`, "asa_TEST", api.TokenErrExpired},
		"no credential":      {200, `{}`, "", api.TokenErrCredential},
	} {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tc.status == 302 {
				w.Header().Set("Location", target.URL)
			}
			w.WriteHeader(tc.status)
			fmt.Fprint(w, tc.body)
		}))
		tok, err := tokenSourceConfig{URL: ts.URL}.fetchToken(t.Context(), tc.credential, nil, func() time.Time { return now })
		ts.Close()
		checkTokenResult(t, name, tok, err, tc.want)
	}
	if redirected {
		t.Error("followed a redirect")
	}
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	tok, err := tokenSourceConfig{URL: gone.URL}.fetchToken(t.Context(), "asa_TEST", nil, time.Now)
	checkTokenResult(t, "nobody there", tok, err, api.TokenErrUnreachable)
}

func checkTokenResult(t *testing.T, name string, tok installationToken, err error, want string) {
	t.Helper()
	if want == "" {
		if err != nil || !strings.HasPrefix(tok.token, "ghs_TEST") {
			t.Errorf("%s: %+v %v", name, tok, err)
		}
		return
	}
	te, ok := err.(*tokenSourceError)
	if !ok || te.code != want || tok.token != "" {
		t.Errorf("%s: %v, want %s", name, err, want)
	}
	if err != nil && (strings.Contains(err.Error(), "TEST") || strings.Contains(err.Error(), "http")) {
		t.Errorf("%s: the error repeats what it was given: %v", name, err)
	}
}

// script writes an executable shell script for a token command.
func script(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "signer")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestTokenCommandAnswers(t *testing.T) {
	good := `{"token":"ghs_TESTTOKEN","expires_at":"` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}`
	for name, tc := range map[string]struct {
		argv []string
		want string
	}{
		// The argument reaches the program as it is: no shell reads it.
		"arguments":     {[]string{script(t, `[ "$1" = '$(id); *' ] && [ $# = 1 ] && echo '`+good+`'`), "$(id); *"}, ""},
		"fails":         {[]string{script(t, `echo '`+good+`'; exit 3`)}, api.TokenErrFailed},
		"no program":    {[]string{filepath.Join(t.TempDir(), "none")}, api.TokenErrFailed},
		"endless":       {[]string{script(t, `while :; do echo '`+good+`'; done`)}, api.TokenErrFailed},
		"prints a word": {[]string{script(t, `echo hello`)}, api.TokenErrAnswer},
	} {
		tok, err := tokenSourceConfig{Command: tc.argv}.fetchToken(t.Context(), "", nil, time.Now)
		checkTokenResult(t, name, tok, err, tc.want)
	}
}

func TestTokenSourceConfigValidate(t *testing.T) {
	for _, tc := range []struct {
		cfg tokenSourceConfig
		ok  bool
	}{
		{tokenSourceConfig{}, true},
		{tokenSourceConfig{Command: []string{"/usr/local/bin/signer", "--x", "y z"}}, true},
		{tokenSourceConfig{URL: "https://signer.example.com/token?app=1"}, true},
		{tokenSourceConfig{URL: "http://127.0.0.1:9000/token"}, true},
		{tokenSourceConfig{Command: []string{"signer"}}, false},
		{tokenSourceConfig{Command: []string{"/bin/x"}, URL: "https://signer.example.com"}, false},
		{tokenSourceConfig{URL: "http://signer.example.com/token"}, false},
		{tokenSourceConfig{URL: "https://user:asa_TESTPASS@signer.example.com/token"}, false},
		{tokenSourceConfig{URL: "file:///etc/token"}, false},
		{tokenSourceConfig{URL: "signer.example.com"}, false},
	} {
		if err := tc.cfg.validate(); (err == nil) != tc.ok || err != nil && strings.Contains(err.Error(), "asa_TEST") {
			t.Errorf("%+v: %v", tc.cfg, err)
		}
	}
}

// Attempts while renewing fails: 1, 2, 4, 8, then every 15 minutes; a token
// that comes with little life left is renewed halfway, not in a loop.
func TestTokenRenewalTimes(t *testing.T) {
	ts := &tokenSource{}
	now := jobTestNow
	for _, want := range []time.Duration{1, 2, 4, 8, 15, 15, 15} {
		ts.failed(now, api.TokenErrFailed)
		if due, at := ts.due(now); due || at.Sub(now) != want*time.Minute {
			t.Fatalf("next attempt in %s, want %d minutes", at.Sub(now), want)
		}
	}
	ts.succeeded(now, installationToken{token: "ghs_TESTTOKEN", expiresAt: now.Add(4 * time.Minute)})
	if _, at := ts.due(now); at.Sub(now) != 2*time.Minute {
		t.Fatalf("renewal in %s", at.Sub(now))
	}
	ts.failed(now, api.TokenErrFailed)
	if _, at := ts.due(now); at.Sub(now) != time.Minute {
		t.Fatal("the wait does not start over after a success")
	}
}

// The App token has its own cap; the login's setting and the login's rules
// never apply to it, and the other way round.
func TestAppTokenLimits(t *testing.T) {
	e, _, _ := appEnv(t, true)
	e.cycle()
	get := func() api.Settings {
		return decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil))
	}
	st := get()
	want := api.GitHubSyncLimits{PollIntervalS: 60, MinPollIntervalS: 1, RequestsPerHour: 4000, DefaultRequestsPerHour: 400, AppRequestsPerHour: 4000, DefaultAppRequestsPerHour: 4000}
	if *st.GitHubSync != want || st.GitHubTokenSource == nil || !st.GitHubTokenSource.InUse {
		t.Fatalf("limits %+v, want %+v; source %+v", *st.GitHubSync, want, st.GitHubTokenSource)
	}
	e.mustStatus(http.StatusBadRequest, "PATCH", "/api/ui/settings", map[string]any{"github_app_requests_per_hour": 59})
	e.mustStatus(http.StatusBadRequest, "PATCH", "/api/ui/settings", map[string]any{"github_app_requests_per_hour": 15001})
	e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", map[string]any{"github_app_requests_per_hour": 9000, "github_requests_per_hour": 300})
	st = get()
	want.RequestsPerHour, want.AppRequestsPerHour = 9000, 9000
	if *st.GitHubSync != want || st.GitHubAppRequestsPerHour != 9000 || st.GitHubRequestsPerHour != 300 {
		t.Fatalf("limits %+v, want %+v", *st.GitHubSync, want)
	}
	if s := e.cycle(); s.RequestsPerHour != 9000 || s.PollIntervalS != 60 {
		t.Fatalf("status %+v", s)
	}
	// A PUT that leaves the field out keeps it.
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", map[string]any{"watched_repos": []string{"acme/web"}, "backfill_hours": 72})
	if st = get(); st.GitHubAppRequestsPerHour != 9000 {
		t.Fatalf("a PUT without the cap set it to %d", st.GitHubAppRequestsPerHour)
	}
}
