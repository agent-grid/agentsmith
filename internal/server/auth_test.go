package server

import (
	"bytes"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/agent-grid/agentsmith/internal/api"
)

func TestSessionLifecycle(t *testing.T) {
	e := newTestEnv(t)
	e.mustStatus(http.StatusUnauthorized, "GET", "/api/ui/me", nil)
	e.mustStatus(http.StatusUnauthorized, "GET", "/api/ui/machines", nil)
	e.mustStatus(http.StatusUnauthorized, "POST", "/api/ui/login", api.LoginRequest{Password: "wrong"})

	resp, out := e.do("POST", "/api/ui/login", api.LoginRequest{Password: testPassword})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login: %d %s", resp.StatusCode, out)
	}
	if me := decode[api.Me](t, out); !me.Authenticated || me.Version == "" {
		t.Fatalf("me = %+v", me)
	}
	var c *http.Cookie
	for _, ck := range resp.Cookies() {
		if ck.Name == e.srv.sessionCookieName() {
			c = ck
		}
	}
	if c == nil || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/" || c.Secure {
		t.Fatalf("session cookie attributes wrong: %+v", c)
	}
	// Only the SHA-256 of the session id is stored.
	var n int
	if err := e.st.DB.QueryRow(`SELECT COUNT(*) FROM sessions WHERE hash = ?`, hashToken(c.Value)).Scan(&n); err != nil || n != 1 {
		t.Fatalf("stored session by hash: n=%d err=%v", n, err)
	}
	if err := e.st.DB.QueryRow(`SELECT COUNT(*) FROM sessions WHERE hash = ?`, c.Value).Scan(&n); err != nil || n != 0 {
		t.Fatalf("raw session id stored")
	}
	e.mustStatus(http.StatusOK, "GET", "/api/ui/me", nil)

	// Logout deletes the session; the old cookie no longer works.
	e.mustStatus(http.StatusNoContent, "POST", "/api/ui/logout", nil)
	req, _ := http.NewRequest("GET", e.ts.URL+"/api/ui/me", nil)
	req.AddCookie(&http.Cookie{Name: e.srv.sessionCookieName(), Value: c.Value})
	r2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if r2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("old cookie after logout: %d", r2.StatusCode)
	}

	// Sessions expire after 14 days.
	e.login()
	e.mustStatus(http.StatusOK, "GET", "/api/ui/me", nil)
	e.advance(sessionTTL + time.Minute)
	e.mustStatus(http.StatusUnauthorized, "GET", "/api/ui/me", nil)
}

func TestOriginAndContentType(t *testing.T) {
	e := newTestEnv(t)
	// Login is exempt from the session check but not from the browser boundary.
	e.mustStatus(http.StatusForbidden, "POST", "/api/ui/login", api.LoginRequest{Password: testPassword}, withoutHeader("Origin"))
	e.mustStatus(http.StatusForbidden, "POST", "/api/ui/login", api.LoginRequest{Password: testPassword}, withHeader("Origin", "https://evil.example.com"))
	e.mustStatus(http.StatusForbidden, "POST", "/api/ui/login", api.LoginRequest{Password: testPassword}, withHeader("Content-Type", "text/plain"))
	e.mustStatus(http.StatusForbidden, "POST", "/api/ui/login", api.LoginRequest{Password: testPassword}, withHeader("Content-Type", "application/x-www-form-urlencoded"))
	e.login()

	settings := decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil, withoutHeader("Origin")))
	for name, opt := range map[string]reqOpt{
		"no origin":    withoutHeader("Origin"),
		"null origin":  withHeader("Origin", "null"),
		"other origin": withHeader("Origin", "http://build-1.example.com:7878"),
		"other port":   withHeader("Origin", "http://127.0.0.1:1"),
		"no type":      withoutHeader("Content-Type"),
		"text type":    withHeader("Content-Type", "text/plain"),
	} {
		resp, out := e.do("PUT", "/api/ui/settings", settings, opt)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: status %d, want 403: %s", name, resp.StatusCode, out)
		}
	}
	for _, path := range []string{"/api/ui/logout", "/api/ui/join-tokens"} {
		if resp, _ := e.do("POST", path, "{}", withoutHeader("Origin")); resp.StatusCode != http.StatusForbidden {
			t.Errorf("POST %s without Origin: %d", path, resp.StatusCode)
		}
	}
	// Either allowed origin works: public_url's origin, or scheme://Host.
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", settings, withHeader("Content-Type", "application/json; charset=utf-8"))
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", settings, withHeader("Origin", "http://127.0.0.1:7878"))
}

func TestLoginRateLimit(t *testing.T) {
	e := newTestEnv(t)
	for i := 0; i < loginMaxFails; i++ {
		e.mustStatus(http.StatusUnauthorized, "POST", "/api/ui/login", api.LoginRequest{Password: "wrong"})
	}
	resp, out := e.do("POST", "/api/ui/login", api.LoginRequest{Password: testPassword})
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("6th attempt: %d %s", resp.StatusCode, out)
	}
	if decode[api.ErrorResponse](t, out).Error.Code != "rate_limited" {
		t.Fatalf("error code: %s", out)
	}
	e.advance(loginFailWindow)
	e.login()

	// Per IP: one address being blocked does not block another.
	l := newLoginLimiter()
	now := time.Now()
	for i := 0; i < loginMaxFails; i++ {
		if ok, _ := l.admit("192.0.2.1", now); !ok {
			t.Fatal("admitted too few")
		}
		l.done("192.0.2.1", true, now)
	}
	if ok, _ := l.admit("192.0.2.1", now); ok {
		t.Fatal("first IP not blocked")
	}
	if ok, _ := l.admit("192.0.2.2", now); !ok {
		t.Fatal("second IP blocked")
	}
	l.done("192.0.2.2", false, now)
	l.sweep(now.Add(loginFailWindow))
	if len(l.by) != 0 {
		t.Fatal("sweep kept stale entries")
	}
}

func TestLoginLimiterCountsInFlight(t *testing.T) {
	l := newLoginLimiter()
	now := time.Now()
	for i := 0; i < loginMaxFails; i++ {
		if ok, _ := l.admit("192.0.2.1", now); !ok {
			t.Fatalf("attempt %d refused", i)
		}
	}
	// Five attempts are still being checked: a sixth is refused at admission,
	// with a short Retry-After because in-flight attempts finish quickly.
	if ok, retry := l.admit("192.0.2.1", now); ok || retry <= 0 || retry > inflightRetry {
		t.Fatalf("in-flight attempts: ok=%v retry=%v", ok, retry)
	}
	// Failures recorded out of order are kept oldest first.
	l.done("192.0.2.1", true, now.Add(3*time.Second))
	l.done("192.0.2.1", true, now.Add(1*time.Second))
	l.done("192.0.2.1", true, now.Add(2*time.Second))
	l.done("192.0.2.1", false, now)
	l.done("192.0.2.1", false, now)
	st := l.by["192.0.2.1"]
	if st.inflight != 0 || len(st.fails) != 3 || !st.fails[0].Before(st.fails[1]) || !st.fails[1].Before(st.fails[2]) {
		t.Fatalf("state: %+v", st)
	}
	// The oldest failure leaving the window frees exactly one slot.
	later := now.Add(loginFailWindow + time.Second + 500*time.Millisecond)
	if ok, _ := l.admit("192.0.2.1", later); !ok {
		t.Fatal("slot not freed")
	}
}

func TestLoginRateLimitParallel(t *testing.T) {
	e := newTestEnv(t)
	const n = 20
	codes := make(chan int, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest("POST", e.ts.URL+"/api/ui/login", strings.NewReader(`{"password":"wrong"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", e.ts.URL)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Error(err)
				return
			}
			resp.Body.Close()
			codes <- resp.StatusCode
		}()
	}
	wg.Wait()
	close(codes)
	unauthorized := 0
	for c := range codes {
		if c == http.StatusUnauthorized {
			unauthorized++
		} else if c != http.StatusTooManyRequests {
			t.Errorf("status %d", c)
		}
	}
	if unauthorized > loginMaxFails {
		t.Fatalf("%d parallel attempts reached the password check, want ≤ %d", unauthorized, loginMaxFails)
	}
}

func TestPasswordResetLogsOutAtomically(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	e.mustStatus(http.StatusOK, "GET", "/api/ui/me", nil)
	if err := setAdminPassword(t.Context(), e.st, "another-password-9"); err != nil {
		t.Fatal(err)
	}
	e.mustStatus(http.StatusUnauthorized, "GET", "/api/ui/me", nil)
	e.mustStatus(http.StatusUnauthorized, "POST", "/api/ui/login", api.LoginRequest{Password: testPassword})
	e.mustStatus(http.StatusOK, "POST", "/api/ui/login", api.LoginRequest{Password: "another-password-9"})

	// The hash write and the session purge share one transaction: when the
	// purge cannot run, the password does not change either.
	if _, err := e.st.DB.Exec(`CREATE TRIGGER block_purge BEFORE DELETE ON sessions BEGIN SELECT RAISE(ABORT, 'blocked'); END`); err != nil {
		t.Fatal(err)
	}
	if err := setAdminPassword(t.Context(), e.st, "third-password-77"); err == nil {
		t.Fatal("reset succeeded although the session purge failed")
	}
	if _, err := e.st.DB.Exec(`DROP TRIGGER block_purge`); err != nil {
		t.Fatal(err)
	}
	e.mustStatus(http.StatusOK, "GET", "/api/ui/me", nil)
	h, _, _ := e.st.AdminPasswordHash(t.Context())
	if bcrypt.CompareHashAndPassword([]byte(h), []byte("another-password-9")) != nil {
		t.Fatal("password changed without the purge")
	}
}

// A reset that commits between a login's bcrypt check and its session insert
// must leave that login without a session (#27).
func TestLoginRacingPasswordResetGetsNoSession(t *testing.T) {
	e := newTestEnv(t)
	resets := 0
	e.srv.loginVerified = func() {
		resets++
		if err := setAdminPassword(t.Context(), e.st, "another-password-9"); err != nil {
			t.Error(err)
		}
	}
	resp, _ := e.do("POST", "/api/ui/login", api.LoginRequest{Password: testPassword})
	if resp.StatusCode != http.StatusUnauthorized || resets != 1 {
		t.Fatalf("login racing a reset: status %d after %d resets, want 401 after 1", resp.StatusCode, resets)
	}
	for _, c := range resp.Cookies() {
		if c.Name == e.srv.sessionCookieName() && c.Value != "" {
			t.Fatal("a session cookie was issued for the old password")
		}
	}
	var sessions int
	if err := e.st.DB.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if sessions != 0 {
		t.Fatalf("%d sessions survived the reset, want 0", sessions)
	}
	e.mustStatus(http.StatusUnauthorized, "GET", "/api/ui/me", nil)

	// Without an interleaved reset the same seam lets the login through.
	e.srv.loginVerified = func() {}
	e.mustStatus(http.StatusOK, "POST", "/api/ui/login", api.LoginRequest{Password: "another-password-9"})
	e.mustStatus(http.StatusOK, "GET", "/api/ui/me", nil)
}

func TestNullBodiesRejected(t *testing.T) {
	e := newTestEnv(t)
	e.mustStatus(http.StatusBadRequest, "POST", "/api/ui/login", "null")
	e.login()
	for _, c := range []struct{ method, path string }{
		{"POST", "/api/ui/join-tokens"}, {"PUT", "/api/ui/settings"}, {"PUT", "/api/ui/settings/github-token"},
		{"PATCH", "/api/ui/machines/m_x"}, {"POST", "/api/agent/v1/enroll"},
	} {
		for _, body := range []string{"null", "[]", `"x"`, "1"} {
			if resp, out := e.do(c.method, c.path, body); resp.StatusCode != http.StatusBadRequest {
				t.Errorf("%s %s %s: %d %s", c.method, c.path, body, resp.StatusCode, out)
			}
		}
	}
	er := e.mustEnroll()
	if code, _ := e.heartbeat(er.AgentToken, "null"); code != http.StatusBadRequest {
		t.Fatalf("null heartbeat: %d", code)
	}
}

func TestWriteJSONEncodingFailure(t *testing.T) {
	rec := httptest.NewRecorder()
	writeJSON(rec, http.StatusOK, map[string]float64{"x": math.Inf(1)})
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), `"internal"`) {
		t.Fatalf("got %d %q", rec.Code, rec.Body.String())
	}
}

func TestTokensStoredOnlyAsHashes(t *testing.T) {
	e := newTestEnv(t)
	jt := e.joinToken(api.JoinTokenRequest{Uses: 2})
	code, er := e.enroll(jt.Token)
	if code != http.StatusOK {
		t.Fatalf("enroll %d", code)
	}
	if len(jt.Token) != len("asj_")+52 || len(er.AgentToken) != len("asa_")+52 {
		t.Fatalf("token lengths: %d %d", len(jt.Token), len(er.AgentToken))
	}
	var n int
	if err := e.st.DB.QueryRow(`SELECT COUNT(*) FROM join_tokens WHERE hash = ?`, hashToken(jt.Token)).Scan(&n); err != nil || n != 1 {
		t.Fatalf("join token by hash: %d %v", n, err)
	}
	if err := e.st.DB.QueryRow(`SELECT COUNT(*) FROM machines WHERE token_hash = ?`, hashToken(er.AgentToken)).Scan(&n); err != nil || n != 1 {
		t.Fatalf("agent credential by hash: %d %v", n, err)
	}
	// No raw token anywhere in the database files.
	for _, suffix := range []string{"", "-wal"} {
		b, err := os.ReadFile(filepath.Join(e.srv.Cfg.DataDir, dbFileName) + suffix)
		if err != nil {
			continue
		}
		for _, tok := range []string{jt.Token, er.AgentToken} {
			if bytes.Contains(b, []byte(tok)) {
				t.Fatalf("raw token found in database file %q", dbFileName+suffix)
			}
		}
	}
	if hashToken("asa_TESTTOKEN") == hashToken("asa_TESTTOKEO") || len(hashToken("x")) != 64 {
		t.Fatal("hashToken is not a sha256 hex")
	}
}

func TestSecurityHeaders(t *testing.T) {
	e := newTestEnv(t)
	for _, path := range []string{"/", "/healthz", "/api/ui/me", "/api/nope"} {
		resp, _ := e.do("GET", path, nil)
		h := resp.Header
		if h.Get("X-Content-Type-Options") != "nosniff" || h.Get("X-Frame-Options") != "DENY" ||
			h.Get("Referrer-Policy") != "no-referrer" || h.Get("Content-Security-Policy") != csp {
			t.Errorf("%s: missing security headers: %v", path, h)
		}
	}
}

func TestGeneratedPasswords(t *testing.T) {
	if len(passwordAlphabet) != 57 {
		t.Fatalf("alphabet has %d characters", len(passwordAlphabet))
	}
	for _, c := range "0O1lI" {
		if bytes.ContainsRune([]byte(passwordAlphabet), c) {
			t.Fatalf("alphabet contains look-alike %q", c)
		}
	}
	a, _ := generatePassword()
	b, _ := generatePassword()
	if len(a) != passwordLen || a == b {
		t.Fatalf("passwords %d chars, distinct=%v", len(a), a != b)
	}
}

// Two dashboards on one host (production on 7878, a preview on 7879) must
// not share a session cookie: browsers scope cookies by host, not port.
func TestSessionCookieNamePerPort(t *testing.T) {
	for listen, want := range map[string]string{
		"127.0.0.1:7878":   "as_session",
		"0.0.0.0:7878":     "as_session",
		"[::1]:7878":       "as_session",
		"127.0.0.1:7879":   "as_session_7879",
		"100.64.0.9:18431": "as_session_18431",
		"":                 "as_session",
		"no-port":          "as_session",
		"127.0.0.1:http":   "as_session",
	} {
		if got := cookieNameFor(listen); got != want {
			t.Errorf("cookieNameFor(%q) = %q, want %q", listen, got, want)
		}
	}

	// Login sets the port's name; logout clears it; only that name is read.
	e := newTestEnv(t)
	name := e.srv.sessionCookieName()
	if name == sessionCookie {
		t.Fatalf("test server on a random port still uses %q", name)
	}
	resp, out := e.do("POST", "/api/ui/login", api.LoginRequest{Password: testPassword})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login: %d %s", resp.StatusCode, out)
	}
	var value string
	for _, c := range resp.Cookies() {
		if c.Name == sessionCookie {
			t.Fatal("login set the default-port cookie name")
		}
		if c.Name == name {
			value = c.Value
		}
	}
	if value == "" {
		t.Fatalf("no %s cookie", name)
	}
	get := func(cookie string) int {
		req, _ := http.NewRequest("GET", e.ts.URL+"/api/ui/me", nil)
		req.AddCookie(&http.Cookie{Name: cookie, Value: value})
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		return r.StatusCode
	}
	if got := get(name); got != http.StatusOK {
		t.Fatalf("own cookie: %d", got)
	}
	if got := get(sessionCookie); got != http.StatusUnauthorized {
		t.Fatalf("the other port's cookie name was accepted: %d", got)
	}
	resp, _ = e.do("POST", "/api/ui/logout", nil)
	cleared := false
	for _, c := range resp.Cookies() {
		if c.Name == name && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Fatalf("logout did not clear %s", name)
	}
}
