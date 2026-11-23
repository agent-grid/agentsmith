package web

import (
	"strings"
	"testing"
)

// setupDOM adds a recording localStorage, a clipboard and the helpers the
// Connect your agent tests use to the fake DOM.
const setupDOM = `
globalThis.addEventListener = () => {}; globalThis.removeEventListener = () => {};
Node.prototype.showModal = function () { this.open = true; };
Node.prototype.close = function () { if (!this.open) return; this.open = false; (this.listeners.close || []).forEach(f => f()); };
Node.prototype.closest = function () { return null; };
globalThis.writes = [];
const local = new Map();
globalThis.localStorage = { getItem: k => local.get(k) ?? null, setItem: (k, v) => { writes.push(k + "=" + v); local.set(k, String(v)); }, removeItem: k => local.delete(k) };
const ssSet = sessionStorage.setItem;
sessionStorage.setItem = (k, v) => { writes.push("session:" + k + "=" + v); ssSet(k, v); };
globalThis.clip = [];
Object.defineProperty(globalThis, "navigator", { value: { clipboard: { writeText: async t => { clip.push(t); } } }, configurable: true });
globalThis.isSecureContext = true;
globalThis.find = (n, pred) => pred(n) ? n : n.kids.map(k => find(k, pred)).find(Boolean);
globalThis.byId = (root, id) => find(root, n => n.attrs && n.attrs.id === id);
globalThis.fire = (n, type) => (n.listeners[type] || []).forEach(f => f({ preventDefault() {}, type }));
globalThis.text = n => n.textContent.replace(/\s+/g, " ").trim();
`

// The picker shows one client at a time, switches content, and remembers the
// choice; a fresh block starts on the remembered client.
func TestConnectSetupPickerSwitchesAndRemembers(t *testing.T) {
	out := runConnectJS(t, setupDOM+`
const { connectSetup, CLIENT_KEY } = await import("./js/connectsetup.js");
const url = "https://agentsmith.example.com";
const a = connectSetup(url);
const panel = () => text(byId(a, "cs-panel"));
console.log("DEFAULT:" + panel().includes("claude mcp add") + ":" + panel().includes("codex mcp add"));
fire(byId(a, "cs-tab-codex"), "click");
console.log("CODEX:" + panel().includes("codex mcp add") + ":" + panel().includes("claude mcp add"));
fire(byId(a, "cs-tab-http"), "click");
console.log("HTTP:" + panel().includes("AGENTSMITH_MCP_TOKEN") + ":" + panel().includes("bearer_token_env_var"));
fire(byId(a, "cs-tab-agentgrid"), "click");
console.log("GRID:" + panel().includes("roles.json") + ":" + panel().includes('"args":["mcp","https://agentsmith.example.com"]'));
console.log("SAVED:" + localStorage.getItem(CLIENT_KEY));
const b = connectSetup(url);
console.log("FRESH:" + text(byId(b, "cs-panel")).includes("roles.json") + ":" + byId(b, "cs-tab-agentgrid").attrs["aria-selected"]);
`)
	for _, want := range []string{
		"DEFAULT:true:false", "CODEX:true:false", "HTTP:true:true", "GRID:true:true",
		"SAVED:agentgrid", "FRESH:true:true",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
}

// The Created view: the token is shown, but it is never in the copied setup
// prompt, never in the prompt text, and never written to storage.
func TestCreatedViewKeepsTokenOutOfPromptAndStorage(t *testing.T) {
	out := runConnectJS(t, setupDOM+`
const { openCreate } = await import("./js/pages/connect.js");
const tok = "ask_TESTTOKEN";
const d = openCreate(ctx, { url: "https://agentsmith.example.com", opener: null,
  created: { token: tok, name: "agent-1", scope: "read", state: "active", expires_at: new Date(Date.now() + 864e5).toISOString() } });
const all = text(d);
console.log("SHOWN:" + all.includes(tok) + ":" + all.includes("Shown once"));
fire(byId(d, "cs-copy-prompt"), "click");
await new Promise(r => setTimeout(r, 20));
for (const c of ["claude", "codex", "agentgrid", "http"]) fire(byId(d, "cs-tab-" + c), "click");
console.log("COPIED:" + clip.length + ":" + clip.some(c => c.includes(tok)) + ":" + clip.some(c => c.includes("ask_")));
const prompt = find(d, n => n.tag === "pre" && n.classList.contains("cs-prompt-text")).textContent;
console.log("PROMPT_TOKEN:" + prompt.includes(tok) + ":" + prompt.includes("ask_"));
console.log("PROMPT_HAS:" + [
  "agentsmith mcp login https://agentsmith.example.com",
  "claude mcp add --scope user agentsmith -- agentsmith mcp https://agentsmith.example.com",
  "codex mcp add agentsmith -- agentsmith mcp https://agentsmith.example.com",
  "roles.json", "fleet_summary", "never ask me for the API token in chat", "never pass it as a command argument",
  "test -f ~/.config/agentsmith/mcp-token",
].every(s => prompt.includes(s)));
console.log("WRITES:" + JSON.stringify(writes.filter(w => !w.startsWith("session:"))));
console.log("STORED_TOKEN:" + writes.some(w => w.includes(tok) || w.includes("ask_")));
`)
	for _, want := range []string{
		"SHOWN:true:true",
		"COPIED:1:false:false",
		"PROMPT_TOKEN:false:false",
		"PROMPT_HAS:true",
		`WRITES:["agentsmith.connect.client=claude","agentsmith.connect.client=codex","agentsmith.connect.client=agentgrid","agentsmith.connect.client=http"]`,
		"STORED_TOKEN:false",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
}

// The Settings card shows the same setup block as the Created view.
func TestCardShowsSameSetup(t *testing.T) {
	out := runConnectJS(t, setupDOM+`
const card = connectCard(ctx, { public_url: "https://agentsmith.example.com" });
await card.loaded;
const s = text(card);
console.log("CARD:" + s.includes("Copy setup prompt for your agent") + ":" + s.includes("Set up by hand") + ":" + s.includes("agentsmith mcp login https://agentsmith.example.com"));
`)
	if !strings.Contains(out, "CARD:true:true:true") {
		t.Fatalf("card: %s", out)
	}
}

// HTTP step 1 says who can read an exported token and how to drop it. On a
// page served over plain http (not loopback) one warning sits above the
// steps for every choice, and every command and copy button stays.
func TestConnectSetupHTTPWarnings(t *testing.T) {
	out := runConnectJS(t, setupDOM+`
const { connectSetup, manualSteps, plainHTTP } = await import("./js/connectsetup.js");
const url = "https://agentsmith.example.com";
const all = n => [n, ...(n.kids || []).flatMap(all)];
const wrap = xs => { const d = document.createElement("ol"); d.append(...xs); return d; };
const steps = wrap(manualSteps(url, "http"));
console.log("STEP1:" + text(steps).includes("unset AGENTSMITH_MCP_TOKEN") + ":" + text(steps).includes("tool shells"));
const warning = "This dashboard uses plain HTTP: the token is sent unencrypted unless the network itself is encrypted (for example a tailnet).";
const plain = connectSetup(url, { insecure: true });
const buttons = n => all(n).filter(x => x.tag === "button" && (x.classList.contains("copy-btn") || x.attrs.id === "cs-copy-prompt")).length;
const counts = [];
for (const c of ["claude", "codex", "agentgrid", "http"]) {
  plain.pick(c);
  counts.push(c + "=" + (text(plain).split(warning).length - 1) + "/" + buttons(plain));
}
console.log("PLAIN:" + counts.join(","));
console.log("FIRST:" + (plain.kids[0].attrs.class === "cs-warn"));
console.log("HTTP_CMDS:" + text(plain).includes("export AGENTSMITH_MCP_TOKEN") + ":" + text(plain).includes("bearer_token_env_var"));
const safe = connectSetup(url, { insecure: false });
console.log("SAFE:" + text(safe).includes("plain HTTP"));
const P = (protocol, hostname) => plainHTTP({ protocol, hostname });
console.log("DETECT:" + [P("http:", "dash.example.com"), P("http:", "localhost"), P("http:", "127.0.0.1"), P("http:", "[::1]"), P("https:", "dash.example.com")].join(","));
`)
	for _, want := range []string{
		"STEP1:true:true",
		// One warning for every choice; every copy control stays: login, prompt and the client's command (HTTP: its env line and two configs).
		"PLAIN:claude=1/3,codex=1/3,agentgrid=1/3,http=1/5",
		"FIRST:true", "HTTP_CMDS:true:true", "SAFE:false",
		"DETECT:true,false,false,false,false",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
}

// Review follow-ups (slot 2 on #173): the login command shows once with "Set
// up by hand" open; step 1 says where it runs; the card says to create a
// token first; the dialog title says "Token created" once it exists.
func TestConnectSetupWordingAndOneLogin(t *testing.T) {
	out := runConnectJS(t, setupDOM+`
const { connectSetup } = await import("./js/connectsetup.js");
const { openCreate } = await import("./js/pages/connect.js");
const url = "https://agentsmith.example.com";
const login = snippets(url).login;
const all = n => [n, ...(n.kids || []).flatMap(all)];
const el = connectSetup(url, { insecure: false });
find(el, n => n.tag === "details" && n.classList.contains("cs-manual")).open = true;
const counts = [];
for (const c of ["claude", "codex", "agentgrid", "http"]) {
  el.pick(c);
  counts.push(c + "=" + all(el).filter(n => n.tag === "pre" && !n.classList.contains("cs-prompt-text") && n.textContent.trim() === login).length);
}
console.log("LOGIN_BOXES:" + counts.join(","));
console.log("WHERE:" + text(el).includes("In a terminal on the machine where your agent runs, save the token") + ":" + text(el).includes("own terminal"));
const card = connectSetup(url, { card: true, insecure: false });
console.log("CARD:" + text(card).includes("Create a token above, then save it in a terminal on the machine where your agent runs"));
console.log("PROMPT:" + el.prompt.includes("in a terminal on this machine") + ":" + el.prompt.includes("own terminal"));
const d = openCreate(ctx, { url, opener: null, created: { token: "ask_TESTTOKEN", expires_at: new Date(Date.now() + 864e5).toISOString() } });
const h2 = find(d, n => n.tag === "h2");
console.log("TITLE:" + text(h2) + ":" + d.attrs["aria-label"]);
`)
	for _, want := range []string{
		"LOGIN_BOXES:claude=1,codex=1,agentgrid=1,http=1",
		"WHERE:true:false", "CARD:true", "PROMPT:true:false",
		"TITLE:Token created:Token created",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
}

// The Settings card has one heading for this ("Connect an agent"), not a
// second "Connect your agent" inside it.
func TestCardHasOneHeading(t *testing.T) {
	out := runConnectJS(t, setupDOM+`
const card = connectCard(ctx, { public_url: "https://agentsmith.example.com" });
await card.loaded;
const heads = [];
(function walk(n) { if (/^h[1-6]$/.test(n.tag)) heads.push(text(n)); (n.kids || []).forEach(walk); })(card);
console.log("HEADS:" + JSON.stringify(heads));
`)
	if !strings.Contains(out, `HEADS:["Connect an agent","API tokens"]`) {
		t.Fatalf("headings: %s", out)
	}
}

// The bridge and mcp login refuse plain http to anything but loopback unless
// given --allow-http (internal/mcpbridge). For a plain-http dashboard (a
// tailnet), every agentsmith command shown, the roles.json entry and the
// prompt carry it; for https and loopback, none do. The decision follows the
// URL put into the commands, not the page's location.
func TestAllowHTTPFollowsTheCommandURL(t *testing.T) {
	out := runConnectJS(t, setupDOM+`
const { setupPrompt, needsAllowHTTP, manualSteps } = await import("./js/connectsetup.js");
const all = n => [n, ...(n.kids || []).flatMap(all)];
function check(url) {
  const sn = snippets(url);
  const cmds = [sn.login, ...sn.clients.map(c => c.bridge)];
  const withFlag = cmds.filter(c => c.includes("--allow-http")).length;
  const grid = JSON.parse(sn.clients[2].bridge).agentsmith.args;
  const prompt = setupPrompt(url);
  // Every agentsmith mcp command in the prompt: login (steps 2 and 4) and both bridges.
  const promptCmds = (prompt.match(/agentsmith mcp (login )?\S+( --allow-http)?/g) || []);
  const shown = ["claude", "codex", "agentgrid"].flatMap(k => {
    const d = document.createElement("ol"); d.append(...manualSteps(url, k));
    return all(d).filter(n => n.tag === "pre").map(n => n.textContent);
  });
  return [cmds.length + "/" + withFlag, grid.includes("--allow-http"),
    promptCmds.length + "/" + promptCmds.filter(c => c.endsWith("--allow-http")).length,
    prompt.includes('["mcp","' + url + '","--allow-http"]'), prompt.includes("plain HTTP on a network I trust to encrypt it"),
    shown.every(s => s.includes("--allow-http"))].join(" ");
}
console.log("TAILNET:" + check("http://dash.example.com:7878"));
console.log("HTTPS:" + check("https://dash.example.com"));
console.log("LOOP:" + ["http://localhost:7878", "http://127.0.0.1:7878", "http://[::1]:7878", "http://LOCALHOST", "http://[::ffff:127.0.0.1]:7878"].map(needsAllowHTTP).join(","));
console.log("OTHER:" + ["http://dash.example.com", "http://192.0.2.10:7878", "https://dash.example.com", "not a url"].map(needsAllowHTTP).join(","));
`)
	for _, want := range []string{
		"TAILNET:4/4 true 4/4 true true true",
		"HTTPS:4/0 false 4/0 false false false",
		"LOOP:false,false,false,false,false",
		"OTHER:true,true,false,false",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
}
