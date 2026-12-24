package web

import (
	"os"
	"path/filepath"
	"testing"
)

// The Windows tab of Add machine says, above the command, what a Windows
// machine gets today: watch only, linking #227 (SPEC §3.6, stage 1). It is
// never labelled a bare "preview". The runner-invitation refusal says Windows
// is watch-only and never tells the user to add the runner afterwards (#350).
func TestWindowsTabWatchOnlyNote(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dom := filepath.Join(dir, "dom.mjs")
	if err := os.WriteFile(dom, []byte(fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
Node.prototype.replaceChildren = function (...xs) { this.kids = []; this.append(...xs.filter(x => x !== null && x !== undefined)); };
globalThis.HTMLElement = Node;
globalThis.matchMedia = () => ({ matches: false, addEventListener() {}, removeEventListener() {} });
globalThis.localStorage = { getItem: () => null, setItem() {}, removeItem() {} };
const am = await import("./js/addmachine.js");
const walk = (n, f) => { f(n); for (const k of n.kids || []) walk(k, f); };
const text = n => n.textContent.replace(/\s+/g, " ").replace(/\( /g, "(").replace(/ \)/g, ")").trim();
const res = { windows: "ok", powershell_command: "full-line", powershell_short_command: "short-line", command: "sh-line" };
const req = { uses: 1, ttl_minutes: 15 };
const notes = (box) => { const out = []; walk(box, n => { if (n.attrs && n.attrs.role === "note") out.push(n); }); return out; };
const links = (n) => { const out = []; walk(n, k => { if (k.attrs && k.attrs.href) out.push(k.attrs.href); }); return out; };

const win = am.platformCommandBox(res, req, true);
const [note] = notes(win);
console.log("windows", note ? text(note) : "none", note ? links(note).join(",") : "");
console.log("unix", notes(am.platformCommandBox(res, req, false)).length, /preview/i.test(text(win)));
const runner = am.platformCommandBox({ windows: "runner_unsupported" }, req, true);
console.log("runner", text(runner).startsWith("Windows cannot use this invitation: it also creates a runner"),
  text(runner).endsWith("Windows is watch-only for now: AgentSmith can’t create runners there yet (#227)."), /add the runner|afterwards|setup guide/i.test(text(runner)));
process.exit(0);`)
	want := "windows Watch only: the agent joins and shows the runners already on this machine. AgentSmith can’t create runners on Windows yet (#227). https://github.com/agent-grid/agentsmith/issues/227\n" +
		"unix 0 false\n" +
		"runner true true false"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
