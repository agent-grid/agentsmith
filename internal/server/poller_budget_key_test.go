package server

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// #44: replacing the poll token deletes the old token's budget row.
func TestPollTokenReplacedDropsOldBudget(t *testing.T) {
	s := jobTestServer(t, false)
	ctx := t.Context()
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		testJSON(t, w, map[string]any{"workflow_runs": []any{}, "runners": []any{}})
	}))
	defer fake.Close()
	s.jobs.githubBase = fake.URL
	if err := s.Store.PutSetting(ctx, store.SettingWatchedRepos, []string{"acme/web"}); err != nil {
		t.Fatal(err)
	}
	found := func(key string) bool {
		t.Helper()
		var b githubBudget
		ok, err := s.Store.GetState(ctx, key, &b)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	poll := func(token string) {
		t.Helper()
		if err := s.Store.PutSecret(ctx, store.SecretGitHubToken, token); err != nil {
			t.Fatal(err)
		}
		if _, err := s.pollCycle(ctx); err != nil {
			t.Fatal(err)
		}
	}
	poll("asa_TESTONE")
	if !found(budgetKey("asa_TESTONE")) {
		t.Fatal("no budget row for the first token")
	}
	poll("asa_TESTTWO")
	if found(budgetKey("asa_TESTONE")) {
		t.Fatal("the replaced token's budget row is still stored")
	}
	if !found(budgetKey("asa_TESTTWO")) {
		t.Fatal("no budget row for the new token")
	}
}

// The old poll token is still the provision token: its budget row, and the
// Retry-After GitHub gave it, outlive the poll token change.
func TestPollTokenReplacedKeepsProvisionTokenBudget(t *testing.T) {
	s := jobTestServer(t, false)
	ctx := t.Context()
	var mints atomic.Int32
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/actions/runners/registration-token") {
			mints.Add(1)
		}
		testJSON(t, w, map[string]any{"workflow_runs": []any{}, "runners": []any{}})
	}))
	defer fake.Close()
	s.jobs.githubBase = fake.URL
	if err := s.Store.PutSetting(ctx, store.SettingWatchedRepos, []string{"acme/web"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.PutSecret(ctx, store.SecretGitHubProvisionToken, "asa_TESTONE"); err != nil {
		t.Fatal(err)
	}
	poll := func(token string) {
		t.Helper()
		if err := s.Store.PutSecret(ctx, store.SecretGitHubToken, token); err != nil {
			t.Fatal(err)
		}
		if _, err := s.pollCycle(ctx); err != nil {
			t.Fatal(err)
		}
	}
	poll("asa_TESTONE")
	retryAt := s.Now().UTC().Add(10 * time.Minute)
	if err := s.editGitHubBudget(ctx, budgetKey("asa_TESTONE"), func(b *githubBudget) error {
		b.RetryAt, b.RetryReason = retryAt, "GitHub API 429 rate limit reached"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	poll("asa_TESTTWO")
	var pointer string
	if _, err := s.Store.GetState(ctx, "github_poll_budget_key", &pointer); err != nil || pointer != budgetKey("asa_TESTTWO") {
		t.Fatalf("poll budget key = %q, err=%v", pointer, err)
	}
	var kept githubBudget
	if found, err := s.Store.GetState(ctx, budgetKey("asa_TESTONE"), &kept); err != nil || !found || !kept.RetryAt.Equal(retryAt) {
		t.Fatalf("provision token's budget row: found=%v RetryAt=%v err=%v", found, kept.RetryAt, err)
	}
	var pause *githubPause
	if _, _, err := s.mintRegistrationToken(ctx, "acme/web"); !errors.As(err, &pause) || !pause.at.Equal(retryAt) {
		t.Fatalf("minting was not paused by the provision token's Retry-After: %v", err)
	}
	if n := mints.Load(); n != 0 {
		t.Fatalf("%d registration requests reached GitHub during its Retry-After", n)
	}
}

// The poll token stays stored while an app connection polls: its budget row
// is kept, so its Retry-After still holds when polling falls back to it.
func TestAppConnectionKeepsPollTokenBudget(t *testing.T) {
	e, f, _ := newGHEnv(t)
	ctx := t.Context()
	f.mu.Lock()
	f.validTokens["asa_TESTONE"] = true
	f.mu.Unlock()
	if err := e.st.PutSecret(ctx, store.SecretGitHubToken, "asa_TESTONE"); err != nil {
		t.Fatal(err)
	}
	if err := e.st.PutSetting(ctx, store.SettingWatchedRepos, []string{"acme/web"}); err != nil {
		t.Fatal(err)
	}
	poll := func(wantKey string) {
		t.Helper()
		if _, err := e.srv.pollCycle(ctx); err != nil {
			t.Fatal(err)
		}
		var pointer string
		if _, err := e.st.GetState(ctx, "github_poll_budget_key", &pointer); err != nil || pointer != wantKey {
			t.Fatalf("poll budget key = %q, want %q, err=%v", pointer, wantKey, err)
		}
	}
	pat := budgetKey("asa_TESTONE")
	poll(pat)
	retryAt := e.srv.Now().UTC().Truncate(time.Second).Add(time.Hour)
	if err := e.srv.editGitHubBudget(ctx, pat, func(b *githubBudget) error {
		b.RetryAt, b.RetryReason = retryAt, "GitHub API 429 rate limit reached"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.connect(f)
	poll(appBudgetKey(4242))
	var kept githubBudget
	if found, err := e.st.GetState(ctx, pat, &kept); err != nil || !found || !kept.RetryAt.Equal(retryAt) {
		t.Fatalf("poll token's budget row under the app: found=%v RetryAt=%v err=%v", found, kept.RetryAt, err)
	}
	e.mustStatus(http.StatusNoContent, "DELETE", "/api/ui/github/connection", nil)
	poll(pat)
	status, err := e.st.JobGitHubStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if status.PauseReason != api.GitHubPauseRetry || status.NextRetryAt == nil || !status.NextRetryAt.Equal(retryAt) {
		t.Fatalf("after the disconnect the poller forgot the token's Retry-After: %+v", status)
	}
}

func TestRetiredBudgetKey(t *testing.T) {
	s := jobTestServer(t, false)
	ctx := t.Context()
	if err := s.Store.PutSecret(ctx, store.SecretGitHubToken, "asa_TESTPOLL"); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.PutSecret(ctx, store.SecretGitHubProvisionToken, "asa_TESTPROVISION"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, previous, want string }{
		{"first cycle", "", ""},
		{"stored poll token", budgetKey("asa_TESTPOLL"), ""},
		{"stored provision token", budgetKey("asa_TESTPROVISION"), ""},
		{"replaced token", budgetKey("asa_TESTGONE"), budgetKey("asa_TESTGONE")},
		{"disconnected app user", appBudgetKey(4242), appBudgetKey(4242)},
		{"not a budget key", "github_status", ""},
	} {
		got, err := s.retiredBudgetKey(ctx, c.previous)
		if err != nil || got != c.want {
			t.Errorf("%s: retiredBudgetKey(%q) = %q, %v; want %q", c.name, c.previous, got, err, c.want)
		}
	}
}
