package cloud

import (
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A ping on an empty workspace deliberately no longer creates a file.
// Tests for existing, disconnected or restored fleets must supply one.
func seedStoredFleet(t *testing.T, s *Server, id string) {
	t.Helper()
	var owner string
	if err := s.DB.QueryRow("SELECT coalesce(min(user_id),?) FROM members WHERE workspace_id=? AND role='owner'", id, id).Scan(&owner); err != nil {
		t.Fatal("seed fleet owner")
	}
	db, err := database(t.Context(), fleetDBPath(s.Config.DataDir, id), boundSchema(id, owner))
	if err != nil || db.Close() != nil {
		t.Fatal("seed existing fleet")
	}
}

func TestStorageFairLazyRead(t *testing.T) {
	f := newTeamTest(t)
	owner, viewer := f.signup(t), f.signup(t)
	_, body := f.invite(t, owner)
	f.check(t, viewer, "POST", "/api/invites/accept", body, 200)
	for range 3 {
		for _, u := range []teamUser{owner, viewer} {
			w := f.request(u, "GET", owner.path()+"/devices", "")
			if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"devices":[]}` {
				t.Fatal("incorrect empty fleet")
			}
			f.check(t, u, "GET", owner.path()+"/devices/"+randomID(), "", 404)
		}
	}
	f.check(t, owner, "GET", owner.path()+"/export", "", 200)
	f.pressure.storageFull.Store(true)
	f.check(t, owner, "GET", owner.path()+"/devices", "", 200)
	f.check(t, owner, "DELETE", owner.path()+"/devices/"+randomID(), "{}", 404)
	f.check(t, owner, "DELETE", owner.path()+"/github", "{}", 200)
	if err := f.fleet(t.Context(), owner.wid, func(db *sql.DB) error {
		if _, err := db.Exec("DELETE FROM devices"); err == nil {
			t.Error("unexpected write to an ephemeral fleet")
		}
		return nil
	}); err != nil {
		t.Fatal("empty fleet unavailable")
	}
	if entries, err := os.ReadDir(filepath.Join(f.Config.DataDir, "fleets")); err != nil || len(entries) != 0 {
		t.Fatal("empty reads or revocation created files")
	}
	f.check(t, owner, "DELETE", owner.path(), "{}", 200)
}

func TestStorageFairFirstEnrollment(t *testing.T) {
	f := newDeviceFixture(t)
	path := fleetDBPath(f.s.Config.DataDir, f.wid)
	f.check(f.request("GET", f.ws("/devices"), f.cookie, nil), 200, nil)
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("file allocated before first enrollment")
	}
	d := f.pair("personal")
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		t.Fatal("missing durable enrollment")
	}
	f.check(f.request("GET", f.ws("/devices/"+d.DeviceID), f.cookie, nil), 200, nil)
	f.check(f.request("DELETE", f.ws("/devices/"+d.DeviceID), f.cookie, nil), 200, nil)
	f.check(f.request("DELETE", f.ws(""), f.cookie, nil), 200, nil)
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("retained deleted fleet")
	}
}

const workspaceRequest = `{"name":"Build team"}`

func checkWorkspaceRetry(t *testing.T, w *httptest.ResponseRecorder, seconds string) {
	t.Helper()
	if w.Code != 429 || w.Header().Get("Retry-After") != seconds || strings.TrimSpace(w.Body.String()) != `{"error":"rate_limited"}` {
		t.Fatalf("unexpected workspace backpressure, status %d", w.Code)
	}
}

func TestStorageFairOwnerBurst(t *testing.T) {
	f := newTeamTest(t)
	owner, other := f.signup(t), f.signup(t)
	// A second login must share the first login's creation budget.
	another := owner
	another.session = secret()
	if _, err := f.DB.Exec(`INSERT INTO sessions(id,user_id,token_hash,created_at,expires_at,authenticated_at)
 VALUES(?,?,?,?,?,?)`, randomID(), owner.id, digest(another.session), f.now.Unix(), f.now.Add(authLifetime).Unix(), f.now.Unix()); err != nil {
		t.Fatal("create second session")
	}
	results := make(chan *httptest.ResponseRecorder, 16)
	for i := range cap(results) {
		u := owner
		if i%2 == 0 {
			u = another
		}
		go func() { results <- f.request(u, "POST", "/api/workspaces", workspaceRequest) }()
	}
	success := 0
	for range cap(results) {
		w := <-results
		if w.Code == 200 {
			success++
			continue
		}
		checkWorkspaceRetry(t, w, "60")
	}
	if success != 4 {
		t.Fatalf("admitted %d extra workspaces", success)
	}
	f.count(t, 5, "SELECT count(*) FROM members WHERE user_id=?", owner.id)
	f.check(t, other, "POST", "/api/workspaces", workspaceRequest, 200)
	f.check(t, owner, "DELETE", owner.path(), "{}", 200)
	// A restart must retain the budget, including after a deletion. Reopen
	// a version-one control store without the new index to exercise upgrades.
	if _, err := f.DB.Exec("DROP INDEX team_audit_creation"); err != nil || f.DB.Close() != nil {
		t.Fatal("prepare previous control schema")
	}
	db, err := openControl(t.Context(), f.Config.DataDir)
	if err != nil {
		t.Fatal("reopen control")
	}
	t.Cleanup(func() { _ = db.Close() })
	f.DB = db
	f.handler = f.Handler()
	f.count(t, 1, "SELECT count(*) FROM sqlite_master WHERE type='index' AND name='team_audit_creation'")
	f.now = f.now.Add(59 * time.Second)
	checkWorkspaceRetry(t, f.request(owner, "POST", "/api/workspaces", workspaceRequest), "1")
	f.now = f.now.Add(time.Second)
	f.check(t, owner, "POST", "/api/workspaces", workspaceRequest, 200)
}

func TestStorageFairSustainedGrowth(t *testing.T) {
	f := newTeamTest(t)
	owner, other := f.signup(t), f.signup(t)
	first := f.now
	for i := 1; i < 30; i++ {
		if i%5 == 0 {
			f.now = f.now.Add(time.Minute)
		}
		f.check(t, owner, "POST", "/api/workspaces", workspaceRequest, 200)
	}
	f.now = f.now.Add(time.Minute)
	checkWorkspaceRetry(t, f.request(owner, "POST", "/api/workspaces", workspaceRequest), "86040")
	f.check(t, other, "POST", "/api/workspaces", workspaceRequest, 200)
	_, body := f.invite(t, other)
	f.check(t, owner, "POST", "/api/invites/accept", body, 200)
	f.now = first.Add(24 * time.Hour)
	f.check(t, owner, "POST", "/api/workspaces", workspaceRequest, 200)
	f.count(t, 31, "SELECT count(*) FROM members WHERE role='owner' AND user_id=?", owner.id)
}

func TestStorageFairWorkspaceName(t *testing.T) {
	f := newTeamTest(t)
	owner := f.signup(t)
	check := func(name string, status int) {
		t.Helper()
		body, err := json.Marshal(map[string]string{"name": name})
		if err != nil {
			t.Fatal("encode name")
		}
		reply := f.check(t, owner, "POST", "/api/workspaces", string(body), status)
		if status == 400 && reply.Error != "invalid_name" {
			t.Fatal("wrong rejection")
		}
	}
	for _, name := range []string{"Group (asa_TESTTOKEN)", "Team /join/example", strings.Repeat("z", 43),
		"Team (" + strings.Repeat("a_-", 15) + ")", strings.Repeat("界", 81), "a\u202eb"} {
		check(name, 400)
	}
	f.count(t, 1, "SELECT count(*) FROM workspaces")
	check(strings.Repeat("x", 42), 200)
	check(strings.Repeat("界", 80), 200)
}
