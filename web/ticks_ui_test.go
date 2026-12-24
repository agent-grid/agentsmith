package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

func runTicksJS(t *testing.T, body string) string {
	t.Helper()
	node := testutil.NodePath(t)
	dir := t.TempDir()
	if err := os.CopyFS(filepath.Join(dir, "js"), os.DirFS("static/js")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"type": "module"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "check.mjs")
	if err := os.WriteFile(script, []byte(`import { rowSaver, mergeWatch } from "./js/ticks.js";`+"\n"+body), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := nodeCommand(node, script).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// Quick ticks on one row: saves run in order, each sends the row's intent
// when it starts, only the newest completion paints the row, and the box
// always ends at what the server saved.
func TestRepoRowRapidTicks(t *testing.T) {
	t.Parallel()
	out := runTicksJS(t, `
async function scenario(name, clicks, fails) {
  let saved = false, n = 0;
  const sent = [], notes = [];
  const box = { checked: false };
  const tick = rowSaver({
    name: "acme/web", box,
    isWatched: () => saved,
    send: async (_, want) => { const i = n++; sent.push(want); await new Promise(r => setTimeout(r, 5)); if (fails.includes(i)) throw new Error("no"); saved = want; },
    show: s => { if (s.kind !== "saving") notes.push(s.kind + (s.kind === "ok" ? ":" + s.want : "")); },
  });
  let last;
  for (const c of clicks) {
    if (c === "wait") { await last; continue; }
    box.checked = c; last = tick();
  }
  await last;
  console.log(name + " sent=" + sent.join("|") + " saved=" + saved + " box=" + box.checked + " notes=" + notes.join("|"));
}
await scenario("on-off-on, first fails", [true, false, true], [0]);
await scenario("on-off-on, all fail", [true, false, true], [0, 1, 2]);
await scenario("on-off before any save", [true, false], []);
await scenario("on, saved, off fails", [true, "wait", false], [1]);
await scenario("on fails, then on again", [true, "wait", true], [0]);`)
	want := strings.Join([]string{
		// The first save fails; the row's intent is still on, so the next
		// saves send on and succeed.
		"on-off-on, first fails sent=true|true|true saved=true box=true notes=ok:true",
		"on-off-on, all fail sent=true|true|true saved=false box=false notes=err",
		// Each save sends the intent when it starts (off by then), never
		// skipped on the cache.
		"on-off before any save sent=false|false saved=false box=false notes=ok:false",
		"on, saved, off fails sent=true|false saved=true box=true notes=ok:true|err",
		// A failed tick rolls back to the server's state (off).
		"on fails, then on again sent=true|true saved=true box=true notes=err|ok:true",
	}, "\n")
	if out != want {
		t.Fatalf("got\n%s\nwant\n%s", out, want)
	}
}

// Responses from ticks on different rows can arrive out of order: each one
// updates only its own repo in the cache, so an older response never erases
// a newer save (add A, add B; B's [A,B] lands first, A's older [A] last).
func TestWatchCacheIgnoresOtherRowsInResponses(t *testing.T) {
	t.Parallel()
	out := runTicksJS(t, `
let cache = [];
cache = mergeWatch(cache, "acme/b", ["acme/a", "acme/b"]); // B's response first
cache = mergeWatch(cache, "acme/a", ["acme/a"]);           // A's older response last
console.log(cache.slice().sort().join(","));
cache = mergeWatch(cache, "acme/b", ["acme/a"]);           // untick B: saved off
console.log(cache.join(","));
cache = mergeWatch(cache, "Acme/C", ["acme/a", "acme/c"]); // case-insensitive
console.log(cache.join(","));`)
	if out != "acme/a,acme/b\nacme/a\nacme/a,acme/c" {
		t.Fatalf("cache: %q", out)
	}
}
