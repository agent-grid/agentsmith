package web

import (
	"encoding/json"
	"os/exec"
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
globalThis.tab = (root, key) => find(root, n => n.attrs && n.attrs.role === "tab" && n.attrs["data-client"] === key);
globalThis.panelOf = root => find(root, n => n.attrs && n.attrs.role === "tabpanel");
globalThis.copyPromptOf = root => find(root, n => n.tag === "button" && n.classList.contains("cs-copy-prompt"));
`

// The picker shows one client at a time, switches content, and remembers the
// choice; a fresh block starts on the remembered client.
func TestConnectSetupPickerSwitchesAndRemembers(t *testing.T) {
	t.Parallel()
	out := runConnectJS(t, setupDOM+`
const { connectSetup, CLIENT_KEY } = await import("./js/connectsetup.js");
const url = "https://agentsmith.example.com";
const a = connectSetup(url);
const panel = () => text(panelOf(a));
console.log("DEFAULT:" + panel().includes("claude mcp add") + ":" + panel().includes("codex mcp add"));
fire(tab(a, "codex"), "click");
console.log("CODEX:" + panel().includes("codex mcp add") + ":" + panel().includes("claude mcp add"));
fire(tab(a, "http"), "click");
console.log("HTTP:" + panel().includes("AGENTSMITH_MCP_TOKEN") + ":" + panel().includes("bearer_token_env_var"));
fire(tab(a, "agentgrid"), "click");
console.log("GRID:" + panel().includes("roles.json") + ":" + panel().includes('"args":["mcp","https://agentsmith.example.com"]'));
console.log("SAVED:" + localStorage.getItem(CLIENT_KEY));
const b = connectSetup(url);
console.log("FRESH:" + text(panelOf(b)).includes("roles.json") + ":" + tab(b, "agentgrid").attrs["aria-selected"]);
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
	t.Parallel()
	out := runConnectJS(t, setupDOM+`
const { openCreate } = await import("./js/pages/connect.js");
const tok = "ask_TESTTOKEN";
const d = openCreate(ctx, { url: "https://agentsmith.example.com", opener: null,
  created: { token: tok, name: "agent-1", scope: "read", state: "active", expires_at: new Date(Date.now() + 864e5).toISOString() } });
const all = text(d);
console.log("SHOWN:" + all.includes(tok) + ":" + all.includes("Shown once"));
fire(copyPromptOf(d), "click");
await new Promise(r => setTimeout(r, 20));
for (const c of ["claude", "codex", "agentgrid", "http"]) fire(tab(d, c), "click");
console.log("COPIED:" + clip.length + ":" + clip.some(c => c.includes(tok)) + ":" + clip.some(c => c.includes("ask_")));
const prompt = find(d, n => n.tag === "pre" && n.classList.contains("cs-prompt-text")).textContent;
console.log("PROMPT_TOKEN:" + prompt.includes(tok) + ":" + prompt.includes("ask_"));
console.log("PROMPT_HAS:" + [
  "agentsmith mcp login 'https://agentsmith.example.com'",
  "claude mcp add --scope user agentsmith -- agentsmith mcp 'https://agentsmith.example.com'",
  "codex mcp add agentsmith -- agentsmith mcp 'https://agentsmith.example.com'",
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
	t.Parallel()
	out := runConnectJS(t, setupDOM+`
const card = connectCard(ctx, makeStore({ public_url: "https://agentsmith.example.com" }));
await card.loaded;
const s = text(card);
console.log("CARD:" + s.includes("Copy setup prompt for your agent") + ":" + s.includes("Set up by hand") + ":" + s.includes("agentsmith mcp login 'https://agentsmith.example.com'"));
`)
	if !strings.Contains(out, "CARD:true:true:true") {
		t.Fatalf("card: %s", out)
	}
}

// HTTP step 1 says who can read an exported token and how to drop it. On a
// page served over plain http (not loopback) one warning sits above the
// steps for every choice, and every command and copy button stays.
func TestConnectSetupHTTPWarnings(t *testing.T) {
	t.Parallel()
	out := runConnectJS(t, setupDOM+`
const { connectSetup, manualSteps, plainHTTP } = await import("./js/connectsetup.js");
const url = "https://agentsmith.example.com";
const all = n => [n, ...(n.kids || []).flatMap(all)];
const wrap = xs => { const d = document.createElement("ol"); d.append(...xs); return d; };
const steps = wrap(manualSteps(url, "http"));
console.log("STEP1:" + text(steps).includes("unset AGENTSMITH_MCP_TOKEN") + ":" + text(steps).includes("tool shells"));
const warning = "This dashboard uses plain HTTP: the token is sent unencrypted unless the network itself is encrypted (for example a tailnet).";
const plain = connectSetup(url, { insecure: true });
const buttons = n => all(n).filter(x => x.tag === "button" && (x.classList.contains("copy-btn") || x.classList.contains("cs-copy-prompt"))).length;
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
	t.Parallel()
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
	t.Parallel()
	out := runConnectJS(t, setupDOM+`
const card = connectCard(ctx, makeStore({ public_url: "https://agentsmith.example.com" }));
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
	t.Parallel()
	out := runConnectJS(t, setupDOM+`
const { setupPrompt, needsAllowHTTP, manualSteps } = await import("./js/connectsetup.js");
const all = n => [n, ...(n.kids || []).flatMap(all)];
function check(url) {
  const sn = snippets(url);
  const cmds = [sn.login, ...sn.clients.map(c => c.bridge)];
  const withFlag = cmds.filter(c => c.includes("--allow-http")).length;
  const grid = JSON.parse(sn.clients[2].bridge).fleet_watcher.mcpServers.agentsmith.args;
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

// Every generated shell command single-quotes the URL as one argument: zsh
// rejects an unquoted bracketed IPv6 URL ("no matches found"). Run the
// commands through zsh and sh with the program swapped for printf and check
// each URL arrives as one argument, flags after it.
func TestCommandsQuoteTheURL(t *testing.T) {
	t.Parallel()
	out := runConnectJS(t, setupDOM+`
const { setupPrompt } = await import("./js/connectsetup.js");
const url = "http://[fd00::1]:7878";
const sn = snippets(url);
const cmds = [sn.login, sn.clients[0].bridge, sn.clients[1].bridge];
const prompt = setupPrompt(url);
console.log("CMDS:" + JSON.stringify(cmds));
console.log("INPROMPT:" + cmds.every(c => prompt.includes(c)));
// The shell commands in the prompt are its backticked spans with "mcp".
const spans = (prompt.match(/\x60[^\x60]*mcp[^\x60]*\x60/g) || []).filter(x => x.includes("http://"));
console.log("UNQUOTED:" + /[^']http:\/\/\[/.test(cmds.join(" ")) + ":" + spans.length + ":" + spans.some(x => /[^']http:\/\/\[/.test(x)));
`)
	var cmds []string
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(line, "CMDS:"); ok {
			if err := json.Unmarshal([]byte(v), &cmds); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(cmds) != 3 || !strings.Contains(out, "INPROMPT:true") || !strings.Contains(out, "UNQUOTED:false:4:false") {
		t.Fatalf("commands: %s", out)
	}
	want := []string{
		"agentsmith|mcp|login|http://[fd00::1]:7878|--allow-http",
		"claude|mcp|add|--scope|user|agentsmith|--|agentsmith|mcp|http://[fd00::1]:7878|--allow-http",
		"codex|mcp|add|agentsmith|--|agentsmith|mcp|http://[fd00::1]:7878|--allow-http",
	}
	for _, shell := range []string{"zsh", "sh"} {
		bin, err := exec.LookPath(shell)
		if err != nil {
			continue
		}
		for i, c := range cmds {
			// "prog a b" → p prog a b, where p prints its arguments joined by |.
			script := `p() { (IFS='|'; printf '%s\n' "$*"); }; p ` + c
			got, err := exec.Command(bin, "-c", script).CombinedOutput()
			if err != nil {
				t.Fatalf("%s rejects %q: %v\n%s", shell, c, err, got)
			}
			if strings.TrimSpace(string(got)) != want[i] {
				t.Errorf("%s: %q parsed as %q, want %q", shell, c, strings.TrimSpace(string(got)), want[i])
			}
		}
	}
}

// AgentGrid: a Claude worker needs an SDK role ("backend": "sdk"), because an
// Interactive CLI worker discards mcpServers; then a worker started with it.
func TestAgentGridNeedsSDKRole(t *testing.T) {
	t.Parallel()
	out := runConnectJS(t, setupDOM+`
const { manualSteps, setupPrompt } = await import("./js/connectsetup.js");
const url = "https://agentsmith.example.com";
const role = JSON.parse(snippets(url).clients[2].bridge);
const name = Object.keys(role)[0];
console.log("ROLE:" + name + ":" + role[name].backend + ":" + JSON.stringify(role[name].mcpServers.agentsmith.args));
const d = document.createElement("ol"); d.append(...manualSteps(url, "agentgrid"));
const s = text(d), p = setupPrompt(url);
console.log("HAND:" + s.includes('"backend":"sdk"') + ":" + s.includes("start a worker with that role") + ":" + s.includes("Interactive CLI workers ignore mcpServers"));
console.log("PROMPT:" + p.includes('"backend":"sdk"') + ":" + p.includes("start a worker with that role") + ":" + p.includes("Interactive CLI workers ignore mcpServers"));
`)
	for _, want := range []string{
		`ROLE:fleet_watcher:sdk:["mcp","https://agentsmith.example.com"]`,
		"HAND:true:true:true", "PROMPT:true:true:true",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
}

// Two mounted blocks (the card, and the Created dialog over it) have no ids
// in common; a choice in one moves the other; the prompt and "Set up by
// hand" are never open together.
func TestTwoBlocksUniqueIdsAndSync(t *testing.T) {
	t.Parallel()
	out := runConnectJS(t, setupDOM+`
const bus = {};
globalThis.addEventListener = (t, f) => { (bus[t] ||= []).push(f); };
globalThis.removeEventListener = (t, f) => { bus[t] = (bus[t] || []).filter(x => x !== f); };
globalThis.dispatchEvent = e => { (bus[e.type] || []).forEach(f => f(e)); return true; };
globalThis.CustomEvent = class { constructor(t, o) { this.type = t; this.detail = o && o.detail; } };
const { connectSetup } = await import("./js/connectsetup.js");
const url = "https://agentsmith.example.com";
const a = connectSetup(url, { card: true, insecure: false }), b = connectSetup(url, { insecure: false });
const ids = el => (function all(n) { return [n, ...(n.kids || []).flatMap(all)]; })(el).map(n => n.attrs && n.attrs.id).filter(Boolean);
const shared = ids(a).filter(x => ids(b).includes(x));
console.log("SHARED:" + JSON.stringify(shared) + ":" + ids(a).length);
fire(tab(b, "codex"), "click");
console.log("SYNC:" + tab(a, "codex").attrs["aria-selected"] + ":" + text(panelOf(a)).includes("codex mcp add"));
const details = n => (function all(x) { return [x, ...(x.kids || []).flatMap(all)]; })(n).filter(x => x.tag === "details");
const [promptD, manualD] = [details(b).find(x => x.classList.contains("cs-prompt")), details(b).find(x => x.classList.contains("cs-manual"))];
promptD.open = true; fire(promptD, "toggle");
manualD.open = true; fire(manualD, "toggle");
console.log("EXCL1:" + promptD.open + ":" + manualD.open);
promptD.open = true; fire(promptD, "toggle");
console.log("EXCL2:" + promptD.open + ":" + manualD.open);
`)
	for _, want := range []string{
		"SHARED:[]", "SYNC:true:true", "EXCL1:false:true", "EXCL2:true:false",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
}
