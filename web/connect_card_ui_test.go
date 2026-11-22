package web

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runConnectJS renders Settings → Connect an agent on the mock API under
// Node, runs body (which may use card, api, snippets and events) and returns
// what it prints.
func runConnectJS(t *testing.T, body string) string {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	dir := t.TempDir()
	if err := os.CopyFS(filepath.Join(dir, "js"), os.DirFS("static/js")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"type": "module"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dom.mjs"), []byte(`globalThis.GH_STATE = "connected";`+"\n"+fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	script := `import "./dom.mjs";
Node.prototype.replaceChildren = function (...xs) { this.kids = []; this.append(...xs); };
globalThis.events = [];
globalThis.dispatchEvent = e => { events.push(e.type); return true; };
globalThis.TextEncoder = TextEncoder;
const { api } = await import("./js/api.js");
const { connectCard, snippets } = await import("./js/pages/connect.js");
const ctx = { reload() {}, query: new URLSearchParams() };
` + body + `
process.exit(0);
`
	path := filepath.Join(dir, "check.mjs")
	if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(node, path)
	cmd.Env = append(os.Environ(), "NO_COLOR=1", "FORCE_COLOR=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// The card lists tokens with their state, marks new ones, and says what an
// agent can do; demo mode says its limits.
func TestConnectCardRenders(t *testing.T) {
	out := runConnectJS(t, `
const card = connectCard(ctx, { public_url: "https://dash.example.com" });
await new Promise(r => setTimeout(r, 600));
console.log(card.textContent.replace(/\s+/g, " ").trim());
const demo = connectCard(ctx, { public_url: "https://dash.example.com" }, { demo: true });
console.log("DEMO:" + demo.textContent.includes("Demo mode: at most 3 tokens"));
`)
	for _, want := range []string{
		"Connect an agent", "https://dash.example.com/mcp", "Read only", "claude-laptop", "codex-ci", "New",
		"old-worker", "Expired", "Revoke", "Create token", "DEMO:true",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("card text lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "null") || strings.Contains(out, "undefined") {
		t.Errorf("stray null or undefined:\n%s", out)
	}
}

// The setup snippets never hold a token: the bridge reads it from its file,
// the HTTP form from AGENTSMITH_MCP_TOKEN.
func TestConnectSnippetsHoldNoToken(t *testing.T) {
	out := runConnectJS(t, `
const s = snippets("https://dash.example.com");
console.log(JSON.stringify(s));
`)
	if strings.Contains(out, "ask_") || strings.Contains(out, "Bearer ask") {
		t.Fatalf("a snippet holds a token: %s", out)
	}
	for _, want := range []string{
		`agentsmith mcp login https://dash.example.com`,
		`claude mcp add --scope user agentsmith -- agentsmith mcp https://dash.example.com`,
		`codex mcp add agentsmith -- agentsmith mcp https://dash.example.com`,
		`\"args\":[\"mcp\",\"https://dash.example.com\"]`,
		`Bearer ${AGENTSMITH_MCP_TOKEN}`,
		`bearer_token_env_var = \"AGENTSMITH_MCP_TOKEN\"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("snippets lack %q:\n%s", want, out)
		}
	}
}

// A wrong password on Create token is a 401 that keeps the session: the
// client must not treat it as signed out.
func TestWrongPasswordKeepsSession(t *testing.T) {
	out := runConnectJS(t, `
try { await api.createAPIToken({ name: "x", password: "wrong" }); } catch (e) { console.log("ERR:" + e.status + ":" + e.code); }
console.log("EVENTS:" + events.join(","));
const created = await api.createAPIToken({ name: "agent-1", password: "right", expires_days: 30 });
console.log("TOKEN:" + created.token.slice(0, 4) + ":" + created.scope + ":" + created.state);
`)
	if !strings.Contains(out, "ERR:401:wrong_password") || !strings.Contains(out, "EVENTS:\n") {
		t.Fatalf("wrong password: %s", out)
	}
	if !strings.Contains(out, "TOKEN:ask_:read:active") {
		t.Fatalf("create: %s", out)
	}
}
