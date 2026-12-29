package cloud

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type teamTest struct {
	*Server
	handler http.Handler
	now     time.Time
}

func newTeamTest(t *testing.T) *teamTest {
	t.Helper()
	f := &teamTest{Server: testServer(t), now: time.Unix(1_800_000_000, 0)}
	f.Now = func() time.Time { return f.now }
	f.handler = f.Handler()
	return f
}

type teamUser struct {
	id, session, wid string
}

func (u teamUser) path() string { return "/api/workspaces/" + u.wid }

func (f *teamTest) signup(t *testing.T) teamUser {
	t.Helper()
	ctx, now := t.Context(), f.now.Unix()
	tx, err := f.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	u := teamUser{id: randomID()}
	if _, err := tx.ExecContext(ctx, "INSERT INTO users(id,created_at) VALUES(?,?)", u.id, now); err != nil {
		t.Fatal(err)
	}
	if err := addAuthIdentity(ctx, tx, u.id, "google", u.id); err != nil {
		t.Fatal("create test identity")
	}
	for range 2 {
		if err := ensureWorkspace(ctx, tx, u.id, now); err != nil {
			t.Fatal(err)
		}
	}
	list, err := teamMemberships(ctx, tx, u.id)
	if err != nil || len(list) != 1 || list[0].Role != "owner" {
		t.Fatal("private workspace missing or duplicated", err)
	}
	u.wid = list[0].ID
	u.session, err = newAuthSession(ctx, tx, u.id, now, f.now.Add(authLifetime).Unix(), now)
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return u
}

func (f *teamTest) request(u teamUser, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, f.Config.Origin+path, strings.NewReader(body))
	r.Header.Set("Origin", f.Config.Origin)
	r.Header.Set("Content-Type", "application/json")
	if u.session != "" {
		r.AddCookie(&http.Cookie{Name: authCookie, Value: u.session})
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w
}

type teamReply struct {
	ID, Code, Error string
	ExpiresAt       int64 `json:"expires_at"`
	Workspaces      []teamWorkspace
	Members         []struct{ ID, Role string }
	Invites         []struct{ ID string }
}

func (f *teamTest) check(t *testing.T, u teamUser, method, path, body string, status int) teamReply {
	t.Helper()
	w := f.request(u, method, path, body)
	if w.Code != status {
		t.Fatalf("%s %s: got %d, want %d", method, path, w.Code, status)
	}
	var reply teamReply
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
		t.Fatal("invalid team response")
	}
	return reply
}

func (f *teamTest) count(t *testing.T, want int, query string, args ...any) {
	t.Helper()
	var got int
	if err := f.DB.QueryRowContext(t.Context(), query, args...).Scan(&got); err != nil || got != want {
		t.Fatalf("%s: got %d, want %d, err %v", query, got, want, err)
	}
}

func (f *teamTest) invite(t *testing.T, owner teamUser) (string, string) {
	t.Helper()
	reply := f.check(t, owner, "POST", owner.path()+"/invites", "{}", 200)
	if reply.Code == "" || reply.ExpiresAt != f.now.Add(teamInviteLifetime).Unix() {
		t.Fatal("missing code or incorrect expiry")
	}
	var id string
	if err := f.DB.QueryRow("SELECT id FROM invites WHERE code_hash=?", digest(reply.Code)).Scan(&id); err != nil {
		t.Fatal("invite digest not stored")
	}
	return id, `{"code":"` + reply.Code + `"}`
}

func TestTeamSharing(t *testing.T) {
	f := newTeamTest(t)
	owner, viewer, other := f.signup(t), f.signup(t), f.signup(t)
	base := owner.path()
	f.check(t, teamUser{}, "GET", "/api/workspaces", "", 401)
	f.check(t, owner, "POST", "/api/workspaces", `{"name":"  "}`, 400)
	f.check(t, owner, "POST", "/api/workspaces", `{"name":"x\ny"}`, 400)
	f.check(t, owner, "POST", "/api/workspaces", `{"name":"  Build team  "}`, 200)
	f.count(t, 1, "SELECT count(*) FROM workspaces WHERE name='Build team'")
	f.check(t, owner, "POST", base+"/invites", `{"role":"owner"}`, 400)
	id, body := f.invite(t, owner)
	w := f.request(owner, "GET", base+"/members", "")
	if w.Code != 200 || strings.Contains(w.Body.String(), "code") || !strings.Contains(w.Body.String(), id) {
		t.Fatal("expected only public invite metadata")
	}
	f.check(t, owner, "POST", "/api/invites/accept", body, 404)
	f.check(t, viewer, "POST", "/api/invites/accept", strings.TrimSuffix(body, "}")+`,"role":"owner"}`, 400)
	if f.check(t, viewer, "POST", "/api/invites/accept", body, 200).ID != owner.wid {
		t.Fatal("accepted into wrong workspace")
	}
	f.check(t, other, "POST", "/api/invites/accept", body, 404)
	list := f.check(t, viewer, "GET", "/api/workspaces", "", 200).Workspaces
	if len(list) != 2 {
		t.Fatal("unexpected visible workspace count")
	}
	for _, m := range list {
		if !(m.ID == owner.wid && m.Role == "viewer" || m.ID == viewer.wid && m.Role == "owner") {
			t.Fatal("wrong role or scope")
		}
	}
	m := f.check(t, owner, "GET", base+"/members", "", 200)
	if len(m.Members) != 2 || m.Members[1].ID != viewer.id || m.Members[1].Role != "viewer" || m.Invites == nil || len(m.Invites) != 0 {
		t.Fatal("incorrect membership or invite list")
	}
	f.check(t, viewer, "GET", base+"/members", "", 404)
	f.check(t, viewer, "POST", base+"/invites", "{}", 404)
	f.check(t, viewer, "DELETE", base, "{}", 404)
	f.check(t, viewer, "DELETE", base+"/members/"+owner.id, "{}", 404)
	f.check(t, owner, "DELETE", base+"/members/"+owner.id, "{}", 404)
	f.check(t, other, "DELETE", base+"/members/"+viewer.id, "{}", 404)
	f.check(t, owner, "DELETE", base+"/members/"+viewer.id, "{}", 200)
	f.check(t, viewer, "POST", "/api/invites/accept", body, 404)
	_, body = f.invite(t, owner)
	f.check(t, viewer, "POST", "/api/invites/accept", body, 200)
	f.check(t, viewer, "DELETE", base+"/members/"+viewer.id, "{}", 200)
	f.count(t, 1, "SELECT count(*) FROM members WHERE workspace_id=?", owner.wid)
	f.count(t, 2, "SELECT count(*) FROM team_audit WHERE member_id=? AND action IN ('member_removed','member_left')", viewer.id)
}

func TestTeamRevokeExpiryAndFreshness(t *testing.T) {
	f := newTeamTest(t)
	owner, other := f.signup(t), f.signup(t)
	base := owner.path()
	id, body := f.invite(t, owner)
	f.check(t, other, "DELETE", other.path()+"/invites/"+id, "{}", 404)
	f.check(t, other, "DELETE", base+"/invites/"+id, "{}", 404)
	f.check(t, owner, "DELETE", base+"/invites/"+id, "{}", 200)
	f.check(t, other, "POST", "/api/invites/accept", body, 404)
	id, body = f.invite(t, owner)
	f.now = f.now.Add(authFreshness)
	for _, path := range []string{base, base + "/invites/" + id, base + "/members/" + other.id, "/api/account"} {
		if f.check(t, owner, "DELETE", path, "{}", 403).Error != "reauth_required" {
			t.Fatal("expected reauthentication")
		}
	}
	f.check(t, owner, "POST", base+"/invites", "{}", 403)
	f.now = f.now.Add(teamInviteLifetime - authFreshness)
	f.check(t, other, "POST", "/api/invites/accept", body, 404)
	if len(f.check(t, owner, "GET", base+"/members", "", 200).Invites) != 0 {
		t.Fatal("listed expired invite")
	}
	for range 2 {
		if err := f.purgeTeams(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	f.count(t, 0, "SELECT count(*) FROM invites")
	f.count(t, 1, "SELECT count(*) FROM team_audit WHERE action='invite_expired' AND invite_id=? AND at=?", id, f.now.Unix())
	f.count(t, 1, "SELECT count(*) FROM team_audit WHERE action='invite_created' AND invite_id=? AND expires_at=?", id, f.now.Unix())
	f.count(t, 1, "SELECT count(*) FROM team_audit WHERE action='invite_revoked'")
}

func TestTeamResumeDeletion(t *testing.T) {
	f := newTeamTest(t)
	owner := f.signup(t)
	ctx := t.Context()
	seedStoredFleet(t, f.Server, owner.wid)
	// Simulate a stop after revocation but before the fleet lock is taken.
	tx, err := f.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := teamTombstone(ctx, tx, owner.wid, owner.id, f.now.Unix()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	f.count(t, 1, "SELECT count(*) FROM workspaces WHERE id=? AND name='' AND deleted_at IS NOT NULL", owner.wid)
	if err := f.purgeTeams(ctx); err != nil {
		t.Fatal(err)
	}
	f.count(t, 0, "SELECT count(*) FROM workspaces WHERE id=?", owner.wid)
	if _, err := os.Stat(filepath.Join(f.Config.DataDir, "fleets", owner.wid+".db")); !os.IsNotExist(err) {
		t.Fatal("did not recover interrupted deletion")
	}
}

func TestTeamDeleteAccount(t *testing.T) {
	f := newTeamTest(t)
	owner, other, viewer := f.signup(t), f.signup(t), f.signup(t)
	second := f.check(t, owner, "POST", "/api/workspaces", `{"name":"Second"}`, 200).ID
	_, body := f.invite(t, owner)
	f.check(t, viewer, "POST", "/api/invites/accept", body, 200)
	_, body = f.invite(t, other)
	f.check(t, owner, "POST", "/api/invites/accept", body, 200)
	_, body = f.invite(t, owner)
	for _, wid := range []string{owner.wid, second, other.wid} {
		seedStoredFleet(t, f.Server, wid)
	}
	f.check(t, owner, "DELETE", "/api/account", displayedDeletion(t, f.request(owner, "GET", "/api/workspaces", "")), 200)
	f.check(t, owner, "GET", "/api/workspaces", "", 401)
	f.check(t, other, "POST", "/api/invites/accept", body, 404)
	for _, wid := range []string{owner.wid, second} {
		f.count(t, 0, "SELECT count(*) FROM workspaces WHERE id=?", wid)
		if _, err := os.Stat(filepath.Join(f.Config.DataDir, "fleets", wid+".db")); !os.IsNotExist(err) {
			t.Fatal("fleet file retained")
		}
	}
	if _, err := os.Stat(filepath.Join(f.Config.DataDir, "fleets", other.wid+".db")); err != nil {
		t.Fatal("deleted shared fleet")
	}
	f.count(t, 0, "SELECT count(*) FROM users WHERE id=?", owner.id)
	f.count(t, 0, "SELECT count(*) FROM members WHERE user_id=? OR workspace_id=?", owner.id, owner.wid)
	f.count(t, 0, "SELECT count(*) FROM team_audit WHERE actor_id=? OR member_id=?", owner.id, owner.id)
	f.count(t, 1, "SELECT count(*) FROM team_audit WHERE action='account_deleted'")
	f.count(t, 1, "SELECT count(*) FROM members WHERE workspace_id=? AND role='owner'", other.wid)
	f.count(t, 1, "SELECT count(*) FROM users WHERE id=?", viewer.id)
}

func TestTeamDeleteDuringFleetRead(t *testing.T) {
	f := newTeamTest(t)
	owner, other := f.signup(t), f.signup(t)
	_, body := f.invite(t, owner)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	deleted := make(chan int, 1)
	// Hold the fleet lock until the control transaction has committed.
	// A lock inversion here would prevent this callback from reading control.
	err := f.fleet(ctx, owner.wid, func(db *sql.DB) error {
		go func() { deleted <- f.request(owner, "DELETE", owner.path(), "{}").Code }()
		for {
			var active bool
			if err := f.DB.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workspaces WHERE id=? AND deleted_at IS NULL)", owner.wid).Scan(&active); err != nil {
				return err
			}
			if !active {
				break
			}
			time.Sleep(time.Millisecond)
		}
		f.count(t, 0, "SELECT count(*) FROM members WHERE workspace_id=?", owner.wid)
		f.check(t, other, "POST", "/api/invites/accept", body, 404)
		f.check(t, owner, "POST", owner.path()+"/invites", "{}", 404)
		return db.PingContext(ctx)
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case status := <-deleted:
		if status != 200 {
			t.Fatalf("delete status %d", status)
		}
	case <-ctx.Done():
		t.Fatal("workspace removal stalled")
	}
	if err = f.fleet(ctx, owner.wid, func(*sql.DB) error { return nil }); !errors.Is(err, errWorkspace) {
		t.Fatal("deleted workspace reopened")
	}
	f.check(t, owner, "GET", "/api/workspaces", "", 200)
}

func TestTeamAtomicClaim(t *testing.T) {
	f := newTeamTest(t)
	owner, first, second := f.signup(t), f.signup(t), f.signup(t)
	id, body := f.invite(t, owner)
	if _, err := f.DB.Exec(`CREATE TRIGGER fail_audit BEFORE INSERT ON team_audit BEGIN SELECT RAISE(ABORT,'audit unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	f.check(t, first, "POST", "/api/invites/accept", body, 500)
	f.count(t, 1, "SELECT count(*) FROM invites WHERE id=?", id)
	f.count(t, 1, "SELECT count(*) FROM members WHERE workspace_id=?", owner.wid)
	if _, err := f.DB.Exec("DROP TRIGGER fail_audit"); err != nil {
		t.Fatal(err)
	}
	results := make(chan int, 2)
	for _, u := range []teamUser{first, second} {
		go func() { results <- f.request(u, "POST", "/api/invites/accept", body).Code }()
	}
	a, b := <-results, <-results
	if !(a == 200 && b == 404 || a == 404 && b == 200) {
		t.Fatalf("claim statuses %d, %d", a, b)
	}
	f.count(t, 1, "SELECT count(*) FROM team_audit WHERE action='invite_accepted' AND invite_id=?", id)
	f.count(t, 1, "SELECT count(*) FROM members WHERE workspace_id=? AND role='viewer'", owner.wid)
}

func TestTeamRevokeDuringClaim(t *testing.T) {
	f := newTeamTest(t)
	owner, viewer := f.signup(t), f.signup(t)
	id, body := f.invite(t, owner)
	claimed := make(chan int, 1)
	go func() { claimed <- f.request(viewer, "POST", "/api/invites/accept", body).Code }()
	revoked := f.request(owner, "DELETE", owner.path()+"/invites/"+id, "{}").Code
	status := <-claimed
	switch {
	case status == 200 && revoked == 404:
		f.count(t, 1, "SELECT count(*) FROM members WHERE workspace_id=? AND user_id=? AND role='viewer'", owner.wid, viewer.id)
	case status == 404 && revoked == 200:
		f.count(t, 0, "SELECT count(*) FROM members WHERE workspace_id=? AND user_id=?", owner.wid, viewer.id)
	default:
		t.Fatalf("accept status %d, revoke status %d", status, revoked)
	}
	f.count(t, 1, "SELECT count(*) FROM team_audit WHERE invite_id=? AND action IN ('invite_accepted','invite_revoked')", id)
}
