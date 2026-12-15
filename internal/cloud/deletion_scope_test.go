package cloud

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func displayedDeletion(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var view struct {
		Version string `json:"deletion_version"`
	}
	if json.Unmarshal(w.Body.Bytes(), &view) != nil || view.Version == "" {
		t.Fatal("missing deletion version")
	}
	return authTestJSON(t, map[string]string{"deletion_version": view.Version})
}

func (f *authFixture) deletion(session *http.Cookie) string {
	return displayedDeletion(f.t, f.request(200, "GET", "/api/workspaces", "", session))
}

func TestDeletionRequiresDisplayedScope(t *testing.T) {
	f := newTeamTest(t)
	owner := f.signup(t)
	f.check(t, owner, "DELETE", "/api/account", "{}", 409)
	f.count(t, 1, "SELECT count(*) FROM users WHERE id=?", owner.id)
}

func TestDeletionScopeAcrossTabs(t *testing.T) {
	f := newTeamTest(t)
	owner, other := f.signup(t), f.signup(t)
	view := func(u teamUser) string { return displayedDeletion(t, f.request(u, "GET", "/api/workspaces", "")) }
	first := view(owner)
	if first != view(owner) || first == view(other) {
		t.Fatal("scope not bound to user and stable inventory")
	}
	f.check(t, owner, "POST", "/api/workspaces", `{"name":"Second"}`, 200)
	for _, body := range []string{first, view(other)} {
		if f.check(t, owner, "DELETE", "/api/account", body, 409).Error != "deletion_scope_changed" {
			t.Fatal("unexpected stale error")
		}
	}
	second := view(owner)
	_, invitation := f.invite(t, other)
	f.check(t, owner, "POST", "/api/invites/accept", invitation, 200)
	f.check(t, owner, "DELETE", "/api/account", second, 409)
	latest := view(owner)
	f.check(t, owner, "DELETE", "/api/account", `{"deletion_version":"wrong",`+latest[1:], 400)
	f.check(t, owner, "DELETE", "/api/account", `{"DELETION_VERSION":"wrong",`+latest[1:], 400)
	f.check(t, owner, "DELETE", "/api/account", latest+"{}", 400)
	f.count(t, 3, "SELECT count(*) FROM members WHERE user_id=?", owner.id)
	f.now = f.now.Add(time.Second)
	f.check(t, owner, "DELETE", "/api/account", latest, 200)
	f.check(t, owner, "DELETE", "/api/account", latest, 401)
	f.count(t, 1, "SELECT count(*) FROM workspaces")
}

func TestDeletionScopeCannotRenewAccess(t *testing.T) {
	f := newTeamTest(t)
	user := f.signup(t)
	snapshot := displayedDeletion(t, f.request(user, "GET", "/api/workspaces", ""))
	f.now = f.now.Add(authFreshness)
	f.check(t, user, "DELETE", "/api/account", snapshot, 403)
	f.check(t, user, "POST", "/api/logout", "{}", 200)
	f.check(t, user, "DELETE", "/api/account", snapshot, 401)
	f.count(t, 1, "SELECT count(*) FROM users WHERE id=?", user.id)
}

func TestSignedInLoginReturnsToDashboard(t *testing.T) {
	f := setupOIDC(t)
	session := f.login()
	w := f.request(303, "GET", "/auth/agentgrid/start?intent=login", "", session)
	if w.Header().Get("Location") != "/" || len(w.Result().Cookies()) != 0 {
		t.Fatal("stale sign-in needs a local return without another challenge")
	}
	f.request(200, "GET", "/api/account", "", session)
}

func TestDeletionQueuedScope(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		f := newTeamTest(t)
		u := f.signup(t)
		displayed := displayedDeletion(t, f.request(u, "GET", "/api/workspaces", ""))
		tx, err := f.DB.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		want := 409
		if revoke {
			_, err = tx.Exec("DELETE FROM sessions WHERE user_id=?", u.id)
			want = 401
		} else {
			_, err = tx.Exec("UPDATE workspaces SET name='Updated' WHERE id=?", u.wid)
		}
		if err != nil {
			t.Fatal(err)
		}
		before := f.DB.Stats().WaitCount
		replies := make(chan int, 1)
		go func() { replies <- f.request(u, "DELETE", "/api/account", displayed).Code }()
		deadline := time.Now().Add(2 * time.Second)
		for f.DB.Stats().WaitCount == before {
			if time.Now().After(deadline) {
				t.Fatal("deletion did not wait for authority")
			}
			time.Sleep(time.Millisecond)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if status := <-replies; status != want {
			t.Fatalf("queued deletion returned %d, want %d", status, want)
		}
		f.count(t, 1, "SELECT count(*) FROM workspaces WHERE id=? AND deleted_at IS NULL", u.wid)
	}
}
