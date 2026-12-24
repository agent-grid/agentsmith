//go:build !windows

package server

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// These tests change the token source with the CLI while a server runs, and
// look at what each signer was sent. They use nothing of how it is stored.

// recordingSigner gives a token to anybody and keeps the credentials it got.
type recordingSigner struct {
	*httptest.Server
	mu  sync.Mutex
	got []string
}

func newRecordingSigner(t *testing.T, now func() time.Time) *recordingSigner {
	s := &recordingSigner{}
	s.Server = testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.got = append(s.got, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		fmt.Fprintf(w, `{"token":"ghs_TESTTOKEN","expires_at":%q}`, now().Add(time.Hour).UTC().Format(time.RFC3339))
	}))
	t.Cleanup(s.Close)
	return s
}

// sent returns the credentials sent to the signer since the last call.
func (s *recordingSigner) sent() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	got := s.got
	s.got = nil
	return got
}

const credentialA, credentialB = "asa_TESTCREDENTIALA", "asa_TESTCREDENTIALB"

type switchEnv struct {
	*testEnv
	github *httptest.Server
	a, b   *recordingSigner
}

// newSwitchEnv is a server that has polled once with a token of signer a.
func newSwitchEnv(t *testing.T) *switchEnv {
	t.Helper()
	e := &switchEnv{}
	now := func() time.Time { return e.now() }
	e.a, e.b = newRecordingSigner(t, now), newRecordingSigner(t, now)
	e.github = testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/installation/repositories":
			fmt.Fprint(w, `{"total_count":1,"repositories":[]}`)
		case "/repos/acme/web":
			fmt.Fprint(w, `{"default_branch":"main"}`)
		case "/repos/acme/web/actions/runs":
			fmt.Fprint(w, `{"total_count":0,"workflow_runs":[]}`)
		case "/repos/acme/web/actions/runners":
			fmt.Fprint(w, `{"total_count":0,"runners":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(e.github.Close)
	e.testEnv = newTestEnvWith(t, nil)
	e.freeze()
	if err := saveConfig(e.srv.Cfg); err != nil {
		t.Fatal(err)
	}
	if err := e.st.PutSetting(t.Context(), store.SettingWatchedRepos, []string{"acme/web"}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.PutSecret(t.Context(), store.SecretGitHubToken, testLoginToken); err != nil {
		t.Fatal(err)
	}
	if err := e.source(nil, credentialA, "set", "--url", e.a.URL); err != nil {
		t.Fatal(err)
	}
	e.restart()
	e.a.sent()
	if src := e.cycle().TokenSource; src == nil || !src.InUse || src.Error != "" {
		t.Fatalf("token source %+v", src)
	}
	if got := e.a.sent(); !slices.Equal(got, []string{credentialA}) {
		t.Fatalf("the signer got %v", got)
	}
	return e
}

// source runs `server github token-source` beside the running server.
func (e *switchEnv) source(adjust func(*testCLI), stdin string, args ...string) error {
	c := newTestCLI(stdin)
	c.githubBase = e.github.URL
	if adjust != nil {
		adjust(c)
	}
	return c.main(append([]string{"github", "token-source", args[0], "--data-dir", e.srv.Cfg.DataDir}, args[1:]...))
}

// restart is a new server on the same data dir.
func (e *switchEnv) restart() {
	e.t.Helper()
	cfg, err := loadConfig(e.srv.Cfg.DataDir)
	if err != nil {
		e.t.Fatal(err)
	}
	srv, err := New(cfg, e.st, e.srv.Log)
	if err != nil {
		e.t.Fatal(err)
	}
	srv.Now, srv.jobs.githubBase = e.now, e.github.URL
	e.srv = srv
}

func (e *switchEnv) renewalDue() { e.advance(56 * time.Minute) }

// The running server keeps its old URL until it restarts, and the new URL's
// credential never goes there: it stops asking, and says a restart is needed.
func TestTokenSourceSetURLWhileRunning(t *testing.T) {
	e := newSwitchEnv(t)
	if err := e.source(nil, credentialB, "set", "--url", e.b.URL); err != nil {
		t.Fatal(err)
	}
	if got := e.b.sent(); !slices.Equal(got, []string{credentialB}) {
		t.Fatalf("set sent the new URL %v", got)
	}
	e.renewalDue()
	st := e.cycle()
	if got := e.a.sent(); len(got) != 0 {
		t.Fatalf("the old URL was sent %v", got)
	}
	if src := st.TokenSource; !src.InUse || src.Error != "restart_needed" || src.FailingSince == nil || src.NextAttemptAt != nil {
		t.Fatalf("token source %+v", src)
	}
	// Its last token expires: the login polls, still without a call.
	e.advance(5 * time.Minute)
	if st = e.cycle(); st.Source != api.SourcePollToken || st.TokenSource.Error != "restart_needed" {
		t.Fatalf("status %+v token source %+v", st, st.TokenSource)
	}
	if a, b := e.a.sent(), e.b.sent(); len(a)+len(b) != 0 {
		t.Fatalf("sent %v to the old URL and %v to the new one", a, b)
	}
	e.restart()
	if st = e.cycle(); st.Source != api.SourceAppToken || st.TokenSource.Error != "" {
		t.Fatalf("after the restart: %+v %+v", st, st.TokenSource)
	}
	if a, b := e.a.sent(), e.b.sent(); len(a) != 0 || !slices.Equal(b, []string{credentialB}) {
		t.Fatalf("after the restart: sent %v to the old URL and %v to the new one", a, b)
	}
}

// A set that fails at either write changes nothing: the server goes on with the
// old URL and the old credential, now and after a restart.
func TestTokenSourceSetFails(t *testing.T) {
	for name, tc := range map[string]struct {
		adjust  func(*testCLI)
		trigger string
	}{
		"writing server.json": {adjust: func(c *testCLI) {
			c.writeConfig = func(Config) error { return errors.New("injected config failure") }
		}},
		"storing the credential": {trigger: `CREATE TRIGGER no_secret BEFORE INSERT ON secrets BEGIN SELECT RAISE(ABORT, 'injected'); END`},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSwitchEnv(t)
			before, err := os.ReadFile(configPath(e.srv.Cfg.DataDir))
			if err != nil {
				t.Fatal(err)
			}
			if tc.trigger != "" {
				if _, err := e.st.DB.Exec(tc.trigger); err != nil {
					t.Fatal(err)
				}
			}
			if err := e.source(tc.adjust, credentialB, "set", "--url", e.b.URL); err == nil || !strings.Contains(err.Error(), "nothing was changed") {
				t.Fatalf("set: %v", err)
			}
			if after, err := os.ReadFile(configPath(e.srv.Cfg.DataDir)); err != nil || string(after) != string(before) {
				t.Fatalf("server.json changed (%v):\n%s", err, after)
			}
			e.b.sent()
			for _, when := range []string{"running", "restarted"} {
				e.renewalDue()
				if src := e.cycle().TokenSource; !src.InUse || src.Error != "" {
					t.Fatalf("%s: token source %+v", when, src)
				}
				if a, b := e.a.sent(), e.b.sent(); !slices.Equal(a, []string{credentialA}) || len(b) != 0 {
					t.Fatalf("%s: sent %v to the old URL and %v to the new one", when, a, b)
				}
				e.restart()
			}
		})
	}
}

// A command in place of the URL, and no source at all: the server that still
// runs with the URL does not call it any more.
func TestTokenSourceURLRemovedWhileRunning(t *testing.T) {
	for name, tc := range map[string]struct {
		args  func(t *testing.T, e *switchEnv) []string
		after string // what polls after the restart
	}{
		"a command": {func(t *testing.T, e *switchEnv) []string {
			return []string{"set", "--", script(t, fmt.Sprintf(`echo '{"token":"ghs_TESTTOKEN","expires_at":"%s"}'`, e.now().Add(5*time.Hour).UTC().Format(time.RFC3339)))}
		}, api.SourceAppToken},
		"clear": {func(*testing.T, *switchEnv) []string { return []string{"clear"} }, api.SourcePollToken},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSwitchEnv(t)
			if err := e.source(nil, "", tc.args(t, e)...); err != nil {
				t.Fatal(err)
			}
			e.renewalDue()
			if src := e.cycle().TokenSource; !src.InUse || src.Error != "restart_needed" {
				t.Fatalf("token source %+v", src)
			}
			e.restart()
			if st := e.cycle(); st.Source != tc.after || st.TokenSource != nil && st.TokenSource.Error != "" {
				t.Fatalf("after the restart: %+v %+v", st, st.TokenSource)
			}
			if got := e.a.sent(); len(got) != 0 {
				t.Fatalf("the URL that was removed got %v", got)
			}
		})
	}
}

// The other way round, a command is not run any more once a URL replaced it.
func TestTokenSourceCommandReplacedWhileRunning(t *testing.T) {
	e := newSwitchEnv(t)
	ran := t.TempDir() + "/ran"
	program := script(t, fmt.Sprintf(`echo x >> %s; echo '{"token":"ghs_TESTTOKEN","expires_at":"%s"}'`, ran, e.now().Add(time.Hour).UTC().Format(time.RFC3339)))
	if err := e.source(nil, "", "set", "--", program); err != nil {
		t.Fatal(err)
	}
	e.restart()
	e.cycle()
	if err := e.source(nil, credentialB, "set", "--url", e.b.URL); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(ran); err != nil {
		t.Fatal(err)
	}
	e.renewalDue()
	if src := e.cycle().TokenSource; src.Error != "restart_needed" {
		t.Fatalf("token source %+v", src)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Fatal("the replaced command was run")
	}
}

// A new credential for the same URL needs no restart, and going back to the
// URL the server runs with ends the "restart needed" state.
func TestTokenSourceCredentialRotated(t *testing.T) {
	e := newSwitchEnv(t)
	if err := e.source(nil, credentialB, "set", "--url", e.a.URL); err != nil {
		t.Fatal(err)
	}
	e.a.sent()
	e.renewalDue()
	if src := e.cycle().TokenSource; src.Error != "" {
		t.Fatalf("token source %+v", src)
	}
	if got := e.a.sent(); !slices.Equal(got, []string{credentialB}) {
		t.Fatalf("the signer got %v", got)
	}
	if err := e.source(nil, credentialB, "set", "--url", e.b.URL); err != nil {
		t.Fatal(err)
	}
	if src := e.cycle().TokenSource; src.Error != "restart_needed" {
		t.Fatalf("token source %+v", src)
	}
	if err := e.source(nil, credentialA, "set", "--url", e.a.URL); err != nil {
		t.Fatal(err)
	}
	e.a.sent()
	e.renewalDue()
	if src := e.cycle().TokenSource; !src.InUse || src.Error != "" {
		t.Fatalf("token source %+v", src)
	}
	if got := e.a.sent(); !slices.Equal(got, []string{credentialA}) {
		t.Fatalf("the signer got %v", got)
	}
}

// server.json names a URL and the stored credential is another URL's (the file
// was edited, or a set was cut off between its two writes): it goes nowhere.
func TestTokenSourceCredentialOfAnotherURL(t *testing.T) {
	e := newSwitchEnv(t)
	cfg, err := loadConfig(e.srv.Cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.GitHubTokenURL = e.b.URL
	if err := saveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	e.restart()
	if st := e.cycle(); st.Source != api.SourcePollToken || st.TokenSource.Error != api.TokenErrCredential {
		t.Fatalf("status %+v token source %+v", st, st.TokenSource)
	}
	if err := e.source(nil, "", "check"); err == nil {
		t.Fatal("check passes")
	}
	if got := e.b.sent(); len(got) != 0 {
		t.Fatalf("the URL got %v", got)
	}
}
