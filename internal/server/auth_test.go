package server

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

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
		if ck.Name == sessionCookie {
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
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: c.Value})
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
		l.fail("192.0.2.1", now)
	}
	if b, _ := l.blocked("192.0.2.1", now); !b {
		t.Fatal("first IP not blocked")
	}
	if b, _ := l.blocked("192.0.2.2", now); b {
		t.Fatal("second IP blocked")
	}
	l.sweep(now.Add(loginFailWindow))
	if len(l.fails) != 0 {
		t.Fatal("sweep kept stale entries")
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
