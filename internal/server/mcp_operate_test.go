package server

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
)

const operateSettingsPath = "/api/ui/settings/mcp-operate"

func TestMCPOperateAccess(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	logs := e.captureLogs()
	on, off := true, false
	toggle := api.MCPOperateUpdate{Enabled: &on, Password: testPassword}
	e.mustStatus(401, "PUT", operateSettingsPath, toggle)
	e.login()
	e.mustStatus(403, "PUT", operateSettingsPath, toggle, withoutHeader("Origin"))
	e.mustStatus(401, "PUT", operateSettingsPath, api.MCPOperateUpdate{Enabled: &on, Password: "TEST_WRONG_PASSWORD"})
	e.mustStatus(400, "PUT", operateSettingsPath, api.MCPOperateUpdate{Password: testPassword})

	req := api.APITokenCreate{Name: "build agent", Scope: store.APIScopeOperate, Tools: []string{"drain_machine"}, Password: testPassword}
	e.mustStatus(400, "POST", "/api/ui/api-tokens", req)
	_, read := e.apiToken("observer")

	// General settings edits can neither enable nor disable operate.
	settings := decode[api.Settings](t, e.mustStatus(200, "GET", "/api/ui/settings", nil))
	if settings.MCPOperate {
		t.Fatal("operate was enabled by default")
	}
	settings.MCPOperate = true
	if got := decode[api.Settings](t, e.mustStatus(200, "PUT", "/api/ui/settings", settings)); got.MCPOperate {
		t.Fatal("general settings enabled operate")
	}
	e.mustStatus(204, "PUT", operateSettingsPath, toggle)
	e.mustStatus(204, "PUT", operateSettingsPath, toggle)
	settings.MCPOperate = false
	if got := decode[api.Settings](t, e.mustStatus(200, "PUT", "/api/ui/settings", settings)); !got.MCPOperate {
		t.Fatal("general settings disabled operate")
	}

	for _, bad := range []api.APITokenCreate{
		{Scope: store.APIScopeRead, Tools: req.Tools},
		{Scope: store.APIScopeOperate},
		{Scope: store.APIScopeOperate, Tools: []string{"list_machines"}},
		{Scope: store.APIScopeOperate, Tools: []string{"drain_machine", "drain_machine"}},
		{Scope: store.APIScopeOperate, Tools: []string{"ask_TESTTOKEN"}},
		{Scope: store.APIScopeOperate, Tools: req.Tools, ExpiresDays: 90},
		{Scope: store.APIScopeOperate, Tools: req.Tools, ExpiresDays: 365},
	} {
		bad.Name, bad.Password = req.Name, testPassword
		out := e.mustStatus(400, "POST", "/api/ui/api-tokens", bad)
		if strings.Contains(string(out), "ask_TESTTOKEN") {
			t.Fatal("invalid grant echoed")
		}
	}
	req.Password = "TEST_WRONG_PASSWORD"
	e.mustStatus(401, "POST", "/api/ui/api-tokens", req)
	req.Password = testPassword
	resp, raw := e.do("POST", "/api/ui/api-tokens", req)
	if resp.StatusCode != 200 || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("operate create: HTTP %d", resp.StatusCode)
	}
	op := decode[api.APITokenCreated](t, raw)
	if op.Scope != store.APIScopeOperate || !slices.Equal(op.Tools, req.Tools) || op.ExpiresAt.Sub(op.CreatedAt) != 7*24*time.Hour {
		t.Fatal("wrong scope, grants or default expiry")
	}
	req.ExpiresDays = 30
	longer := decode[api.APITokenCreated](t, e.mustStatus(200, "POST", "/api/ui/api-tokens", req))
	if longer.ExpiresAt.Sub(longer.CreatedAt) != 30*24*time.Hour {
		t.Fatal("wrong explicit expiry")
	}

	list := func(token string) string {
		t.Helper()
		res, out := e.mcpDo(token, listTools)
		if res.StatusCode != 200 || !strings.Contains(string(out), "list_machines") {
			t.Fatalf("expected a valid read catalog, HTTP %d", res.StatusCode)
		}
		return string(out)
	}
	if slices.ContainsFunc(e.srv.mcp.srv.Tools, func(tool mcp.Tool) bool { return mcp.IsOperateTool(tool.Name) }) {
		t.Fatal("a planned tool is registered in production")
	}

	// Test-only tools exercise the real HTTP auth, listing and dispatch.
	var ran atomic.Int32
	stub := func(name string, access mcp.ToolAccess) mcp.Tool {
		return mcp.Tool{Name: name, Access: access, InputSchema: mcp.Obj(map[string]mcp.Schema{"machine": mcp.Str("")}), OutputSchema: mcp.Obj(nil),
			Call: func(ctx context.Context, args json.RawMessage) (any, int, error) {
				actor, id := mcp.OperateActor(ctx)
				if actor != "mcp:"+op.ID || id != op.ID {
					t.Error("operate call did not carry its audit identity")
				}
				ran.Add(1)
				return struct{}{}, 0, nil
			}}
	}
	e.srv.mcp.srv.Tools = append(e.srv.mcp.srv.Tools,
		stub("drain_machine", mcp.OperateWriteTool),
		stub("undrain_machine", mcp.OperateWriteTool),
		stub("get_join_command", mcp.OperateReadTool),
		stub("create_join_command", mcp.ReadTool), // misclassified
		stub("unclassified", 0),
	)
	call := func(token, name string) string {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": name, "arguments": map[string]string{"machine": "ask_TESTTOKEN"}}})
		res, out := e.mcpDo(token, string(body))
		if res.StatusCode != 200 {
			t.Fatalf("unexpected call status %d", res.StatusCode)
		}
		return string(out)
	}
	unknown := call(read, "typo")
	if !strings.Contains(unknown, `"code":-32602`) {
		t.Fatal("typo did not return unknown tool")
	}
	for _, check := range []struct {
		token, hidden string
	}{
		{read, "drain_machine"}, {op.Token, "undrain_machine"}, {op.Token, "get_join_command"},
		{op.Token, "create_join_command"}, {op.Token, "unclassified"},
	} {
		if strings.Contains(list(check.token), `"name":"`+check.hidden+`"`) || call(check.token, check.hidden) != unknown {
			t.Errorf("tool %s was visible or callable without access", check.hidden)
		}
	}
	if ran.Load() != 0 {
		t.Fatal("a refused handler ran")
	}
	if visible := list(op.Token); !strings.Contains(visible, `"name":"drain_machine"`) || !strings.Contains(call(op.Token, "drain_machine"), `"isError":false`) {
		t.Fatal("opted-in token could not list and call its granted tool")
	}
	toggle.Enabled = &off
	e.mustStatus(204, "PUT", operateSettingsPath, toggle)
	if strings.Contains(list(op.Token), "drain_machine") || call(op.Token, "drain_machine") != unknown {
		t.Fatal("opt-out did not take effect on the next request")
	}
	e.mustStatus(400, "POST", "/api/ui/api-tokens", req)
	toggle.Enabled = &on
	e.mustStatus(204, "PUT", operateSettingsPath, toggle)
	if !strings.Contains(list(op.Token), "drain_machine") || ran.Load() != 1 {
		t.Fatal("re-enabling did not restore the original grants")
	}
	e.advance(7 * 24 * time.Hour)
	if res, _ := e.mcpDo(op.Token, listTools); res.StatusCode != 401 {
		t.Fatal("operate token worked at its expiry")
	}
	if err := setAdminPassword(t.Context(), e.st, "TEST_NEW_PASSWORD"); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{read, longer.Token} {
		if res, _ := e.mcpDo(token, listTools); res.StatusCode != 401 {
			t.Fatal("password reset did not revoke a token")
		}
	}
	e.mustStatus(401, "PUT", operateSettingsPath, toggle)

	audit, err := e.st.APITokenAudit(t.Context())
	if err != nil || len(audit) != 6 || audit[1].Actor != store.ActorDashboard ||
		!strings.Contains(audit[1].Detail, `"scope":"operate","tools":["drain_machine"]`) {
		t.Fatal("unexpected token audit rows")
	}
	var toggles int
	if err := e.st.DB.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM audit_log WHERE action = ?", store.AuditMCPOperateChanged).
		Scan(&toggles); err != nil || toggles != 3 {
		t.Fatalf("expected three actual opt-in changes, got %d: %v", toggles, err)
	}
	for _, secret := range []string{op.Token, longer.Token, testPassword, "TEST_WRONG_PASSWORD", "ask_TESTTOKEN"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatal("credential or raw argument in logs")
		}
		for _, row := range audit {
			if strings.Contains(row.Detail, secret) {
				t.Fatal("credential or raw argument in audit")
			}
		}
	}
	if !strings.Contains(logs.String(), "reason=tool_not_granted") {
		t.Fatal("refused operate call was not logged")
	}
}

func TestMCPOperateCLI(t *testing.T) {
	dir := initForTest(t)
	st, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	create := []string{"api-token", "create", "--data-dir", dir, "--name", "build agent", "--scope", "operate",
		"--tools", "drain_machine, get_join_command", "--json"}
	if err := newTestCLI("").main(create); err == nil {
		t.Fatal("CLI issued an operate token before opt-in")
	}
	for _, state := range []string{"on", "off"} {
		if err := newTestCLI("").main([]string{"mcp-operate", state, "--data-dir", dir}); err != nil {
			t.Fatal(err)
		}
		enabled, err := st.MCPOperateEnabled(t.Context())
		if err != nil || enabled != (state == "on") {
			t.Fatal("a separate database handle did not see the toggle")
		}
		c := newTestCLI("")
		err = c.main(create)
		if state == "off" {
			if err == nil || c.out.Len() != 0 {
				t.Fatal("CLI issued an operate token after opt-out")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		row := decode[apiTokenJSON](t, c.out.Bytes())
		if row.Scope != store.APIScopeOperate || !slices.Equal(row.Tools, []string{"drain_machine", "get_join_command"}) ||
			row.ExpiresAt.Sub(row.CreatedAt) != 7*24*time.Hour || !strings.HasPrefix(row.Token, "ask_") ||
			strings.Contains(c.errOut.String(), row.Token) {
			t.Fatal("unexpected CLI token output")
		}
	}
}

func TestMCPOperateDemoIsolated(t *testing.T) {
	demo := newTestEnvWith(t, func(c *Config) { c.Demo = true })
	other := newTestEnv(t)
	demo.login()
	enabled := true
	demo.mustStatus(204, "PUT", operateSettingsPath, api.MCPOperateUpdate{Enabled: &enabled, Password: testPassword})
	req := api.APITokenCreate{Name: "demo agent", Scope: store.APIScopeOperate, Tools: []string{"drain_machine"}, Password: testPassword}
	for range demoMaxAPITokens {
		op := decode[api.APITokenCreated](t, demo.mustStatus(200, "POST", "/api/ui/api-tokens", req))
		if op.ExpiresAt.Sub(op.CreatedAt) != demoAPITokenTTL {
			t.Fatal("demo operate token did not expire in one day")
		}
		if res, _ := demo.mcpDo(op.Token, listTools); res.StatusCode != 200 {
			t.Fatal("demo token was refused locally")
		}
		if res, _ := other.mcpDo(op.Token, listTools); res.StatusCode != 401 {
			t.Fatal("demo token authenticated to another store")
		}
	}
	demo.mustStatus(409, "POST", "/api/ui/api-tokens", req)
	if enabled, err := other.st.MCPOperateEnabled(t.Context()); enabled || err != nil {
		t.Fatal("demo opt-in escaped its database")
	}
	if _, _, err := other.srv.createAPIToken(t.Context(), req, store.ActorCLI, ""); !errors.Is(err, store.ErrMCPOperateDisabled) {
		t.Fatal("other store could create an operate token")
	}
}
