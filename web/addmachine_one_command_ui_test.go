package web

import (
	"os"
	"path/filepath"
	"testing"
)

// Add machine shows one command per tab and no second form (#348): the short
// link for a short invitation, the full command for a long token and for the
// installer fallback. Nothing is folded behind a disclosure.
func TestAddMachineShowsOneCommand(t *testing.T) {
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
const find = (box, ok) => { const out = []; walk(box, n => { if (ok(n)) out.push(n); }); return out; };
// What one tab shows: every command line, how many disclosures, and whether
// any text offers a second form.
const show = (name, res, req, windows) => {
  const box = am.platformCommandBox(res, req, windows);
  const commands = find(box, n => n.tag === "pre").map(n => n.textContent);
  const folded = find(box, n => n.tag === "details" || n.tag === "summary").length;
  const offers = /show full command/i.test(box.textContent);
  const title = find(box, n => n.classList.contains("copybox-title")).map(n => n.textContent.replace(/\s+/g, " ").trim().slice(0, 40));
  console.log(name + ": " + JSON.stringify(commands) + " folded " + folded + " offers " + offers + " | " + title.join(";"));
};
const short = { windows: "ok", command: "sh-full", short_command: "sh-short", powershell_command: "ps-full", powershell_short_command: "ps-short" };
const long = { windows: "ok", command: "sh-full", powershell_command: "ps-full" };
const once = { uses: 1, ttl_minutes: 15 };
show("short unix", short, once, false);
show("short windows", short, once, true);
show("long unix", long, { uses: 3, ttl_minutes: 240 }, false);
show("long windows", long, { uses: 3, ttl_minutes: 240 }, true);
show("fallback unix", { ...long, fallback: true }, { uses: 1, ttl_minutes: 15 }, false);
show("fallback windows", { ...long, fallback: true }, { uses: 1, ttl_minutes: 15 }, true);
process.exit(0);`)
	want := `short unix: ["sh-short"] folded 0 offers false | Run on the new machine
short windows: ["ps-short"] folded 0 offers false | Run in an elevated Windows PowerShell (R
long unix: ["sh-full"] folded 0 offers false | Run on the new machine
long windows: ["ps-full"] folded 0 offers false | Run in an elevated Windows PowerShell (R
fallback unix: ["sh-full"] folded 0 offers false | Full join command Short link unavailable
fallback windows: ["ps-full"] folded 0 offers false | Run in an elevated Windows PowerShell (R`
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
