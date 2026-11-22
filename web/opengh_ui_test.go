package web

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runOpenJS runs a script against static/js/opengh.js under Node, and skips
// where Node is not installed.
func runOpenJS(t *testing.T, body string) string {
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
	script := filepath.Join(dir, "check.mjs")
	if err := os.WriteFile(script, []byte(`import { copyNow, watchOpen } from "./js/opengh.js";`+"\n"+body), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, script).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// The copy happens inside the click, before it returns: execCommand first
// (plain http too), the clipboard API only started when that fails, and
// nothing awaited before the link's navigation.
func TestConnectCopyIsSynchronous(t *testing.T) {
	out := runOpenJS(t, `
const log = [];
function env({ exec = true, secure = true } = {}) {
  const doc = {
    body: { appendChild: () => log.push("append") },
    activeElement: { focus: () => {} },
    createElement: () => ({ value: "", setAttribute() {}, select() { log.push("select"); }, remove() {} }),
    execCommand: c => { log.push("exec:" + c); return exec; },
  };
  return { isSecureContext: secure, document: doc, navigator: { clipboard: { writeText: () => { log.push("api"); return Promise.resolve(); } } } };
}
for (const [name, o] of [["exec ok", {}], ["exec fails, secure", { exec: false }], ["exec fails, http", { exec: false, secure: false }]]) {
  log.length = 0;
  const how = copyNow("WDJB-MJHT", { env: env(o) });
  log.push("returned");
  console.log(name + "=" + how + " [" + log.join(",") + "]");
}`)
	want := strings.Join([]string{
		"exec ok=execCommand [append,select,exec:copy,returned]",
		"exec fails, secure=clipboard [append,select,exec:copy,api,returned]",
		"exec fails, http=false [append,select,exec:copy,returned]",
	}, "\n")
	if out != want {
		t.Fatalf("got\n%s\nwant\n%s", out, want)
	}
}

// When GitHub doesn't open in a new tab (a webview, a popup blocker), the
// page keeps focus and the fallback shows after the delay; a blur or a
// hidden page means it opened, and no fallback shows.
func TestConnectOpenFallback(t *testing.T) {
	out := runOpenJS(t, `
function env({ focus = true }) {
  const on = {};
  const doc = { hidden: false, hasFocus: () => focus, addEventListener: (k, f) => { on["doc:" + k] = f; }, removeEventListener() {} };
  return { on, doc, env: { document: doc, addEventListener: (k, f) => { on[k] = f; }, removeEventListener() {}, setTimeout, clearTimeout } };
}
const run = (name, act) => new Promise(r => {
  const e = env(act === "focus-lost" ? { focus: false } : {});
  let blocked = false;
  watchOpen({ env: e.env, delay: 20, onBlocked: () => { blocked = true; } });
  if (act === "blur") e.on.blur();
  if (act === "hidden") { e.doc.hidden = true; e.on["doc:visibilitychange"](); }
  setTimeout(() => { console.log(name + "=" + blocked); r(); }, 40);
});
await run("blocked", "none");
await run("opened (blur)", "blur");
await run("opened (hidden)", "hidden");
await run("opened (focus lost)", "focus-lost");`)
	want := "blocked=true\nopened (blur)=false\nopened (hidden)=false\nopened (focus lost)=false"
	if out != want {
		t.Fatalf("got\n%s\nwant\n%s", out, want)
	}
}
