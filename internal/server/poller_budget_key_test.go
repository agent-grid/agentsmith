package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// #44: replacing the poll token deletes the old token's budget row.
func TestPollTokenReplacedDropsOldBudget(t *testing.T) {
	s := jobTestServer(t, false)
	ctx := t.Context()
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

// budgetKeyTestServer is a server polling a fake GitHub that has no runs,
// with acme/web watched and token as the poll token. mints counts the
// registration tokens asked of the fake.
func budgetKeyTestServer(t *testing.T, token string) (s *Server, mints *atomic.Int32) {
	t.Helper()
	s, mints = jobTestServer(t, false), new(atomic.Int32)
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/actions/runners/registration-token") {
			mints.Add(1)
		}
		testJSON(t, w, map[string]any{"workflow_runs": []any{}, "runners": []any{}})
	}))
	t.Cleanup(fake.Close)
	configurePollTest(t, s, fake.URL, token, []string{"acme/web"})
	return s, mints
}

// pollOK runs one poll cycle that must not fail.
func pollOK(t *testing.T, s *Server) {
	t.Helper()
	if _, err := s.pollCycle(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// pollAs stores token as the poll token and runs one poll cycle.
func pollAs(t *testing.T, s *Server, token string) {
	t.Helper()
	if err := s.Store.PutSecret(t.Context(), store.SecretGitHubToken, token); err != nil {
		t.Fatal(err)
	}
	pollOK(t, s)
}

// wantPollBudgetKey fails unless the poller's stored budget key is want.
func wantPollBudgetKey(t *testing.T, s *Server, want string) {
	t.Helper()
	var key string
	if _, err := s.Store.GetState(t.Context(), "github_poll_budget_key", &key); err != nil || key != want {
		t.Fatalf("poll budget key = %q, want %q, err=%v", key, want, err)
	}
}

// budgetRow reads the budget row stored under key.
func budgetRow(t *testing.T, s *Server, key string) (b githubBudget, found bool) {
	t.Helper()
	found, err := s.Store.GetState(t.Context(), key, &b)
	if err != nil {
		t.Fatal(err)
	}
	return b, found
}

// pauseBudget stores a Retry-After from GitHub in key's budget row and
// returns its deadline.
func pauseBudget(t *testing.T, s *Server, key string) time.Time {
	t.Helper()
	retryAt := s.Now().UTC().Truncate(time.Second).Add(time.Hour)
	if err := s.editGitHubBudget(t.Context(), key, func(b *githubBudget) error {
		b.RetryAt, b.RetryReason = retryAt, "GitHub API 429 rate limit reached"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return retryAt
}

// wantBudgetPause fails unless key's row still holds the Retry-After.
func wantBudgetPause(t *testing.T, s *Server, key string, retryAt time.Time) {
	t.Helper()
	if b, found := budgetRow(t, s, key); !found || !b.RetryAt.Equal(retryAt) {
		t.Fatalf("budget row %s: found=%v RetryAt=%v, want %v", key, found, b.RetryAt, retryAt)
	}
}

// wantPollPaused fails unless the last cycle paused on the Retry-After.
func wantPollPaused(t *testing.T, s *Server, retryAt time.Time) {
	t.Helper()
	status, err := s.Store.JobGitHubStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if status.PauseReason != api.GitHubPauseRetry || status.NextRetryAt == nil || !status.NextRetryAt.Equal(retryAt) {
		t.Fatalf("the poller is not paused until %v: %+v", retryAt, status)
	}
}

// failStateWrites makes SQLite refuse one kind of write to one state row,
// and returns the function that allows it again.
func failStateWrites(t *testing.T, s *Server, event, row, key string) (allow func()) {
	t.Helper()
	ctx := t.Context()
	if _, err := s.Store.DB.ExecContext(ctx, `CREATE TRIGGER fail_state_write BEFORE `+event+` ON state WHEN `+row+`.key = '`+key+`'
		BEGIN SELECT RAISE(ABORT,'test write failure'); END`); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if _, err := s.Store.DB.ExecContext(ctx, `DROP TRIGGER fail_state_write`); err != nil {
			t.Fatal(err)
		}
	}
}

// The old poll token is still the provision token: its budget row, and the
// Retry-After GitHub gave it, outlive the poll token change.
func TestPollTokenReplacedKeepsProvisionTokenBudget(t *testing.T) {
	s, mints := budgetKeyTestServer(t, "asa_TESTONE")
	ctx := t.Context()
	if err := s.Store.PutSecret(ctx, store.SecretGitHubProvisionToken, "asa_TESTONE"); err != nil {
		t.Fatal(err)
	}
	pollOK(t, s)
	retryAt := pauseBudget(t, s, budgetKey("asa_TESTONE"))
	pollAs(t, s, "asa_TESTTWO")
	wantPollBudgetKey(t, s, budgetKey("asa_TESTTWO"))
	wantBudgetPause(t, s, budgetKey("asa_TESTONE"), retryAt)
	var pause *githubPause
	if _, _, err := s.mintRegistrationToken(ctx, "acme/web"); !errors.As(err, &pause) || !pause.at.Equal(retryAt) {
		t.Fatalf("minting was not paused by the provision token's Retry-After: %v", err)
	}
	if n := mints.Load(); n != 0 {
		t.Fatalf("%d registration requests reached GitHub during its Retry-After", n)
	}
}

// The same credential polls again: the key row is not written (any write to
// it fails here) and the budget row keeps its pause.
func TestPollSameCredentialLeavesKeyAndBudget(t *testing.T) {
	s, _ := budgetKeyTestServer(t, "asa_TESTONE")
	pollOK(t, s)
	key := budgetKey("asa_TESTONE")
	retryAt := pauseBudget(t, s, key)
	failStateWrites(t, s, "INSERT", "NEW", "github_poll_budget_key")
	if err := s.Store.ReplaceState(t.Context(), "github_poll_budget_key", key, ""); err == nil {
		t.Fatal("a write to the key row did not fail")
	}
	pollOK(t, s)
	wantPollBudgetKey(t, s, key)
	wantBudgetPause(t, s, key, retryAt)
	wantPollPaused(t, s, retryAt)
}

// The delete fails: the key change rolls back with it, the cycle fails, and
// the next cycle does both again.
func TestPollBudgetKeyChangeRetriesAfterFailedDelete(t *testing.T) {
	s, _ := budgetKeyTestServer(t, "asa_TESTONE")
	ctx := t.Context()
	pollOK(t, s)
	one, two := budgetKey("asa_TESTONE"), budgetKey("asa_TESTTWO")
	allow := failStateWrites(t, s, "DELETE", "OLD", one)
	if err := s.Store.PutSecret(ctx, store.SecretGitHubToken, "asa_TESTTWO"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pollCycle(ctx); err == nil {
		t.Fatal("the cycle hid the failed delete")
	}
	wantPollBudgetKey(t, s, one)
	if _, found := budgetRow(t, s, one); !found {
		t.Fatal("the old budget row is gone although its delete failed")
	}
	if _, found := budgetRow(t, s, two); found {
		t.Fatal("the cycle went on to the new budget after the failed key change")
	}
	// The budget lock was released: a locked read returns.
	if _, err := s.readGitHubBudget(ctx, one); err != nil {
		t.Fatal(err)
	}
	allow()
	pollOK(t, s)
	wantPollBudgetKey(t, s, two)
	if _, found := budgetRow(t, s, one); found {
		t.Fatal("the retry left the replaced token's budget row")
	}
}

// A cycle that does not poll leaves the key and the old row alone, and the
// first cycle that polls with another credential then deletes the row.
func TestPollBudgetKeyWaitsForAPollingCycle(t *testing.T) {
	one, two := budgetKey("asa_TESTONE"), budgetKey("asa_TESTTWO")
	for name, c := range map[string]struct {
		stop, resume func(t *testing.T, s *Server)
	}{
		"poll token removed": {
			stop: func(t *testing.T, s *Server) {
				if err := s.Store.DeleteSecret(t.Context(), store.SecretGitHubToken); err != nil {
					t.Fatal(err)
				}
				pollOK(t, s)
			},
			resume: func(t *testing.T, s *Server) { pollAs(t, s, "asa_TESTTWO") },
		},
		"nothing watched": {
			stop: func(t *testing.T, s *Server) {
				if err := s.Store.PutSetting(t.Context(), store.SettingWatchedRepos, []string{}); err != nil {
					t.Fatal(err)
				}
				pollAs(t, s, "asa_TESTTWO")
			},
			resume: func(t *testing.T, s *Server) {
				if err := s.Store.PutSetting(t.Context(), store.SettingWatchedRepos, []string{"acme/web"}); err != nil {
					t.Fatal(err)
				}
				pollOK(t, s)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := budgetKeyTestServer(t, "asa_TESTONE")
			pollOK(t, s)
			retryAt := pauseBudget(t, s, one)
			c.stop(t, s)
			wantPollBudgetKey(t, s, one)
			wantBudgetPause(t, s, one, retryAt)
			c.resume(t, s)
			wantPollBudgetKey(t, s, two)
			if _, found := budgetRow(t, s, one); found {
				t.Fatal("the replaced token's budget row is still stored")
			}
		})
	}
}

// Nothing is watched, so only a manual retry asked for the current
// credential makes the cycle poll and reach the key.
func TestPollBudgetKeyManualRetryWithoutWatches(t *testing.T) {
	one, two := budgetKey("asa_TESTONE"), budgetKey("asa_TESTTWO")
	for name, c := range map[string]struct {
		retryFor string // credential group the retry was asked for
		wantKey  string
		wantOld  bool // the first token's budget row stays
	}{
		"stale retry":    {retryFor: one, wantKey: one, wantOld: true},
		"matching retry": {retryFor: two, wantKey: two, wantOld: false},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := budgetKeyTestServer(t, "asa_TESTONE")
			ctx := t.Context()
			pollOK(t, s)
			retryAt := pauseBudget(t, s, one)
			if err := s.Store.PutSetting(ctx, store.SettingWatchedRepos, []string{}); err != nil {
				t.Fatal(err)
			}
			s.jobs.retry.mu.Lock()
			s.jobs.retry.key = c.retryFor
			s.jobs.retry.mu.Unlock()
			pollAs(t, s, "asa_TESTTWO")
			wantPollBudgetKey(t, s, c.wantKey)
			if c.wantOld {
				wantBudgetPause(t, s, one, retryAt)
			} else if _, found := budgetRow(t, s, one); found {
				t.Fatal("the replaced token's budget row is still stored")
			}
			if pending := s.jobs.retry.pending(); pending != "" {
				t.Fatalf("the retry for %q is still pending", pending)
			}
		})
	}
}

// The stored key cannot be read: the cycle fails before it writes or
// deletes anything.
func TestPollBudgetKeyUnreadableStopsTheCycle(t *testing.T) {
	s, _ := budgetKeyTestServer(t, "asa_TESTONE")
	ctx := t.Context()
	pollOK(t, s)
	if err := s.Store.PutState(ctx, "github_poll_budget_key", 7); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.PutSecret(ctx, store.SecretGitHubToken, "asa_TESTTWO"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pollCycle(ctx); err == nil {
		t.Fatal("the cycle went on with an unreadable budget key")
	}
	var raw int
	if _, err := s.Store.GetState(ctx, "github_poll_budget_key", &raw); err != nil || raw != 7 {
		t.Fatalf("key row = %d, err=%v; want it untouched", raw, err)
	}
	if _, found := budgetRow(t, s, budgetKey("asa_TESTONE")); !found {
		t.Fatal("a budget row was deleted although the key could not be read")
	}
}

// The stored key names a row that is not a budget: the cycle corrects the
// key and leaves that row alone.
func TestPollBudgetKeyNeverDeletesAnotherStateRow(t *testing.T) {
	s, _ := budgetKeyTestServer(t, "asa_TESTONE")
	ctx := t.Context()
	if err := s.Store.PutState(ctx, "unrelated_state", 7); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.PutState(ctx, "github_poll_budget_key", "unrelated_state"); err != nil {
		t.Fatal(err)
	}
	pollOK(t, s)
	wantPollBudgetKey(t, s, budgetKey("asa_TESTONE"))
	var v int
	if found, err := s.Store.GetState(ctx, "unrelated_state", &v); err != nil || !found || v != 7 {
		t.Fatalf("unrelated state row: %d, found=%v err=%v", v, found, err)
	}
}

// appBudgetTestEnv is a server connected as app user 4242 that watches
// acme/web and has polled once.
func appBudgetTestEnv(t *testing.T) (*testEnv, *fakeGitHub) {
	t.Helper()
	e, f, _ := newGHEnv(t)
	if err := e.st.PutSetting(t.Context(), store.SettingWatchedRepos, []string{"acme/web"}); err != nil {
		t.Fatal(err)
	}
	e.connect(f)
	pollOK(t, e.srv)
	wantPollBudgetKey(t, e.srv, appBudgetKey(4242))
	return e, f
}

// The poll token stays stored while an app connection polls: its budget row
// is kept, so its Retry-After still holds when polling falls back to it. The
// disconnected app user's row goes with that fallback.
func TestAppConnectionKeepsPollTokenBudget(t *testing.T) {
	e, f, _ := newGHEnv(t)
	f.mu.Lock()
	f.validTokens["asa_TESTONE"] = true
	f.mu.Unlock()
	configurePollTest(t, e.srv, f.ts.URL, "asa_TESTONE", []string{"acme/web"})
	pollOK(t, e.srv)
	pat := budgetKey("asa_TESTONE")
	wantPollBudgetKey(t, e.srv, pat)
	retryAt := pauseBudget(t, e.srv, pat)
	e.connect(f)
	pollOK(t, e.srv)
	wantPollBudgetKey(t, e.srv, appBudgetKey(4242))
	wantBudgetPause(t, e.srv, pat, retryAt)
	if _, found := budgetRow(t, e.srv, appBudgetKey(4242)); !found {
		t.Fatal("no budget row for the app user")
	}
	e.mustStatus(http.StatusNoContent, "DELETE", "/api/ui/github/connection", nil)
	pollOK(t, e.srv)
	wantPollBudgetKey(t, e.srv, pat)
	wantPollPaused(t, e.srv, retryAt)
	if _, found := budgetRow(t, e.srv, appBudgetKey(4242)); found {
		t.Fatal("the disconnected app user's budget row is still stored")
	}
}

// The poll token is removed before the app connects: no stored token uses
// its budget row any more, so the first cycle of the app deletes it.
func TestAppConnectsAfterPollTokenRemovedDropsItsBudget(t *testing.T) {
	e, f, _ := newGHEnv(t)
	f.mu.Lock()
	f.validTokens["asa_TESTONE"] = true
	f.mu.Unlock()
	configurePollTest(t, e.srv, f.ts.URL, "asa_TESTONE", []string{"acme/web"})
	pollOK(t, e.srv)
	pat := budgetKey("asa_TESTONE")
	wantPollBudgetKey(t, e.srv, pat)
	if err := e.st.DeleteSecret(t.Context(), store.SecretGitHubToken); err != nil {
		t.Fatal(err)
	}
	e.connect(f)
	pollOK(t, e.srv)
	wantPollBudgetKey(t, e.srv, appBudgetKey(4242))
	if _, found := budgetRow(t, e.srv, pat); found {
		t.Fatal("the removed poll token's budget row is still stored")
	}
}

// Another GitHub user connects the app: the first user's budget row goes.
func TestAppUserReplacedDropsOldBudget(t *testing.T) {
	e, f := appBudgetTestEnv(t)
	f.mu.Lock()
	f.user.ID, f.user.Login = 777, "someone-else"
	f.mu.Unlock()
	e.connect(f)
	pollOK(t, e.srv)
	wantPollBudgetKey(t, e.srv, appBudgetKey(777))
	if _, found := budgetRow(t, e.srv, appBudgetKey(4242)); found {
		t.Fatal("the replaced app user's budget row is still stored")
	}
	if _, found := budgetRow(t, e.srv, appBudgetKey(777)); !found {
		t.Fatal("no budget row for the new app user")
	}
}

// The app is disconnected with no poll token to fall back to: no cycle
// polls, so the key and the app user's row stay, and the same user's
// Retry-After holds again after a reconnect.
func TestAppDisconnectWithoutPollTokenKeepsBudget(t *testing.T) {
	e, f := appBudgetTestEnv(t)
	app := appBudgetKey(4242)
	retryAt := pauseBudget(t, e.srv, app)
	e.mustStatus(http.StatusNoContent, "DELETE", "/api/ui/github/connection", nil)
	pollOK(t, e.srv)
	wantPollBudgetKey(t, e.srv, app)
	wantBudgetPause(t, e.srv, app, retryAt)
	e.connect(f)
	pollOK(t, e.srv)
	wantPollBudgetKey(t, e.srv, app)
	wantPollPaused(t, e.srv, retryAt)
}

// The app connection needs a reconnect: the cycle stops before the key, so
// the key and the app user's row stay.
func TestAppReconnectNeededKeepsBudget(t *testing.T) {
	e, _ := appBudgetTestEnv(t)
	app := appBudgetKey(4242)
	retryAt := pauseBudget(t, e.srv, app)
	e.srv.Cfg.GitHubAppClientID = "Iv1.otherclient"
	pollOK(t, e.srv)
	status, err := e.st.JobGitHubStatus(t.Context())
	if err != nil || status.Connection != api.GitHubAppReconnectNeeded {
		t.Fatalf("status: %+v, err=%v", status, err)
	}
	wantPollBudgetKey(t, e.srv, app)
	wantBudgetPause(t, e.srv, app, retryAt)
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
	// The stored tokens cannot be read: nothing is named for deletion.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if got, err := s.retiredBudgetKey(cancelled, budgetKey("asa_TESTGONE")); err == nil || got != "" {
		t.Errorf("unreadable tokens: retiredBudgetKey = %q, %v; want an error and no key", got, err)
	}
}
