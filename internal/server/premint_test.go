package server

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

const oneTimeToken = "github_pat_TESTONETIME0000000000"

// A one-time runner token (SPEC §4): used once, at join-token creation, to
// mint the registration token; never stored unless remembered; never in a
// response or a log; enroll uses the minted token without a second mint.
func TestOneTimeRunnerToken(t *testing.T) {
	e := newTestEnv(t)
	logs := e.captureLogs()
	e.login()
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", validSettings())
	var mints atomic.Int32
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/repos/acme/web/actions/runners/registration-token" &&
			r.Header.Get("Authorization") == "Bearer "+oneTimeToken {
			mints.Add(1)
			testJSON(t, w, github.Registration{Token: "asa_TESTPREMINTED", Expires: e.now().Add(time.Hour)})
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(fake.Close)
	e.srv.jobs.githubBase = fake.URL
	ctx := context.Background()

	// A token GitHub refuses: 400, nothing created, nothing stored.
	resp, body := e.do("POST", "/api/ui/join-tokens", api.JoinTokenRequest{Runner: &api.RunnerSpec{Repo: "acme/web"}, RunnerToken: "github_pat_TESTWRONG000000000"})
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "Administration: write") {
		t.Fatalf("refused token: %d %s", resp.StatusCode, body)
	}

	raw := e.mustStatus(http.StatusOK, "POST", "/api/ui/join-tokens", api.JoinTokenRequest{Runner: &api.RunnerSpec{Repo: "acme/web"}, RunnerToken: oneTimeToken})
	jt := decode[api.JoinTokenResponse](t, raw)
	if mints.Load() != 1 || strings.Contains(string(raw), oneTimeToken) {
		t.Fatalf("mints %d, response %s", mints.Load(), raw)
	}
	if _, found, _ := e.st.GetSecret(ctx, store.SecretGitHubProvisionToken); found {
		t.Fatal("a one-time token was stored without Remember")
	}
	// Enroll uses the pre-minted registration token: no second mint.
	er := decode[api.EnrollResponse](t, e.mustStatus(http.StatusOK, "POST", "/api/agent/v1/enroll", api.EnrollRequest{JoinToken: jt.Token, Host: testHost("build-1")}, withoutHeader("Origin")))
	if er.Provision == nil || er.Provision.RegistrationToken != "asa_TESTPREMINTED" || mints.Load() != 1 {
		t.Fatalf("enroll: %+v, mints %d", er.Provision, mints.Load())
	}

	// Remember for next time: stored as the provision token.
	e.mustStatus(http.StatusOK, "POST", "/api/ui/join-tokens", api.JoinTokenRequest{Runner: &api.RunnerSpec{Repo: "acme/web"}, RunnerToken: oneTimeToken, RememberRunnerToken: true})
	if tok, found, _ := e.st.GetSecret(ctx, store.SecretGitHubProvisionToken); !found || tok != oneTimeToken {
		t.Fatal("Remember did not store the provision token")
	}
	// A runner token without a runner is refused.
	e.mustStatus(http.StatusBadRequest, "POST", "/api/ui/join-tokens", api.JoinTokenRequest{RunnerToken: oneTimeToken})
	if strings.Contains(logs.String(), "TESTONETIME") || strings.Contains(logs.String(), "TESTWRONG") {
		t.Fatal("a runner token reached the log")
	}
}

// Security Lows (#153): demo refuses a runner token; a request refused by a
// later check (here the short-link installer check) mints nothing and never
// remembers the token; revoking the join token drops the held registration
// token.
func TestOneTimeRunnerTokenRefusals(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", validSettings())
	var mints atomic.Int32
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mints.Add(1)
		testJSON(t, w, github.Registration{Token: "asa_TESTPREMINTED", Expires: e.now().Add(time.Hour)})
	}))
	t.Cleanup(fake.Close)
	e.srv.jobs.githubBase = fake.URL
	ctx := context.Background()
	runner := &api.RunnerSpec{Repo: "acme/web"}

	// No level-3 installer in dist/: a short link is refused (409) before
	// any mint, and Remember stores nothing.
	resp, _ := e.do("POST", "/api/ui/join-tokens", api.JoinTokenRequest{Kind: api.JoinKindShort, TTLMinutes: 10, Runner: runner, RunnerToken: oneTimeToken, RememberRunnerToken: true})
	if resp.StatusCode != http.StatusConflict || mints.Load() != 0 {
		t.Fatalf("short link without installer: %d, mints %d", resp.StatusCode, mints.Load())
	}
	if _, found, _ := e.st.GetSecret(ctx, store.SecretGitHubProvisionToken); found {
		t.Fatal("a refused request remembered the token")
	}

	// Revoke drops the held registration token.
	jt := decode[api.JoinTokenResponse](t, e.mustStatus(http.StatusOK, "POST", "/api/ui/join-tokens", api.JoinTokenRequest{Runner: runner, RunnerToken: oneTimeToken}))
	e.srv.premints.mu.Lock()
	_, held := e.srv.premints.m[jt.ID]
	e.srv.premints.mu.Unlock()
	if !held {
		t.Fatal("no registration token held")
	}
	e.mustStatus(http.StatusNoContent, "DELETE", fmt.Sprintf("/api/ui/join-tokens/%d", jt.ID), nil)
	e.srv.premints.mu.Lock()
	_, held = e.srv.premints.m[jt.ID]
	e.srv.premints.mu.Unlock()
	if held {
		t.Fatal("revoke kept the registration token")
	}

	// Demo mode never takes a runner token.
	e.srv.Cfg.Demo = true
	before := mints.Load()
	e.mustStatus(http.StatusForbidden, "POST", "/api/ui/join-tokens", api.JoinTokenRequest{Runner: runner, RunnerToken: oneTimeToken})
	if mints.Load() != before {
		t.Fatal("demo minted with a runner token")
	}
}
