//go:build !windows

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/platform"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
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
	used   map[string]int  // requests to the repo API by token
	hidden map[string]bool // repos the App is not installed on
	left   int             // what GitHub says remains of the hour
	signer *httptest.Server
	github *httptest.Server
}

func newAppFake(t *testing.T, now func() time.Time) *appFake {
	f := &appFake{t: t, now: now, valid: map[string]bool{testLoginToken: true}, used: map[string]int{}, hidden: map[string]bool{}, left: 4500}
	f.signer = testutil.NewServer(t, http.HandlerFunc(f.sign))
	f.github = testutil.NewServer(t, http.HandlerFunc(f.api))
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
	w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(f.left))
	w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(f.now().Add(time.Hour).Unix(), 10))
	switch p := r.URL.Path; {
	case p == "/installation/repositories":
		fmt.Fprint(w, `{"total_count":3,"repositories":[]}`)
		return
	case strings.HasPrefix(tok, "ghs_") && f.hidden[strings.Join(strings.SplitN(p, "/", 5)[2:4], "/")]:
		http.NotFound(w, r)
		return
	case p == "/repos/acme/web", p == "/repos/acme/api":
		testJSON(f.t, w, github.Repo{DefaultBranch: "main"})
	case strings.HasSuffix(p, "/actions/runs"):
		fmt.Fprint(w, `{"total_count":0,"workflow_runs":[]}`)
	case strings.HasSuffix(p, "/actions/runners"):
		fmt.Fprint(w, `{"total_count":0,"runners":[]}`)
	default:
		http.NotFound(w, r)
	}
	f.used[tok]++
}

// hide takes repos out of the App's installation; the rest are in it.
func (f *appFake) hide(repos ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	clear(f.hidden)
	for _, repo := range repos {
		f.hidden[repo] = true
	}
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
	e = newTestEnvWith(t, func(c *Config) { c.GitHubTokenURL = f.signer.URL })
	e.freeze()
	logs := e.captureLogs()
	e.srv.jobs.githubBase = f.github.URL
	ctx := t.Context()
	if err := e.st.PutSetting(ctx, store.SettingWatchedRepos, []string{"acme/web"}); err != nil {
		t.Fatal(err)
	}
	record, err := json.Marshal(tokenURLCredential{URL: e.srv.Cfg.GitHubTokenURL, Credential: testSignerCredential})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.PutSecret(ctx, store.SecretGitHubTokenURL, string(record)); err != nil {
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

	// The signer works again: found by the token loop, which then wakes the poller.
	f.set(nil)
	e.advance(tokenRetryMax)
	loop, stop := context.WithCancel(t.Context())
	ended := make(chan struct{})
	go func() { defer close(ended); e.srv.tokenLoop(loop) }()
	defer func() { stop(); <-ended }() // also when a check stops the test
	select {
	case <-e.srv.jobs.wake:
	case <-time.After(30 * time.Second):
		t.Error("the poller is not woken for the new token")
	}
	stop()
	<-ended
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
	for _, secret := range []string{"TESTINSTALLATION", testSignerCredential, "TESTSIGNERBODY", f.signer.Listener.Addr().String()} {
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
	if st.Configured || st.Source != "" || st.LastError == "" || st.TokenSource.InUse || st.TokenSource.Fallback != api.SourceNone {
		t.Fatalf("status %+v token source %+v", st, st.TokenSource)
	}
	if stored, err := e.st.JobGitHubStatus(t.Context()); err != nil || stored.Configured || stored.Source != "" {
		t.Fatalf("stored status %+v %v", stored, err)
	}
	if repos := e.srv.tokens.repos; repos != "" {
		t.Fatalf("%q counts as checked, and GitHub was never asked", repos)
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

// Four requests at once whose App token GitHub refuses: it is renewed once, and
// all four go on with the new one, not with the login.
func TestAppTokenRefusedForSeveralAtOnce(t *testing.T) {
	e, f, _ := appEnv(t, true)
	e.srv.renewAppToken(t.Context())
	e.advance(2 * time.Minute) // not just fetched
	f.revoke(testAppToken(1))
	_, old, _ := e.srv.tokens.current(e.now())
	auth := appTokenAuth{s: e.srv}
	errs := make([]error, 4)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() { errs[i] = auth.Unauthorized(t.Context(), old) })
	}
	wg.Wait()
	token, _, ok := e.srv.tokens.current(e.now())
	if err := errors.Join(errs...); err != nil || !ok || token != testAppToken(2) || f.made != 2 {
		t.Fatalf("%v; %d tokens made", err, f.made)
	}
	// One that is about to send its next request finds the token refused and not
	// renewed yet: it waits too.
	e.advance(2 * time.Minute)
	_, old, _ = e.srv.tokens.current(e.now())
	e.srv.tokens.drop(old, e.now())
	if token, _, err := auth.Token(t.Context()); err != nil || token != testAppToken(3) {
		t.Fatalf("while it is renewed: %v; %d tokens made", err, f.made)
	}
}

func TestTokenURLAnswers(t *testing.T) {
	now := jobTestNow
	in := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }
	redirected := false
	target := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirected = true }))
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
		"no token":           {200, `{"token":"ghs_","expires_at":"` + in(time.Hour) + `"}`, "asa_TEST", api.TokenErrAnswer},
		"token too long":     {200, `{"token":"ghs_` + strings.Repeat("T", maxAppTokenLen) + `","expires_at":"` + in(time.Hour) + `"}`, "asa_TEST", api.TokenErrAnswer},
		"answer too long":    {200, `{"token":"ghs_TESTTOKEN","expires_at":"` + in(time.Hour) + `"}` + strings.Repeat(" ", maxTokenAnswer), "asa_TEST", api.TokenErrAnswer},
		"expired":            {200, `{"token":"ghs_TESTTOKEN","expires_at":"` + in(-time.Minute) + `"}`, "asa_TEST", api.TokenErrExpired},
		"no credential":      {200, `{}`, "", api.TokenErrCredential},
	} {
		ts := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	tok, err := tokenSourceConfig{URL: "http://" + testutil.RefusedAddr(t)}.fetchToken(t.Context(), "asa_TEST", nil, time.Now)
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
		"endless":       {[]string{script(t, `while :; do echo '`+good+`'; done`)}, api.TokenErrAnswer},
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

// A token that GitHub refuses within a minute of its renewal is not renewed at
// once: the refusal is known with the drop, so a request beside it can't renew
// it in between. An older one is due at once.
func TestARefusedTokenIsDroppedWithItsReason(t *testing.T) {
	for age, wait := range map[time.Duration]time.Duration{30 * time.Second: time.Minute, 2 * time.Minute: 0} {
		ts := &tokenSource{}
		ts.succeeded(jobTestNow, installationToken{token: "ghs_TESTTOKEN", expiresAt: jobTestNow.Add(time.Hour)})
		_, version, _ := ts.current(jobTestNow)
		now := jobTestNow.Add(age)
		dropped, fresh := ts.drop(version, now)
		if in := ts.next().Sub(now); !dropped || fresh != (wait > 0) || in != wait || ts.due(now, "") != (wait == 0) {
			t.Errorf("%s old: dropped %v, fresh %v, next attempt in %s, want %s", age, dropped, fresh, in, wait)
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
		if in := ts.next().Sub(now); ts.due(now, "") || in != want*time.Minute {
			t.Fatalf("next attempt in %s, want %d minutes", in, want)
		}
	}
	ts.succeeded(now, installationToken{token: "ghs_TESTTOKEN", expiresAt: now.Add(4 * time.Minute)})
	if in := ts.next().Sub(now); in != 2*time.Minute {
		t.Fatalf("renewal in %s", in)
	}
	ts.failed(now, api.TokenErrFailed)
	if ts.next().Sub(now) != time.Minute {
		t.Fatal("the wait does not start over after a success")
	}
	// A changed source is looked at again once a minute, not in a loop.
	if !ts.setChanged(now, true) || ts.setChanged(now, true) || ts.next().Sub(now) != time.Minute {
		t.Fatal("a changed source")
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
	want := api.GitHubSyncLimits{PollIntervalS: 60, MinPollIntervalS: 1, RequestsPerHour: 4000, DefaultRequestsPerHour: 400, AppRequestsPerHour: 4000, DefaultAppRequestsPerHour: 4000, QueueIntervalS: 60, DefaultQueueIntervalS: 60}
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

// The App token takes over from the login: the fast queue read goes from every
// 120 s to every 60 s and its cap from 400 to 3,000 (the full sync's to 4,000), with nothing restarted
// or set, and the next read uses the token.
func TestQueueIntervalFollowsTheCredential(t *testing.T) {
	e, f, _ := appEnv(t, true)
	f.set(signerDown)
	check := func(source, token string, interval time.Duration, limit, queueLimit int) {
		t.Helper()
		e.cycle()
		f.usedNow()
		delay, err := e.srv.queueCycle(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		cred, err := e.srv.pollingCredential(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		hourly, err := e.srv.hourlyLimit(t.Context(), cred)
		if err != nil {
			t.Fatal(err)
		}
		gh, err := e.st.JobGitHubStatus(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if cred.Source != source || delay != interval || hourly != limit || cred.queueLimit(hourly) != queueLimit || e.srv.queueInterval(t.Context()) != interval ||
			gh.Queue.IntervalS != int(interval.Seconds()) || gh.Queue.Failed || gh.Queue.PauseReason != "" || !slices.Equal(f.usedNow(), []string{token}) {
			t.Fatalf("%s: every %s, %d an hour, %+v", cred.Source, delay, hourly, gh.Queue)
		}
	}
	check(api.SourcePollToken, testLoginToken, 2*time.Minute, 400, 400)
	f.set(nil)
	e.advance(tokenRetryMax)
	check(api.SourceAppToken, testAppToken(1), time.Minute, 4000, 3000)
}

// The App token has a row and caps of its own. The count changes to the login's
// with a fallback, at once, and is absent when neither can be used.
func TestRequestsUsedFollowsTheCredential(t *testing.T) {
	e, f, _ := appEnv(t, true)
	if err := e.st.PutSetting(t.Context(), store.SettingGitHubAppRequestsPerHour, 3500); err != nil {
		t.Fatal(err)
	}
	e.cycle()
	check := func(when, source string, all *api.GitHubRequests) {
		t.Helper()
		minute := e.now().Truncate(time.Minute).Unix()
		for key, n := range map[string][2]int{budgetKey(testLoginToken): {7, 3}, e.srv.tokens.key: {11, 5}} {
			if err := e.srv.editGitHubBudget(t.Context(), key, func(b *githubBudget) error {
				b.Minutes, b.FastMinutes = map[int64]int{minute: n[0]}, map[int64]int{minute: n[1]}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		status, err := e.srv.githubStatus(t.Context())
		if err != nil || status.Source != source || !reflect.DeepEqual(status.RequestsUsed, all) {
			t.Errorf("%s: overview %q %+v, %v, want %+v", when, status.Source, status.RequestsUsed, err, all)
		}
		settings, err := e.srv.githubSync(t.Context())
		if err != nil || !reflect.DeepEqual(settings.RequestsUsed, all) {
			t.Errorf("%s: settings %+v, %v, want %+v", when, settings.RequestsUsed, err, all)
		}
		gh := toolResult(t, e, "fleet_summary")["github"].(map[string]any)
		var used *api.GitHubRequests
		if raw, ok := gh["requests_used"]; ok {
			b, _ := json.Marshal(raw)
			if err := json.Unmarshal(b, &used); err != nil {
				t.Fatal(err)
			}
		}
		credential, _ := gh["credential"].(string)
		if credential != source || gh["configured"] != (all != nil) || !reflect.DeepEqual(used, all) {
			t.Errorf("%s: MCP %v, want %q %+v", when, gh, source, all)
		}
	}
	check("App token", api.SourceAppToken, &api.GitHubRequests{Sync: 11, SyncCap: 3500, Queue: 5, QueueCap: 3000})
	f.set(signerDown)
	e.advance(2 * time.Hour) // the App token expires
	check("fallback", api.SourcePollToken, &api.GitHubRequests{Sync: 7, SyncCap: 400, Queue: 3, QueueCap: 400})
	if err := e.st.DeleteSecret(t.Context(), store.SecretGitHubToken); err != nil {
		t.Fatal(err)
	}
	check("no login either", "", nil)
}

// childPID reads the PID a script wrote with `echo $!`.
func childPID(t *testing.T, file string) int {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return pid
}

// A token command past the cap or the time limit is killed with what it started.
func TestTokenCommandKilledWithItsGroup(t *testing.T) {
	line := strings.Repeat("x", 1000)
	for name, tc := range map[string]struct {
		body, want string
		limit      time.Duration
	}{
		"past the cap":                 {`while :; do echo ` + line + `; done`, api.TokenErrAnswer, time.Minute},
		"past the cap, still running":  {`trap '' PIPE; while :; do echo ` + line + ` 2>/dev/null; done`, api.TokenErrAnswer, time.Minute},
		"past the cap, then it sleeps": {`head -c 100000 /dev/zero; sleep 300`, api.TokenErrAnswer, time.Minute},
		"past the time":                {`sleep 300`, api.TokenErrTimeout, 2 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "pid")
			program := script(t, `sleep 300 >/dev/null 2>&1 & echo $! > '`+pidFile+`'; `+tc.body)
			ctx, cancel := context.WithTimeout(t.Context(), tc.limit)
			defer cancel()
			start := time.Now()
			tok, err := tokenSourceConfig{Command: []string{program}}.fetchToken(ctx, "", nil, time.Now)
			checkTokenResult(t, name, tok, err, tc.want)
			if took := time.Since(start); took > tokenSourceTimeout/2 {
				t.Errorf("took %s: only the time limit ended it", took)
			}
			pid := childPID(t, pidFile)
			for wait := time.Now().Add(10 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(20 * time.Millisecond) {
				if time.Now().After(wait) {
					t.Fatal("the command's child still runs")
				}
			}
		})
	}
}

// Once a command was waited for, its PID is free for another process: its
// group is never signalled any more. The child left in it shows that.
func TestTokenCommandGroupNotSignalledAfterWait(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	cmd := exec.Command(script(t, `sleep 300 >/dev/null 2>&1 & echo $! > '`+pidFile+`'`))
	if err := platform.NewProcessGroup(cmd); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	pid := childPID(t, pidFile)
	if err := killGroup(cmd); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("killGroup: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("the group was signalled: its child is gone (%v)", err)
	}
}

// A token command gets the documented variables and none of the server's others.
func TestTokenCommandEnvironment(t *testing.T) {
	t.Setenv("AGENTSMITH_TEST_SECRET", "asa_TESTENVIRONMENT")
	t.Setenv("HTTPS_PROXY", "http://proxy.example.com:3128")
	t.Setenv("LC_TIME", "C")
	out := filepath.Join(t.TempDir(), "env")
	tokenSourceConfig{Command: []string{script(t, `/usr/bin/env > '`+out+`'`)}}.fetchToken(t.Context(), "", nil, time.Now)
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	env := string(raw)
	if strings.Contains(env, "asa_TESTENVIRONMENT") || !strings.Contains(env, "HTTPS_PROXY=http://proxy.example.com:3128") ||
		!strings.Contains(env, "LC_TIME=C") || !strings.Contains(env, "PATH=") {
		t.Fatalf("the command's environment:\n%s", env)
	}
}

// An App that is installed on no watched repository never looks like a sync
// that works: its token is not used, the login polls, and the reason is shown.
func TestAppNotInstalledOnWatchedRepos(t *testing.T) {
	e, f, _ := appEnv(t, true)
	f.hide("acme/web")
	st := e.cycle()
	if got := f.usedNow(); !slices.Equal(got, []string{testLoginToken}) {
		t.Fatalf("polled with %v", got)
	}
	src := st.TokenSource
	if st.Source != api.SourcePollToken || st.LastError != "" || src.InUse || src.Error != api.TokenErrNotInstalled || src.NextAttemptAt == nil {
		t.Fatalf("status %+v token source %+v", st, src)
	}
	it := e.attentionItem(mcp.KindGitHubTokenSource)
	if it == nil || it.Evidence.TokenError != api.TokenErrNotInstalled || !strings.Contains(it.Summary, "not been installed on any watched repository") || !strings.Contains(it.Summary, "Until it is the GitHub login polls.") {
		t.Fatalf("attention %+v", it)
	}
	// No new token before the next attempt.
	e.cycle()
	if f.made != 1 {
		t.Fatalf("%d tokens asked for", f.made)
	}
	// Another watch list counts at once.
	if err := e.st.PutSetting(t.Context(), store.SettingWatchedRepos, []string{"acme/web", "acme/api"}); err != nil {
		t.Fatal(err)
	}
	f.usedNow()
	st = e.cycle()
	if got := f.usedNow(); !slices.Equal(got, []string{testAppToken(2)}) {
		t.Fatalf("polled with %v", got)
	}
	// The App covers one of the two: it polls, and the other one's 404 shows.
	if st.Source != api.SourceAppToken || st.TokenSource.Error != "" || !strings.Contains(st.LastError, "acme/web") {
		t.Fatalf("status %+v token source %+v", st, st.TokenSource)
	}

	// It is taken off both while its token is in use.
	f.hide("acme/web", "acme/api")
	e.advance(2 * time.Minute)
	e.cycle()
	e.advance(2 * time.Minute)
	f.usedNow()
	st = e.cycle()
	if got := f.usedNow(); !slices.Equal(got, []string{testLoginToken}) || st.Source != api.SourcePollToken || st.TokenSource.Error != api.TokenErrNotInstalled {
		t.Fatalf("polled with %v: %+v %+v", got, st, st.TokenSource)
	}
	// And put back: "Try again now" finds it.
	f.hide()
	e.mustStatus(http.StatusAccepted, "POST", "/api/ui/github/sync", struct{}{})
	if st = e.cycle(); st.Source != api.SourceAppToken || st.TokenSource.Error != "" || st.LastError != "" {
		t.Fatalf("status %+v token source %+v", st, st.TokenSource)
	}
}

// The same without a login: nothing polls, and every surface says so.
func TestAppNotInstalledWithoutLogin(t *testing.T) {
	e, f, _ := appEnv(t, false)
	f.hide("acme/web")
	if st := e.cycle(); st.Configured || st.LastSuccessAt != nil || st.LastError == "" || st.TokenSource.Error != api.TokenErrNotInstalled || st.TokenSource.Fallback != api.SourceNone {
		t.Fatalf("status %+v token source %+v", st, st.TokenSource)
	}
	if it := e.attentionItem(mcp.KindGitHubTokenSource); it == nil || it.Severity != mcp.SeverityCritical {
		t.Fatalf("attention %+v", it)
	}
	if gh := structured(t, callTool(t, e.srv, "fleet_summary", nil))["github"].(map[string]any); gh["configured"] != false || gh["ok"] != false || gh["credential"] != nil {
		t.Fatalf("fleet_summary github: %v", gh)
	}
}

// "Try again now" is about the token source: it works while the login needs
// reconnecting, and until then MCP says nothing is configured that can poll.
func TestAppTokenRetryWithLoginToReconnect(t *testing.T) {
	e, f, _ := appEnv(t, false)
	if err := e.st.PutSecret(t.Context(), store.SecretGitHubApp, `{"connection_id":"c_test","client_id":"","user_id":1,"broken":"refresh_rejected"}`); err != nil {
		t.Fatal(err)
	}
	if cred, err := e.srv.loginCredential(t.Context()); err != nil || cred.Source != api.SourceApp || cred.Problem == nil {
		t.Fatalf("login %+v %v", cred, err)
	}
	f.set(signerDown)
	e.cycle()
	if gh := structured(t, callTool(t, e.srv, "fleet_summary", nil))["github"].(map[string]any); gh["configured"] != false {
		t.Fatalf("fleet_summary github: %v", gh)
	}
	f.set(nil)
	if l := decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil)).GitHubSync; l.RequestsPerHour != hourlyGitHubRequestsApp {
		t.Fatalf("limits %+v", l)
	}
	sync := func() api.GitHubSync {
		return decode[api.GitHubSync](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/github/sync", nil))
	}
	if s := sync(); s.Configured || s.RetryPending || !s.Stale {
		t.Fatalf("before: %+v", s)
	}
	e.mustStatus(http.StatusAccepted, "POST", "/api/ui/github/sync", struct{}{})
	if s := sync(); !s.RetryPending || s.TokenSource.NextAttemptAt != nil {
		t.Fatalf("while it is pending: %+v token source %+v", s, s.TokenSource)
	}
	if st := e.cycle(); st.Source != api.SourceAppToken || !st.TokenSource.InUse {
		t.Fatalf("status %+v token source %+v", st, st.TokenSource)
	}
	if s := sync(); !s.Configured || s.RetryPending {
		t.Fatalf("after: %+v", s)
	}
	if gh := structured(t, callTool(t, e.srv, "fleet_summary", nil))["github"].(map[string]any); gh["configured"] != true || gh["credential"] != api.SourceAppToken {
		t.Fatalf("fleet_summary github: %v", gh)
	}
}

// A manual retry that comes while the signer is being asked is not lost: its
// wake stays, the signer is asked again, and the retry ends.
func TestAppTokenRetryDuringRenewal(t *testing.T) {
	e, f, _ := appEnv(t, true)
	sync := func() api.GitHubSync {
		return decode[api.GitHubSync](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/github/sync", nil))
	}
	f.set(func(w http.ResponseWriter) bool {
		e.mustStatus(http.StatusAccepted, "POST", "/api/ui/github/sync", struct{}{})
		return signerDown(w)
	})
	e.cycle()
	if s := sync(); !s.RetryPending || s.TokenSource.Error != api.TokenErrFailed || s.TokenSource.NextAttemptAt != nil {
		t.Fatalf("retry pending %v, token source %+v", s.RetryPending, s.TokenSource)
	}
	if !e.woken() {
		t.Fatal("the retry's wake is gone")
	}
	f.set(nil)
	if st := e.cycle(); st.Source != api.SourceAppToken {
		t.Fatalf("status %+v token source %+v", st, st.TokenSource)
	}
	if s := sync(); s.RetryPending || e.woken() {
		t.Fatalf("the retry does not end: %+v", s)
	}
}

// A token is checked as long as the App still polls, also with less left than
// what a login's requests leave to its owner.
func TestAppTokenCheckedBelowLoginReserve(t *testing.T) {
	e, f, _ := appEnv(t, true)
	f.left = 500
	e.cycle()
	f.set(func(w http.ResponseWriter) bool {
		fmt.Fprintf(w, `{"token":"ghs_TESTREFUSED","expires_at":%q}`, e.now().Add(time.Hour).Format(time.RFC3339))
		return true
	})
	e.advance(55 * time.Minute)
	if src := e.cycle().TokenSource; !src.InUse || src.Error != api.TokenErrRefused {
		t.Fatalf("token source %+v", src)
	}
}

// GitHub's tokens live an hour: a later expires_at does not put off renewal.
func TestTokenExpiryIsCapped(t *testing.T) {
	now := jobTestNow
	tok, err := parseTokenAnswer([]byte(`{"token":"ghs_TESTTOKEN","expires_at":"2099-01-01T00:00:00Z"}`), now)
	if err != nil || !tok.expiresAt.Equal(now.Add(tokenMaxLife)) {
		t.Fatalf("expires %s, %v", tok.expiresAt, err)
	}
}

// A database that cannot be read is not a credential that is not there.
func TestTokenCredentialUnreadable(t *testing.T) {
	e, _, _ := appEnv(t, true)
	if _, err := e.st.DB.Exec(`DROP TABLE secrets`); err != nil {
		t.Fatal(err)
	}
	_, err := e.srv.fetchAppToken(t.Context(), nil)
	var te *tokenSourceError
	if !errors.As(err, &te) || te.code != api.TokenErrFailed {
		t.Fatal(err)
	}
}
