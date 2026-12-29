package cloud

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func exhaustPressureTX(s *Server, now time.Time) {
	s.Config.TXBudgetBytes = 31 * 24
	for class := range txClasses {
		s.pressure.tx[class].shared = txBucket{updated: now}
	}
}

func pressureCount(t *testing.T, db *sql.DB, want int, query string, args ...any) {
	t.Helper()
	var got int
	if err := db.QueryRow(query, args...).Scan(&got); err != nil || got != want {
		t.Fatalf("pressure row count %d, expected %d", got, want)
	}
}

func TestStoragePressureChallenges(t *testing.T) {
	f := setupOIDC(t)
	session := f.login()
	f.s.pressure.storageFull.Store(true)
	// Fill both reserves without crossing ingress rate limits. One claimed
	// row represents an exchange already talking to the issuer.
	_, err := f.s.DB.Exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<?)
 INSERT INTO auth_challenges(state_hash,browser_hash,provider,intent,consumed,expires_at)
 SELECT 'login-'||i,'browser','agentgrid','login',i=1,? FROM n`, pressureLogins+1, f.now.Unix()+500)
	if err != nil {
		t.Fatal("seed sign-in pressure")
	}
	_, err = f.s.DB.Exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<?)
 INSERT INTO auth_challenges(state_hash,browser_hash,provider,intent,expires_at)
 SELECT 'reauth-'||i,'browser','agentgrid','reauth',? FROM n`, pressureReauths, f.now.Unix()+500)
	if err != nil {
		t.Fatal("seed reauthentication pressure")
	}
	old, c := f.begin("reauth", session)
	for range 4 {
		f.begin("login", nil)
	}
	pressureCount(t, f.s.DB, pressureLogins, "SELECT count(*) FROM auth_challenges WHERE intent='login' AND consumed=0")
	pressureCount(t, f.s.DB, 1, "SELECT count(*) FROM auth_challenges WHERE state_hash='login-1'")
	pressureCount(t, f.s.DB, 0, "SELECT count(*) FROM auth_challenges WHERE state_hash='login-2'")
	pressureCount(t, f.s.DB, pressureReauths, "SELECT count(*) FROM auth_challenges WHERE intent='reauth'")
	path, next := f.begin("reauth", session)
	f.callback(old, "/?auth=invalid", c, session)
	session = f.callback(path, "/", next, session)
	f.callback(path, "/?auth=invalid", next, session)
	if !f.account(session).Fresh {
		t.Fatal("pressure prevented reauthentication")
	}
	path, c = f.begin("login", nil)
	f.callback(path+"&error=access_denied", "/?auth=cancelled", c)
	f.callback(path, "/?auth=invalid", c)
	pressureCount(t, f.s.DB, 1, "SELECT count(*) FROM auth_challenges WHERE consumed=1")
	f.now = f.now.Add(authFlowLifetime)
	f.authTime = f.now.Unix()
	f.login()
	pressureCount(t, f.s.DB, 0, "SELECT count(*) FROM auth_challenges")
}

func TestStoragePressureSessionRotation(t *testing.T) {
	f := setupOIDC(t)
	first := f.login()
	account := f.account(first)
	f.sub = "other"
	other := f.login()
	f.s.pressure.storageFull.Store(true)
	// Unknown identities cannot consume the reserve by signing up.
	f.sub = "unregistered"
	path, c := f.begin("login", nil)
	w := f.request(503, "GET", path+"&code=TESTCODE", "", c)
	if w.Header().Get("Retry-After") != "30" {
		t.Fatal("no capacity retry hint")
	}
	f.callback(path, "/?auth=invalid", c)
	pressureCount(t, f.s.DB, 2, "SELECT count(*) FROM users")
	f.sub = f.googleID
	var current *http.Cookie
	for range 6 {
		current = f.login()
	}
	f.request(401, "GET", "/api/account", "", first)
	if a := f.account(current); a.ID != account.ID || len(a.Sessions) != pressureSessions {
		t.Fatal("unbounded sessions or identity change")
	}
	f.account(other)
	// Failure after choosing the oldest session must not log anyone out.
	before := f.account(current)
	if _, err := f.s.DB.Exec(`CREATE TRIGGER stop_login BEFORE INSERT ON sessions
 BEGIN SELECT RAISE(ABORT,'test'); END`); err != nil {
		t.Fatal("create failure fixture")
	}
	path, c = f.begin("login", nil)
	f.callback(path, "/?auth=failed", c)
	if _, err := f.s.DB.Exec("DROP TRIGGER stop_login"); err != nil {
		t.Fatal("remove failure fixture")
	}
	after := f.account(current)
	if len(after.Sessions) != len(before.Sessions) {
		t.Fatal("failed login revoked a session")
	}
	for i, s := range before.Sessions {
		if after.Sessions[i].ID != s.ID {
			t.Fatal("failed login replaced a session")
		}
	}
	// A previously displayed inventory remains usable for explicit removal
	// under pressure, provided a fresh session still owns that exact scope.
	displayed := f.deletion(current)
	f.now = f.now.Add(authFreshness)
	exhaustPressureTX(f.s, f.now)
	f.request(503, "GET", "/", "")
	f.request(503, "GET", "/api/account", "", current)
	current = f.login()
	f.request(403, "DELETE", "/api/account", "{}", current)
	path, c = f.begin("reauth", current)
	f.authTime = f.now.Unix()
	current = f.callback(path, "/", c, current)
	f.request(200, "DELETE", "/api/account", displayed, current)
	pressureCount(t, f.s.DB, 1, "SELECT count(*) FROM users")
	pressureCount(t, f.s.DB, 0, "SELECT count(*) FROM sessions WHERE user_id=?", account.ID)
}

func TestStoragePressureDirectLinkAndRevoke(t *testing.T) {
	f := setupAuth(t)
	session := f.authorize("github", "login", nil)
	path, c := f.start("google", "link", session)
	f.s.pressure.storageFull.Store(true)
	f.request(503, "GET", "/auth/google/start?intent=link", "", session)
	f.request(503, "GET", path+"&code=TESTCODE", "", c, session)
	pressureCount(t, f.s.DB, 1, "SELECT count(*) FROM identities")
	id := f.account(session).Sessions[0].ID
	second := f.authorize("github", "login", nil)
	f.request(200, "DELETE", "/api/sessions/"+id, "{}", second)
	f.request(401, "GET", "/api/account", "", session)
	f.authorize("github", "reauth", second)
}

func TestStoragePressureDeliveries(t *testing.T) {
	f := newGHFixture(t)
	f.connect(f.owner, ghCallback, "connected")
	f.connect(f.viewer, "", "connected")
	f.selectRepo()
	f.poll()
	f.exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<?)
 INSERT INTO gh_deliveries(delivery,body,received) SELECT 'old-'||i,'body-'||i,? FROM n`, pressureDeliveries, f.now.Unix()-1)
	f.s.pressure.storageFull.Store(true)
	exhaustPressureTX(f.s, f.now)
	data := `{"action":"removed","installation":{"id":42,"app_id":123},"repositories_removed":[{"id":7}]}`
	f.hook("installation_repositories", "bad", data, true)
	f.hook("installation_repositories", "added", `{"action":"added","installation":{"id":42,"app_id":123}}`, false)
	pressureCount(t, f.s.DB, pressureDeliveries, "SELECT count(*) FROM gh_deliveries WHERE received<?", f.now.Unix())
	f.hook("installation_repositories", "removed", data, false)
	f.empty()
	f.hook("installation_repositories", "different", data, false)
	f.hook("github_app_authorization", "viewer", `{"action":"revoked","sender":{"id":12}}`, false)
	pressureCount(t, f.s.DB, 1, "SELECT count(*) FROM gh_grants")
	// A failed withdrawal must not spend a receipt or suppress a retry.
	deleted := `{"action":"deleted","installation":{"id":42,"app_id":123}}`
	f.exec(`CREATE TRIGGER stop_withdrawal BEFORE DELETE ON gh_links
 BEGIN SELECT RAISE(ABORT,'test'); END`)
	mac := hmac.New(sha256.New, []byte(f.s.Config.WebhookSecret))
	mac.Write([]byte(deleted))
	r := httptest.NewRequest("POST", f.s.Config.Origin+"/connect/github/webhook", strings.NewReader(deleted))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	r.Header.Set("X-GitHub-Delivery", "deleted")
	r.Header.Set("X-GitHub-Event", "installation")
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if w.Code != 503 {
		t.Fatal("acknowledged failed withdrawal")
	}
	pressureCount(t, f.s.DB, 0, "SELECT count(*) FROM gh_deliveries WHERE body=?", digest(deleted))
	f.exec("DROP TRIGGER stop_withdrawal")
	f.hook("installation", "deleted", deleted, false)
	pressureCount(t, f.s.DB, 0, "SELECT count(*) FROM gh_links")
	pressureCount(t, f.s.DB, pressureDeliveries, "SELECT count(*) FROM gh_deliveries")
	pressureCount(t, f.s.DB, 3, "SELECT count(*) FROM gh_deliveries WHERE received=?", f.now.Unix())
	pressureCount(t, f.s.DB, 1, "SELECT count(*) FROM gh_deliveries WHERE body=?", digest(data))
}
