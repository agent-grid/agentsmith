package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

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
