package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

// runConnectJS renders Settings → Connect an agent on the mock API under
// Node, runs body (which may use card, api, snippets and events) and returns
// what it prints.
func runConnectJS(t *testing.T, body string) string {
	t.Helper()
	node := testutil.NodePath(t)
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
const { makeStore } = await import("./js/settingsstore.js");
const { connectCard, snippets } = await import("./js/pages/connect.js");
const ctx = { reload() {}, query: new URLSearchParams() };
` + body + `
process.exit(0);
`
	path := filepath.Join(dir, "check.mjs")
	if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := nodeCommand(node, path).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// The card lists tokens with their state, marks new ones, and says what an
// agent can do; demo mode says its limits.
func TestConnectCardRenders(t *testing.T) {
	t.Parallel()
	out := runConnectJS(t, `
const card = connectCard(ctx, makeStore({ public_url: "https://dash.example.com" }));
await card.loaded;
console.log(card.textContent.replace(/\s+/g, " ").trim());
const demo = connectCard(ctx, makeStore({ public_url: "https://dash.example.com" }), { demo: true });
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
	t.Parallel()
	out := runConnectJS(t, `
const s = snippets("https://dash.example.com");
console.log(JSON.stringify(s));
`)
	if strings.Contains(out, "ask_") || strings.Contains(out, "Bearer ask") {
		t.Fatalf("a snippet holds a token: %s", out)
	}
	for _, want := range []string{
		`agentsmith mcp login 'https://dash.example.com'`,
		`claude mcp add --scope user agentsmith -- agentsmith mcp 'https://dash.example.com'`,
		`codex mcp add agentsmith -- agentsmith mcp 'https://dash.example.com'`,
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
	t.Parallel()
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

// Await the event handlers themselves. The confirm dialog stays open on
// errors, and its caller only settles on success or cancellation.
const operateDOM = confirmDOM + `
const { default: assert } = await import("node:assert/strict");
const { openCreate } = await import("./js/pages/connect.js");
const submit = d => byTag(d, "form").listeners.submit[0]({ preventDefault() {} });
const confirm = () => byId("confirm-password");
const attempt = password => { pwInput().value = password; return submit(confirm()); };
const cancel = () => fire(button(confirm(), "Cancel"), "click");
const input = value => find(byId("ca-dialog"), n => n.tag === "input" && n.value === value);
const grants = () => find(byId("ca-dialog"), n => n.classList.contains("ca-grants"));
const expiry = () => byId("ca-expiry");
function choose(scope) {
  for (const value of ["read", "operate"]) input(value).checked = scope === value;
  fire(input(scope), "change");
}
`

func TestConnectOperateToggle(t *testing.T) {
	t.Parallel()
	runConnectJS(t, operateDOM+`
const st = await api.settings();
const card = connectCard(ctx, makeStore(st));
document.body.appendChild(card);
await card.loaded;
const toggle = byId("ca-operate");
const start = () => toggle.listeners.click[0]();
const changes = [];
const update = api.setMCPOperate;
api.setMCPOperate = (enabled, pw) => { changes.push(enabled); return update(enabled, pw); };
for (const enable of [true, false]) {
  const label = enable ? "Enable operate" : "Disable operate";
  assert.equal(text(toggle), label);
  fire(byId("ca-create"), "click");
  assert.ok(input("read").checked && grants().hidden);
  assert.equal(!!input("operate").disabled, enable);
  byId("ca-dialog").close();
  const pending = start();
  assert.ok(button(confirm(), label));
  await attempt("wrong");
  assert.equal(pwInput().value, "");
  assert.match(text(confirm()), /Wrong admin password/);
  assert.equal(text(toggle), label);
  assert.equal((await api.settings()).mcp_operate, !enable);
  cancel();
  await pending;
  assert.equal(text(toggle), label);
  const retry = start();
  await attempt("right");
  await retry;
  assert.equal((await api.settings()).mcp_operate, enable);
  assert.equal(st.mcp_operate, enable);
  assert.ok(text(card).includes(enable ? "Operate is on" : "Operate is off"));
}
assert.equal(text(toggle), "Enable operate");
assert.deepEqual(changes, [true, true, false, false]);
assert.deepEqual(events, []);
`)
}

// A repository save returns the server's current opt-in, which can change
// elsewhere before the click or while the password dialog is open.
func TestConnectOperateSettingsRefresh(t *testing.T) {
	t.Parallel()
	runConnectJS(t, operateDOM+`
sessionStorage.setItem("agentsmith.mock.gh", "token");
const { view } = await import("./js/pages/settings.js");
const st = await api.settings();
const writes = [];
api.setMCPOperate = async enabled => { writes.push(enabled); };
let saves = 0;
async function refresh(enabled) {
  api.saveSettings = async req => ({ ...req, mcp_operate: enabled });
  const repo = byId("repo-add");
  repo.value = "acme/project-" + ++saves;
  await submit(repo.parent);
  assert.equal(st.mcp_operate, enabled);
}
function checkCard(enabled) {
  assert.equal(text(byId("ca-operate")), enabled ? "Disable operate" : "Enable operate");
  assert.ok(text(byId("connect-agent")).includes(enabled ? "Operate is on" : "Operate is off"));
  fire(byId("ca-create"), "click");
  assert.equal(!!input("operate").disabled, !enabled);
  assert.ok(input("read").checked && grants().hidden);
  assert.equal(expiry().value, "90");
  byId("ca-dialog").close();
}
for (const enable of [true, false]) {
  document.body.replaceChildren();
  st.mcp_operate = enable;
  view({ ...ctx, main: document.body }, st);
  await byId("connect-agent").loaded;
  await refresh(!enable);
  checkCard(!enable);
  const pending = byId("ca-operate").listeners.click[0]();
  const label = enable ? "Enable operate" : "Disable operate";
  assert.ok(button(confirm(), label));
  await refresh(enable);
  assert.notEqual(text(byId("ca-operate")), label);
  assert.ok(button(confirm(), label));
  await attempt("right");
  await pending;
  assert.equal(writes.at(-1), enable);
  checkCard(enable);
}
assert.deepEqual(writes, [true, false]);

// A refresh updates the next form without resetting an open draft.
await refresh(true);
fire(byId("ca-create"), "click");
byId("ca-name").value = "build-1";
choose("operate");
input("get_join_command").checked = true;
expiry().value = "30";
await refresh(false);
assert.equal(byId("ca-name").value, "build-1");
assert.ok(input("operate").checked && input("get_join_command").checked);
assert.equal(expiry().value, "30");
byId("ca-dialog").close();
checkCard(false);
`)
}

func TestConnectOperateGrants(t *testing.T) {
	t.Parallel()
	runConnectJS(t, operateDOM+`
await api.setMCPOperate(true, "right");
const tools = ["drain_machine", "undrain_machine", "create_join_command", "get_join_command", "revoke_join_command", "sync_github_now"];
const requests = [];
const create = api.createAPIToken;
api.createAPIToken = ({ password, ...req }) => { requests.push(req); return create({ ...req, password }); };
const open = () => openCreate(ctx, { canOperate: true, name: "build-1", url: "https://dash.example.com" });
const form = open();
assert.ok(input("read").checked && grants().hidden);
assert.deepEqual(expiry().children.map(o => o.value), ["30", "90", "365"]);
assert.equal(expiry().value, "90");
choose("operate");
assert.ok(!grants().hidden && tools.every(tool => !input(tool).checked));
assert.match(text(grants()), /Agents can drain machines or issue join commands/);
assert.match(text(grants()), /Keep join commands private/);
assert.match(text(grants()), /client settings determine whether/);
assert.deepEqual(expiry().children.map(o => o.value), ["7", "30"]);
assert.equal(expiry().value, "7");
await submit(form);
assert.ok(!confirm() && text(form).includes("Choose at least one tool"));
assert.equal(requests.length, 0);
input("drain_machine").checked = true;
input("get_join_command").checked = true;
expiry().value = "30";
const pending = submit(form);
assert.match(text(confirm()), /drain_machine, get_join_command/);
await attempt("wrong");
assert.equal(pwInput().value, "");
assert.match(text(confirm()), /Wrong admin password/);
cancel();
await pending;
assert.ok(input("drain_machine").checked && input("get_join_command").checked);
assert.equal(expiry().value, "30");
assert.equal(byId("ca-name").value, "build-1");
const retry = submit(form);
await attempt("right");
await retry;
assert.deepEqual(requests.at(-1), { name: "build-1", scope: "operate", tools: ["drain_machine", "get_join_command"], expires_days: 30 });
assert.match(text(find(form, n => n.classList.contains("ca-token-head"))), /Operate/);
form.close();

for (const tool of tools) {
  const d = open();
  choose("operate");
  input(tool).checked = true;
  const done = submit(d);
  await attempt("right");
  await done;
  assert.deepEqual(requests.at(-1), { name: "build-1", scope: "operate", tools: [tool], expires_days: 7 });
  d.close();
}
const d = open();
choose("operate");
input("revoke_join_command").checked = true;
choose("read");
assert.ok(grants().hidden && !input("revoke_join_command").checked);
assert.equal(expiry().value, "90");
const done = submit(d);
await attempt("right");
await done;
assert.deepEqual(requests.at(-1), { name: "build-1", scope: "read", expires_days: 90 });
assert.deepEqual(events, []);
`)
}

func TestConnectOperateStaleSettingAndDemo(t *testing.T) {
	t.Parallel()
	runConnectJS(t, operateDOM+`
sessionStorage.setItem("agentsmith.mock.gh", "demo");
await api.setMCPOperate(true, "right");
const d = openCreate(ctx, { canOperate: true, demo: true, name: "build-1", url: "https://dash.example.com" });
assert.ok(expiry().disabled && text(expiry()) === "1 day (demo)");
choose("operate");
assert.ok(expiry().disabled && text(expiry()) === "1 day (demo)");
input("get_join_command").checked = true;
const done = submit(d);
await api.setMCPOperate(false, "right");
await attempt("right");
assert.match(text(confirm()), /MCP operate is disabled/);
assert.ok(!(await api.apiTokens()).items.some(t => t.name === "build-1"));
await api.setMCPOperate(true, "right");
await attempt("right");
await done;
const row = (await api.apiTokens()).items[0];
assert.equal(row.scope, "operate");
assert.deepEqual(row.tools, ["get_join_command"]);
assert.equal(Date.parse(row.expires_at) - Date.parse(row.created_at), 86400000);
`)
}

func TestConnectStoredScopesWhenDisabled(t *testing.T) {
	t.Parallel()
	runConnectJS(t, operateDOM+`
const row = { state: "active", created_at: new Date().toISOString(), expires_at: new Date(Date.now() + 864e5).toISOString() };
api.apiTokens = async () => ({ items: [
  { ...row, id: "old", name: "old-agent" },
  { ...row, id: "cli", name: "cli-agent", scope: "operate", tools: ["drain_machine", "get_join_command"] },
  { ...row, id: "expired", name: "past-agent", state: "expired", scope: "operate", tools: ["undrain_machine"] },
] });
const card = connectCard(ctx, makeStore({ public_url: "https://dash.example.com" }));
await card.loaded;
const access = id => find(card, n => n.attrs["data-scope"] === "token:" + id).children[1];
assert.equal(text(access("old")), "Read only");
assert.equal(text(access("cli")), "Operate drain_machine get_join_command");
assert.ok(find(access("cli"), n => n.classList.contains("warn")));
assert.equal(text(access("expired")), "Operate undrain_machine");
`)
}
