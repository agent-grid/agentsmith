package server

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

func TestAPITokenUI(t *testing.T) {
	e := newTestEnv(t)
	logs := e.captureLogs()
	// Session required.
	e.mustStatus(http.StatusUnauthorized, "GET", "/api/ui/api-tokens", nil)
	e.login()

	list := decode[api.List[api.APIToken]](t, e.mustStatus(200, "GET", "/api/ui/api-tokens", nil))
	if len(list.Items) != 0 {
		t.Fatalf("list: %+v", list)
	}
	// Wrong password: 401 wrong_password, and the session survives.
	resp, body := e.do("POST", "/api/ui/api-tokens", api.APITokenCreate{Name: "claude", Password: "nope-nope"})
	if resp.StatusCode != 401 || !strings.Contains(string(body), `"wrong_password"`) {
		t.Fatalf("wrong password: %d %s", resp.StatusCode, body)
	}
	e.mustStatus(200, "GET", "/api/ui/me", nil)
	// Bad requests.
	for _, req := range []api.APITokenCreate{
		{Name: "", Password: testPassword},
		{Name: strings.Repeat("n", 65), Password: testPassword},
		{Name: "ok", Scope: "operate", Password: testPassword},
		{Name: "ok", ExpiresDays: 7, Password: testPassword},
		{Name: "ok", ExpiresDays: -1, Password: testPassword},
	} {
		e.mustStatus(400, "POST", "/api/ui/api-tokens", req)
	}
	// Create: shown once, no-store, the MCP URL.
	resp, body = e.do("POST", "/api/ui/api-tokens", api.APITokenCreate{Name: "claude", ExpiresDays: 365, Password: testPassword})
	if resp.StatusCode != 200 || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("create: %d %q %s", resp.StatusCode, resp.Header.Get("Cache-Control"), body)
	}
	c := decode[api.APITokenCreated](t, body)
	if !strings.HasPrefix(c.Token, "ask_") || c.MCPURL != "http://127.0.0.1:7878/mcp" || c.State != api.APITokenActive || !c.New ||
		c.ExpiresAt.Sub(c.CreatedAt) != 365*24*time.Hour || c.Scope != "read" {
		t.Fatalf("created: %+v", c)
	}
	// The list never holds the token.
	raw := e.mustStatus(200, "GET", "/api/ui/api-tokens", nil)
	if strings.Contains(string(raw), c.Token) || strings.Contains(string(raw), `"token"`) {
		t.Fatalf("list holds the token: %s", raw)
	}
	// It works on /mcp, and the card then shows its last use.
	if resp, _ := e.mcpDo(c.Token, listTools); resp.StatusCode != 200 {
		t.Fatal("token refused")
	}
	list = decode[api.List[api.APIToken]](t, e.mustStatus(200, "GET", "/api/ui/api-tokens", nil))
	if list.Items[0].LastUsedAt == nil || list.Items[0].LastUsedIP == "" {
		t.Fatalf("last use: %+v", list.Items[0])
	}
	// New for 24 hours only.
	e.advance(25 * time.Hour)
	list = decode[api.List[api.APIToken]](t, e.mustStatus(200, "GET", "/api/ui/api-tokens", nil))
	if list.Items[0].New {
		t.Fatal("still new after a day")
	}
	// Revoke: 204, idempotent, then 401 on /mcp and "revoked" in the list.
	for range 2 {
		e.mustStatus(204, "DELETE", "/api/ui/api-tokens/"+c.ID, nil)
	}
	e.mustStatus(404, "DELETE", "/api/ui/api-tokens/nope", nil)
	if resp, _ := e.mcpDo(c.Token, listTools); resp.StatusCode != 401 {
		t.Fatal("revoked token accepted")
	}
	list = decode[api.List[api.APIToken]](t, e.mustStatus(200, "GET", "/api/ui/api-tokens", nil))
	if list.Items[0].State != api.APITokenRevoked {
		t.Fatalf("state: %+v", list.Items[0])
	}
	// The browser boundary applies: no Origin, no create.
	resp, _ = e.do("POST", "/api/ui/api-tokens", api.APITokenCreate{Name: "x", Password: testPassword}, withoutHeader("Origin"))
	if resp.StatusCode != 403 {
		t.Fatalf("cross-origin create: %d", resp.StatusCode)
	}
	// Audit rows, and nothing secret in the log.
	audit, _ := e.st.APITokenAudit(context.Background())
	if len(audit) != 2 || audit[0].Actor != store.ActorDashboard {
		t.Fatalf("audit: %+v", audit)
	}
	if strings.Contains(logs.String(), c.Token[4:]) || strings.Contains(logs.String(), testPassword) {
		t.Fatal("secret in the log")
	}
}

func TestAPITokenWrongPasswordLimited(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	for i := range loginMaxFails {
		if resp, _ := e.do("POST", "/api/ui/api-tokens", api.APITokenCreate{Name: "x", Password: "nope-nope"}); resp.StatusCode != 401 {
			t.Fatalf("attempt %d: %d", i, resp.StatusCode)
		}
	}
	// The login limiter counted them: even the right password waits now.
	resp, _ := e.do("POST", "/api/ui/api-tokens", api.APITokenCreate{Name: "x", Password: testPassword})
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("after %d wrong passwords: %d", loginMaxFails, resp.StatusCode)
	}
}

func TestAPITokenDemoLimits(t *testing.T) {
	e := newTestEnvWith(t, func(c *Config) { c.Demo = true })
	e.login()
	for i := range demoMaxAPITokens {
		c := decode[api.APITokenCreated](t, e.mustStatus(200, "POST", "/api/ui/api-tokens", api.APITokenCreate{Name: "demo", ExpiresDays: 365, Password: testPassword}))
		if c.ExpiresAt.Sub(c.CreatedAt) != demoAPITokenTTL {
			t.Fatalf("token %d expires after %v", i, c.ExpiresAt.Sub(c.CreatedAt))
		}
	}
	e.mustStatus(409, "POST", "/api/ui/api-tokens", api.APITokenCreate{Name: "demo", Password: testPassword})
}
