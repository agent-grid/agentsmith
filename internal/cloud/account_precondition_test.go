package cloud

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCloudAccountPrecondition(t *testing.T) {
	t.Run("direct", func(t *testing.T) {
		f := setupAuth(t)
		first := f.authorize("github", "login", nil)
		f.githubID++
		checkAccountPrecondition(t, f, first, f.authorize("github", "login", nil))
	})
	t.Run("agentgrid", func(t *testing.T) {
		f := setupOIDC(t)
		first := f.login()
		f.sub = "second-owner"
		checkAccountPrecondition(t, f.authFixture, first, f.login())
	})
}

func checkAccountPrecondition(t *testing.T, f *authFixture, first, second *http.Cookie) {
	t.Helper()
	// Both sessions are fresh. A confirmation rendered for the first
	// account would delete the second if only the cookie were checked.
	a, b := f.account(first), f.account(second)
	if a.ID == b.ID || !a.Fresh || !b.Fresh || len(b.Sessions) != 1 {
		t.Fatal("need two distinct fresh accounts")
	}
	workspace := func() string {
		t.Helper()
		w := f.request(200, "GET", "/api/workspaces", "", second)
		var list struct{ Workspaces []teamWorkspace }
		if json.Unmarshal(w.Body.Bytes(), &list) != nil || len(list.Workspaces) != 1 {
			t.Fatal("expected one workspace for the second account")
		}
		return "/api/workspaces/" + list.Workspaces[0].ID
	}
	path := workspace()
	check := func(session *http.Cookie, method, path string, status int, code string, accounts ...string) {
		t.Helper()
		body := ""
		if method != "GET" {
			body = "{}"
		}
		if method == "DELETE" && path == "/api/account" && status == 200 {
			body = f.deletion(session)
		}
		if method == "POST" && path == "/api/workspaces" {
			body = `{"name":"Second"}`
		}
		r := httptest.NewRequest(method, f.s.Config.Origin+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", f.s.Config.Origin)
		for _, account := range accounts {
			r.Header.Add("X-Cloud-Account", account)
		}
		if session != nil {
			r.AddCookie(session)
		}
		w := httptest.NewRecorder()
		f.mux.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s returned %d, want %d", method, w.Code, status)
		}
		if code != "" && (strings.TrimSpace(w.Body.String()) != `{"error":"`+code+`"}` ||
			w.Header().Get("Set-Cookie") != "" || w.Header().Get("Content-Disposition") != "") {
			t.Fatalf("%s expected only error %s", method, code)
		}
	}

	check(first, "GET", "/api/account", 200, "", a.ID)
	check(second, "DELETE", "/api/account", 403, "account_changed", a.ID)
	check(second, "GET", "/api/account", 403, "account_changed", a.ID)
	check(second, "GET", "/api/workspaces", 403, "account_changed", a.ID)
	check(second, "GET", path+"/export", 403, "account_changed", a.ID)
	check(second, "POST", "/api/workspaces", 403, "account_changed", a.ID)
	check(second, "DELETE", path, 403, "account_changed", a.ID)
	check(second, "POST", "/api/logout", 403, "account_changed", a.ID)
	// Advance the synthetic clock between batches of destructive requests.
	// This test checks the account guard, independently of the removal budget.
	f.now = f.now.Add(time.Second)
	for _, values := range [][]string{{""}, {b.ID, b.ID}, {b.ID, a.ID}, {b.ID + "," + a.ID}, {b.Sessions[0].ID}} {
		check(second, "DELETE", "/api/account", 403, "account_changed", values...)
	}
	if f.account(first).ID != a.ID || f.account(second).ID != b.ID || workspace() != path {
		t.Fatal("rejected request changed account or workspace state")
	}

	f.now = f.now.Add(time.Second)
	// A match cannot replace authentication, ownership or freshness.
	check(nil, "DELETE", "/api/account", 401, "unauthorized", b.ID)
	check(nil, "GET", path+"/export", 401, "unauthorized", a.ID)
	check(&http.Cookie{Name: authCookie, Value: "invalid"}, "GET", "/api/account", 401, "unauthorized", b.ID)
	check(first, "GET", path+"/export", 403, "forbidden", a.ID)
	check(second, "GET", path+"/export", 200, "", b.ID)
	check(second, "DELETE", "/api/account", 200, "", b.ID)
	check(second, "GET", "/api/account", 401, "unauthorized", b.ID)
	f.now = f.now.Add(authFreshness)
	check(first, "DELETE", "/api/account", 403, "reauth_required", a.ID)
	f.request(200, "POST", "/api/logout", "{}", first)
	check(first, "GET", "/api/workspaces", 401, "unauthorized", a.ID)
}
