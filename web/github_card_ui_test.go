package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

// fakeDOM is just enough DOM to render the Settings GitHub card under Node.
// Like the real Element.append, append turns null into the text "null", so
// a stray null child shows up in textContent exactly as in a browser.
const fakeDOM = `
class Node {
  constructor(tag) { this.tag = tag; this.kids = []; this.attrs = {}; this.parent = null; this.listeners = {};
    this.classList = { set: new Set(), add: (...c) => c.forEach(x => this.classList.set.add(x)), remove: (...c) => c.forEach(x => this.classList.set.delete(x)),
      toggle: (c, on) => { (on ?? !this.classList.set.has(c)) ? this.classList.set.add(c) : this.classList.set.delete(c); }, contains: c => this.classList.set.has(c) };
    this.dataset = {}; this.style = {}; this.value = ""; }
  appendChild(n) { n.parent = this; this.kids.push(n); return n; }
  append(...xs) { for (const x of xs) this.appendChild(x instanceof Node ? x : new Text(String(x))); }
  prepend(...xs) { for (const x of xs.reverse()) { const n = x instanceof Node ? x : new Text(String(x)); n.parent = this; this.kids.unshift(n); } }
  insertBefore(n, ref) { const i = this.kids.indexOf(ref); n.parent = this; if (i < 0) this.kids.push(n); else this.kids.splice(i, 0, n); return n; }
  remove() { if (this.parent) this.parent.kids = this.parent.kids.filter(k => k !== this); }
  replaceWith(n) { if (!this.parent) return; const i = this.parent.kids.indexOf(this); n.parent = this.parent; this.parent.kids[i] = n; }
  get firstChild() { return this.kids[0] || null; }
  get children() { return this.kids.filter(k => !(k instanceof Text)); }
  get nextSibling() { if (!this.parent) return null; const k = this.parent.kids; return k[k.indexOf(this) + 1] || null; }
  setAttribute(k, v) { this.attrs[k] = String(v); if (k === 'class') { this.classList.set = new Set(String(v).split(/\s+/).filter(Boolean)); } }
  getAttribute(k) { return this.attrs[k] ?? null; }
  removeAttribute(k) { delete this.attrs[k]; }
  set className(v) { this.setAttribute('class', v); } get className() { return [...this.classList.set].join(' '); }
  addEventListener(t, f) { (this.listeners[t] ||= []).push(f); }
  removeEventListener() {}
  querySelector() { return null; } querySelectorAll() { return []; }
  contains(n) { for (let x = n; x; x = x.parent) if (x === this) return true; return false; }
  focus() {} blur() {} scrollIntoView() {}
  get isConnected() { return true; }
  get textContent() { return this.kids.map(k => k.textContent).join(' '); }
  set textContent(v) { this.kids = []; if (v !== '') this.append(String(v)); }
}
class Text extends Node { constructor(s) { super('#text'); this.s = s; } get textContent() { return this.s; } }
globalThis.Node = Node;
globalThis.document = { createElement: t => new Node(t), createElementNS: (_, t) => new Node(t), createTextNode: s => new Text(s),
  addEventListener() {}, removeEventListener() {}, activeElement: null, body: new Node('body'), documentElement: new Node('html'), title: 'Settings' };
globalThis.window = globalThis;
globalThis.CustomEvent = class { constructor(t) { this.type = t; } };
const store = new Map([['agentsmith.mock', '1'], ['agentsmith.mock.gh', globalThis.GH_STATE]]);
globalThis.sessionStorage = { getItem: k => store.get(k) ?? null, setItem: (k, v) => store.set(k, String(v)), removeItem: k => store.delete(k) };
Object.defineProperty(globalThis, 'location', { value: { search: '', hash: '#/settings' } });
globalThis.requestAnimationFrame = f => setTimeout(f, 0);
globalThis.getSelection = () => ({ removeAllRanges() {}, addRange() {} });
`

// waitForJS polls a condition for up to 10 seconds, then names it on timeout.
const waitForJS = `
async function waitFor(cond, what) {
  const deadline = performance.now() + 10000;
  while (!cond()) {
    if (performance.now() >= deadline) throw new Error("Timed out waiting for " + what);
    await new Promise(r => setTimeout(r, 10));
  }
}
`

// A resumed flow replaces the initial card, even when already connected.
const cardReady = waitForJS + `
if (GH_STATE === "connected_pending") {
  await waitFor(() => card.textContent.includes("Copy code and open GitHub"), "the resumed device code");
} else if (GH_STATE === "ownconfirm" || GH_STATE === "connected_ownconfirm") {
  await waitFor(() => card.textContent.includes("Yes, connect as"), "GitHub account confirmation");
} else {
  await waitFor(() => !card.textContent.includes("Loading repos…") && !card.textContent.includes("Sync: checking…"), "GitHub repos and sync status");
}
`

// runCardJS renders the GitHub card for one mock ?gh= state and prints the
// card's text once the repo list has loaded.
func runCardJS(t *testing.T, ghState string) string {
	t.Helper()
	return runCardScript(t, ghState, cardReady+`
console.log(card.textContent.replace(/\s+/g, " ").trim());`)
}

// runCardFlowJS: from a fresh install, click Connect GitHub, then print the
// visible text before and right after "Copy code and open GitHub".
func runCardFlowJS(t *testing.T) string {
	t.Helper()
	return runCardScript(t, "connect", waitForJS+`document.createRange = () => ({ selectNodeContents() {} });
const find = (n, id) => n.attrs && n.attrs.id === id ? n : n.kids.map(k => find(k, id)).find(Boolean);
const visible = n => n.classList && n.classList.contains("hidden") ? "" : n.tag === "#text" ? n.s : n.kids.map(visible).join(" ");
const flat = n => visible(n).replace(/\s+/g, " ").trim();
find(card, "gh-connect").listeners.click[0]();
await waitFor(() => find(card, "gh-go"), "the GitHub device link");
console.log(flat(card));
find(card, "gh-go").listeners.click[0]();
console.log(flat(card));`)
}

func runCardScript(t *testing.T, ghState, tail string) string {
	t.Helper()
	return runCardWithAPI(t, ghState, "", tail)
}

// Install overrides before the card starts discovery and reads sync status.
func runCardWithAPI(t *testing.T, ghState, setup, tail string) string {
	t.Helper()
	node := testutil.NodePath(t)
	dir := t.TempDir()
	if err := os.CopyFS(filepath.Join(dir, "js"), os.DirFS("static/js")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"type": "module"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dom.mjs"), []byte("globalThis.GH_STATE = "+`"`+ghState+`"`+";\n"+fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "check.mjs")
	body := `import "./dom.mjs";
const { api } = await import("./js/api.js");
const { githubCard } = await import("./js/pages/github.js");
const st = await api.settings();
const listeners = [];
const store = { st, button: b => b, onChange: f => listeners.push(f), busy: false,
  write: async () => st, watch: async () => true };
const ctx = { reload() {}, query: new URLSearchParams() };
` + setup + `
const card = githubCard(ctx, store, { open() {} });
` + tail + `
process.exit(0);
`
	if err := os.WriteFile(script, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := nodeCommand(node, script).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// The connected card never shows a stray "null" (a null child passed to
// append), with or without your own app saved.
func TestConnectedCardHasNoNullText(t *testing.T) {
	t.Parallel()
	for _, gh := range []string{"connected", "connected_own"} {
		out := runCardJS(t, gh)
		if !strings.Contains(out, "@octo-admin") || !strings.Contains(out, "acme/web") {
			t.Fatalf("%s: card did not render: %q", gh, out)
		}
		if strings.Contains(strings.ToLower(out), "null") || strings.Contains(out, "undefined") {
			t.Fatalf("%s: card text has null/undefined: %q", gh, out)
		}
	}
}

// The webview case (#149): after "Copy code and open GitHub" the plain
// same-page link always shows at once, whether or not a tab opened.
func TestConnectShowsOpenLinkAfterClick(t *testing.T) {
	t.Parallel()
	out := runCardFlowJS(t)
	parts := strings.Split(out, "\n")
	if len(parts) != 2 || strings.Contains(parts[0], "Open github.com/login/device") ||
		strings.Contains(parts[0], "dedicated GitHub account") || !strings.Contains(parts[0], "Only use a code you started here") ||
		!strings.Contains(parts[1], "Didn't open? Open github.com/login/device") || !strings.Contains(parts[1], "WDJB-MJHT") {
		t.Fatalf("before/after click:\n%s", out)
	}
}

// Connected, with a flow this session started for a saved own app still
// pending: a reload brings the code screen back instead of the connected
// view, and the old connection stays active until the confirm.
func TestConnectedResumesPendingCandidateFlow(t *testing.T) {
	t.Parallel()
	out := runCardJS(t, "connected_pending")
	if !strings.Contains(out, "WDJB-MJHT") || !strings.Contains(out, "Copy code and open GitHub") ||
		!strings.Contains(out, "Only use a code you started here") || strings.Contains(out, "@octo-admin") ||
		strings.Contains(out, "Disconnect") {
		t.Fatalf("card: %q", out)
	}
}

// Connected, own app approved on GitHub and waiting for the confirm: the
// card asks to confirm the account, keeps the old app until then, and the
// confirm makes the saved app the active connection.
func TestConnectedOwnConfirmKeepsOldThenActivatesNewApp(t *testing.T) {
	t.Parallel()
	out := runCardScript(t, "connected_ownconfirm", cardReady+`
const visible = n => n.classList && n.classList.contains("hidden") ? "" : n.tag === "#text" ? n.s : n.kids.map(visible).join(" ");
const flat = n => visible(n).replace(/\s+/g, " ").trim();
const findByText = (n, tag, text) => n.tag === tag && n.textContent.includes(text) ? n : n.kids.map(k => findByText(k, tag, text)).find(Boolean);
console.log(flat(card));
console.log((await api.settings()).github_app.client_id);
await findByText(card, "button", "Yes, connect as @octo-admin").listeners.click[0]();
const app = (await api.settings()).github_app;
console.log(app.state + "," + app.client_id + "," + (app.candidate ? "candidate" : "none"));`)
	parts := strings.Split(out, "\n")
	if len(parts) != 3 || !strings.Contains(parts[0], "One more step: confirm it's you") ||
		!strings.Contains(parts[0], "Yes, connect as @octo-admin") || !strings.Contains(parts[0], "Your current connection stays until you confirm.") {
		t.Fatalf("confirm card: %q", out)
	}
	if parts[1] != "Iv23liSxKSwA1fXRMZZ9" {
		t.Fatalf("old app changed before confirm: %q", parts[1])
	}
	if parts[2] != "connected,Iv23liMOCKAPP001,none" {
		t.Fatalf("after confirm: %q", parts[2])
	}
}

// A flow that ends without a new connection leaves the connected card, never
// "Reconnect needed": the current connection still works (#754).
func TestConnectedCardSurvivesAFailedFlow(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ setup, wait, want string }{
		"no code to show": {`let asked = 0, cancelled = 0;
api.githubDeviceStatus = async () => { asked++; return { state: "pending" }; };
api.githubDeviceCancel = async () => { cancelled++; };`, `asked === 2 && cancelled === 1`, ""},
		"the confirm fails": {`api.githubDeviceStatus = async () => ({ state: "awaiting_confirmation", flow_id: "f" });
api.githubDeviceConfirm = async () => { throw new Error("GitHub did not answer."); };`, `card.textContent.includes("GitHub did not answer.")`, "GitHub did not answer."},
	} {
		out := runCardWithAPI(t, "connected_pending", tc.setup, waitForJS+`
await waitFor(() => `+tc.wait+`, "the end of the flow");
await waitFor(() => card.textContent.includes("Disconnect"), "the connected card");
console.log(card.textContent.replace(/\s+/g, " ").trim());`)
		if !strings.Contains(out, "@octo-admin") || !strings.Contains(out, tc.want) || strings.Contains(out, "Reconnect needed") || strings.Contains(out, "Connecting…") {
			t.Errorf("%s: %q", name, out)
		}
	}
}

// Your own app approved on GitHub, waiting for the confirm: the card says
// plainly that one more step is needed, and never that it is connected.
func TestPendingConfirmCardSaysOneMoreStep(t *testing.T) {
	t.Parallel()
	out := runCardJS(t, "ownconfirm")
	if !strings.Contains(out, "One more step: confirm it's you") || !strings.Contains(out, "Yes, connect as @octo-admin") ||
		!strings.Contains(out, "Not connected until you confirm.") || strings.Contains(out, "Connected ") {
		t.Fatalf("card: %q", out)
	}
}
