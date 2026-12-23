package server

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
)

const (
	createJoin = "create_join_command"
	getJoin    = "get_join_command"
	revokeJoin = "revoke_join_command"
)

func joinTestCode(t *testing.T, sc map[string]any) string {
	t.Helper()
	code := regexp.MustCompile(`asc_[a-z2-7]{16}`).FindString(sc["full_command"].(string))
	if !ascTokenRE.MatchString(code) {
		t.Fatal("missing short code")
	}
	return code
}

// Only the exact dashboard commands may carry this one secret. Check the
// text mirror before removing those fields from the all-tools leak scan.
func scrubJoinResult(t *testing.T, res map[string]any, base string) string {
	t.Helper()
	sc := res["structuredContent"].(map[string]any)
	code := joinTestCode(t, sc)
	content := res["content"].([]any)
	if len(content) != 1 {
		t.Fatal("unexpected create content")
	}
	block := content[0].(map[string]any)
	var mirror map[string]any
	if json.Unmarshal([]byte(block["text"].(string)), &mirror) != nil || !reflect.DeepEqual(mirror, sc) {
		t.Fatal("join text differs from structured result")
	}
	for k, want := range map[string]string{
		"command":            shortJoinCommand(base, code),
		"full_command":       joinCommand(base, code),
		"powershell_command": powerShellCommand(base, code, true),
	} {
		if want == "" || sc[k] != want {
			t.Fatalf("unexpected dashboard command in %s", k)
		}
		delete(sc, k)
	}
	delete(block, "text")
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), pathCode(code)) {
		t.Fatal("code outside approved commands")
	}
	return code
}

func (e *testEnv) joinAudit() []store.AuditRow {
	e.t.Helper()
	rows, err := e.st.AuditLog(e.t.Context(), "")
	if err != nil {
		e.t.Fatal(err)
	}
	var out []store.AuditRow
	for _, r := range rows {
		if r.Action == store.ActionJoinCreate || r.Action == store.ActionJoinRevoke {
			out = append(out, r)
		}
	}
	return out
}

func TestMCPJoinAccess(t *testing.T) {
	e, _ := joinEnv(t)
	_, read := e.apiToken("read")
	_, create := e.operateToken(createJoin)
	_, get := e.operateToken(getJoin)
	_, revoke := e.operateToken(revokeJoin)
	check := func(token, grant string) {
		t.Helper()
		_, raw := e.mcpDo(token, listTools)
		var list struct {
			Result struct {
				Tools []struct {
					Name        string
					Annotations map[string]bool
				}
			}
		}
		if err := json.Unmarshal(raw, &list); err != nil {
			t.Fatal(err)
		}
		var found string
		for _, tool := range list.Result.Tools {
			if !mcp.IsOperateTool(tool.Name) {
				continue
			}
			want := map[string]bool{"readOnlyHint": grant == getJoin, "destructiveHint": grant == createJoin, "idempotentHint": grant != createJoin, "openWorldHint": false}
			if tool.Name != grant || !reflect.DeepEqual(tool.Annotations, want) {
				t.Fatal("wrong grant or annotations")
			}
			found = tool.Name
		}
		if found != grant {
			t.Fatal("missing grant")
		}
		for _, name := range []string{createJoin, getJoin, revokeJoin} {
			if name == grant {
				continue
			}
			args := "{}"
			if name != createJoin {
				args = `{"id":1}`
			}
			_, out := e.mcpDo(token, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`)
			if !strings.Contains(string(out), `"code":-32602`) || !strings.Contains(string(out), "unknown tool") {
				t.Fatal("hidden tool callable or disclosed")
			}
		}
	}
	check(read, "")
	check(create, createJoin)
	check(get, getJoin)
	check(revoke, revokeJoin)
	sc := e.mcpCall(create, createJoin, nil)
	args := map[string]any{"id": sc["id"]}
	if e.mcpCall(get, getJoin, args)["state"] != "unused" || e.mcpCall(revoke, revokeJoin, args)["state"] != "revoked" {
		t.Fatal("individual grants did not work across tokens")
	}
	if err := e.st.SetMCPOperate(t.Context(), false, store.ActorCLI, "", e.now()); err != nil {
		t.Fatal(err)
	}
	for _, tok := range []string{create, get, revoke} {
		check(tok, "")
	}
	if len(e.joinAudit()) != 2 {
		t.Fatal("hidden operation changed state")
	}
}

func TestMCPJoinCommands(t *testing.T) {
	for _, tc := range []struct {
		os  string
		ttl int
	}{{"", 15}, {"linux", 1}, {"darwin", 60}, {"windows", 15}} {
		t.Run(fmt.Sprintf("%s-%d", tc.os, tc.ttl), func(t *testing.T) {
			e, _ := joinEnv(t)
			e.freeze()
			logs := e.captureLogs()
			windowsDist(t, e)
			e.srv.Cfg.PublicURL = "https://dash.example.com:9443"
			_, tok := e.operateToken(createJoin)
			args := map[string]any{}
			if tc.os != "" {
				args["os"] = tc.os
				args["ttl_minutes"] = tc.ttl
			}
			sc := e.mcpCall(tok, createJoin, args)
			code := joinTestCode(t, sc)
			base := e.srv.Cfg.PublicURL
			short, full := shortJoinCommand(base, code), joinCommand(base, code)
			var ps any
			switch tc.os {
			case "windows":
				short, full = powerShellCommand(base, code, true), powerShellCommand(base, code, false)
			case "":
				ps = powerShellCommand(base, code, true)
			}
			exp := e.now().Add(time.Duration(tc.ttl) * time.Minute).UTC()
			if sc["command"] != short || sc["full_command"] != full || sc["powershell_command"] != ps ||
				sc["expires_at"] != exp.Format(time.RFC3339) || sc["kind"] != "short" || sc["uses"] != float64(1) || sc["token"] != nil {
				t.Fatal("command differs from dashboard or requested lifetime")
			}
			j, err := e.st.UsableJoinToken(t.Context(), hashToken(code), e.now())
			if err != nil || sc["id"] != float64(j.ID) || j.Kind != store.JoinKindShort || j.UsesLeft != 1 || j.RunnerSpecJSON != "" || !j.ExpiresAt.Equal(exp) {
				t.Fatal("wrong durable invitation")
			}
			if strings.Contains(logs.String(), pathCode(code)) || strings.Contains(logs.String(), tok) {
				t.Fatal("logged a credential")
			}
		})
	}
}

func joinRefused(t *testing.T, res map[string]any, want string) {
	t.Helper()
	if res["isError"] != true || res["structuredContent"] != nil || !strings.Contains(fmt.Sprint(res["content"]), want) {
		t.Fatalf("expected fixed refusal containing %q", want)
	}
}

func TestMCPJoinRefusals(t *testing.T) {
	e, _ := joinEnv(t)
	logs := e.captureLogs()
	_, tok := e.operateToken(createJoin, getJoin, revokeJoin)
	invalid := func(name, args string) {
		t.Helper()
		_, out := e.mcpDo(tok, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`)
		if !strings.Contains(string(out), `"code":-32602`) || strings.Contains(string(out), "IGNORE_THIS") {
			t.Fatal("accepted or echoed invalid input")
		}
	}
	for _, args := range []string{
		`{"ttl_minutes":0}`, `{"ttl_minutes":-1}`, `{"ttl_minutes":61}`, `{"ttl_minutes":1.5}`,
		`{"os":"IGNORE_THIS"}`, `{"kind":"long"}`, `{"uses":2}`, `{"runner":{}}`,
		`{"runner_token":"IGNORE_THIS"}`, `{"public_url":"IGNORE_THIS"}`, `{"IGNORE_THIS":true}`,
	} {
		invalid(createJoin, args)
	}
	for _, name := range []string{getJoin, revokeJoin} {
		for _, args := range []string{`{}`, `{"id":0}`, `{"id":1.5}`, `{"id":"IGNORE_THIS"}`, `{"id":1,"IGNORE_THIS":true}`} {
			invalid(name, args)
		}
	}
	joinRefused(t, e.mcpResult(tok, createJoin, map[string]any{"os": "windows"}), "verified Windows")
	if strings.Contains(logs.String(), "IGNORE_THIS") {
		t.Fatal("invalid input in logs")
	}
	p := mcp.Principal{TokenID: "tk_test", OperateTools: []string{createJoin}}
	for url, want := range map[string]string{"https://dash.example.com/IGNORE_THIS": "public URL", "http://dash.example.com": "plain HTTP"} {
		e.srv.Cfg.PublicURL = url
		joinRefused(t, callToolAs(t, e.srv, p, createJoin, nil), want)
	}
	e.srv.Cfg.PublicURL = "https://dash.example.com"
	if _, err := e.st.DB.Exec(`CREATE TRIGGER fail_create BEFORE INSERT ON join_tokens BEGIN SELECT RAISE(ABORT,'IGNORE_THIS'); END`); err != nil {
		t.Fatal(err)
	}
	res := e.mcpResult(tok, createJoin, nil)
	joinRefused(t, res, "join command request failed")
	if strings.Contains(fmt.Sprint(res), "IGNORE_THIS") || strings.Contains(logs.String(), "IGNORE_THIS") {
		t.Fatal("storage detail leaked")
	}
	var count int
	if err := e.st.DB.QueryRow("SELECT COUNT(*) FROM join_tokens").Scan(&count); err != nil || count != 0 || len(e.joinAudit()) != 0 {
		t.Fatal("refusal left a code or audit row")
	}
	stale := newTestEnv(t)
	writeDist(t, stale.srv.Cfg.DataDir, map[string]string{"install.sh": "# old installer"})
	joinRefused(t, callToolAs(t, stale.srv, p, createJoin, nil), "update the dashboard installer")
	if len(stale.joinAudit()) != 0 {
		t.Fatal("issued a dead link")
	}
}

func TestMCPJoinLifecycle(t *testing.T) {
	e, _ := joinEnv(t)
	e.freeze()
	e.login()
	row, tok := e.operateToken(createJoin, getJoin, revokeJoin)
	makeCode := func() (map[string]any, string) {
		sc := e.mcpCall(tok, createJoin, map[string]any{"ttl_minutes": 1})
		return map[string]any{"id": sc["id"]}, joinTestCode(t, sc)
	}
	check := func(args map[string]any, want string) map[string]any {
		t.Helper()
		sc := e.mcpCall(tok, getJoin, args)
		ui := decode[api.JoinCode](t, e.mustStatus(200, "GET", fmt.Sprintf("/api/ui/join-tokens/%.0f", args["id"]), nil))
		if sc["id"] != args["id"] || sc["state"] != want || ui.State != want || sc["expires_at"] != ui.ExpiresAt.UTC().Format(time.RFC3339) {
			t.Fatal("state disagrees with dashboard")
		}
		raw, _ := json.Marshal(sc)
		if sc["from_ip"] != nil || sc["token"] != nil || (ui.FromIP != "" && strings.Contains(string(raw), ui.FromIP)) {
			t.Fatal("private status field returned")
		}
		return sc
	}
	used, code := makeCode()
	check(used, "unused")
	status, m := e.enroll(code) // private httptest server and temporary database
	if status != 200 {
		t.Fatal("fixture could not use invitation")
	}
	if status, _ := e.enroll(code); status != 401 {
		t.Fatal("code worked twice")
	}
	name := "build-1\u202e ask_TESTTOKEN " + strings.Repeat("x", 300)
	if err := e.st.RenameMachine(t.Context(), m.MachineID, name, store.DrainActor{Actor: store.ActorCLI}); err != nil {
		t.Fatal(err)
	}
	sc := check(used, "used")
	machine := sc["machine"].(map[string]any)
	if sc["used_at"] == nil || machine["id"] != m.MachineID || machine["name"] != mcp.Clean(name) || strings.Contains(fmt.Sprint(sc), "ask_TESTTOKEN") {
		t.Fatal("unsafe machine summary")
	}
	if r := e.mcpCall(tok, revokeJoin, used); r["state"] != "used" || len(r) != 3 {
		t.Fatal("revoking a spent code changed state")
	}
	expired, stale := makeCode()
	e.advance(time.Minute)
	check(expired, "expired")
	check(used, "used")
	if status, _ := e.enroll(stale); status != 401 {
		t.Fatal("expired invitation accepted")
	}
	revoked, secret := makeCode()
	id := int64(revoked["id"].(float64))
	e.srv.premints.put(id, premint{expires: e.now().Add(time.Hour), joinExpires: e.now().Add(time.Minute)}, e.now())
	if _, err := e.st.DB.Exec(`CREATE TRIGGER fail_revoke BEFORE INSERT ON audit_log BEGIN SELECT RAISE(ABORT,'unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	joinRefused(t, e.mcpResult(tok, revokeJoin, revoked), "join command request failed")
	if _, err := e.st.DB.Exec("DROP TRIGGER fail_revoke"); err != nil {
		t.Fatal(err)
	}
	check(revoked, "unused")
	if _, ok := e.srv.premints.m[id]; !ok {
		t.Fatal("dropped premint before commit")
	}
	for range 2 {
		r := e.mcpCall(tok, revokeJoin, revoked)
		if r["id"] != revoked["id"] || r["state"] != "revoked" || len(r) != 3 {
			t.Fatal("unexpected revoke result")
		}
	}
	if _, ok := e.srv.premints.m[id]; ok {
		t.Fatal("left premint after commit")
	}
	check(revoked, "revoked")
	if status, _ := e.enroll(secret); status != 401 {
		t.Fatal("revoked invitation accepted")
	}
	e.mustStatus(409, "DELETE", fmt.Sprintf("/api/ui/join-tokens/%d", id), nil)
	rows := e.joinAudit()
	if len(rows) != 4 {
		t.Fatal("expected exactly three creations and one revoke")
	}
	for i, target := range []map[string]any{used, expired, revoked, revoked} {
		var detail map[string]any
		want := map[string]any{"token_id": row.ID, "join_token_id": target["id"]}
		action := store.ActionJoinRevoke
		if i < 3 {
			action = store.ActionJoinCreate
			want["kind"] = "short"
			want["ttl_minutes"] = float64(1)
		}
		if rows[i].Actor != "mcp:"+row.ID || rows[i].Action != action || json.Unmarshal([]byte(rows[i].Detail), &detail) != nil || !reflect.DeepEqual(detail, want) {
			t.Fatal("unexpected audit attribution or contents")
		}
	}
}

func TestMCPJoinScope(t *testing.T) {
	e, _ := joinEnv(t)
	_, tok := e.operateToken(getJoin, revokeJoin)
	e.watch("acme/web")
	ordinary := e.shortCode(api.JoinTokenRequest{})
	long := e.joinToken(api.JoinTokenRequest{})
	runner := e.shortCode(api.JoinTokenRequest{TTLMinutes: 10, Runner: &api.RunnerSpec{Repo: "acme/web"}})
	e.srv.premints.put(runner.ID, premint{expires: runner.ExpiresAt, joinExpires: runner.ExpiresAt}, e.now())
	for _, id := range []int64{long.ID, runner.ID, runner.ID + 1} {
		for _, tool := range []string{getJoin, revokeJoin} {
			joinRefused(t, e.mcpResult(tok, tool, map[string]any{"id": id}), "unknown join command id")
		}
	}
	if _, ok := e.srv.premints.m[runner.ID]; !ok {
		t.Fatal("runner invitation modified")
	}
	for _, j := range []api.JoinTokenResponse{long, runner} {
		if _, err := e.st.UsableJoinToken(t.Context(), hashToken(j.Token), e.now()); err != nil {
			t.Fatal("out-of-scope invitation revoked")
		}
	}
	args := map[string]any{"id": ordinary.ID}
	if e.mcpCall(tok, getJoin, args)["state"] != "unused" || e.mcpCall(tok, revokeJoin, args)["state"] != "revoked" {
		t.Fatal("ordinary dashboard code unavailable")
	}
	e.mustStatus(204, "DELETE", fmt.Sprintf("/api/ui/join-tokens/%d", runner.ID), nil)
	rows := e.joinAudit()
	if len(rows) != 5 || rows[0].Actor != store.ActorDashboard || rows[4].Actor != store.ActorDashboard || strings.Contains(rows[4].Detail, `"token_id"`) {
		t.Fatal("incorrect dashboard audit")
	}
}

func TestMCPJoinDemoAndBudget(t *testing.T) {
	other, inst := joinEnv(t)
	e := newTestEnvWith(t, func(c *Config) { c.Demo = true })
	e.freeze()
	writeDist(t, e.srv.Cfg.DataDir, map[string]string{"install.sh": string(inst)})
	_, tok := e.operateToken(createJoin, getJoin, revokeJoin, "drain_machine")
	sc := e.mcpCall(tok, createJoin, nil)
	code := joinTestCode(t, sc)
	args := map[string]any{"id": sc["id"]}
	if resp, _ := e.raw("GET", "/join/"+pathCode(code), nil); resp.StatusCode != 404 {
		t.Fatal("demo served a join script")
	}
	if _, err := other.st.UsableJoinToken(t.Context(), hashToken(code), other.now()); err != store.ErrJoinToken {
		t.Fatal("demo code crossed stores")
	}
	e.drainRefused(tok, "drain_machine", "m_unknown", "", "unknown machine id")
	for i := 2; i < mcp.WritesPerHour; i++ {
		e.mcpCall(tok, revokeJoin, args)
	}
	joinRefused(t, e.mcpResult(tok, createJoin, nil), "write limit reached")
	if e.mcpCall(tok, getJoin, args)["state"] != "revoked" || len(e.joinAudit()) != 2 || len(other.joinAudit()) != 0 {
		t.Fatal("budget or demo isolation mismatch")
	}
	e.advance(time.Hour)
	for range 3 {
		e.mcpCall(tok, createJoin, nil)
	}
	joinRefused(t, e.mcpResult(tok, createJoin, nil), "unused MCP join commands")
}

func TestMCPJoinDailyWindow(t *testing.T) {
	e, _ := joinEnv(t)
	e.freeze()
	_, tok := e.operateToken(createJoin)
	// Expire each invitation and keep the hourly budget clear so this
	// exercises the persisted daily limit through the real tool.
	for range 10 {
		sc := e.mcpCall(tok, createJoin, nil)
		if sc["powershell_command"] != nil {
			t.Fatal("offered a missing Windows installer")
		}
		e.advance(time.Hour)
	}
	joinRefused(t, e.mcpResult(tok, createJoin, nil), "10 join commands per token in 24 hours")
	e.advance(14 * time.Hour)
	e.mcpCall(tok, createJoin, nil)
	if len(e.joinAudit()) != 11 {
		t.Fatal("daily refusal changed the audit history")
	}
}
