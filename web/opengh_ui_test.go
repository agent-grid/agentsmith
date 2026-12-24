package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

// runOpenJS runs a script against static/js/opengh.js under Node (see
// testutil.NodePath for a machine without it).
func runOpenJS(t *testing.T, body string) string {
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
	if err := os.WriteFile(script, []byte(`import { copyNow } from "./js/opengh.js";`+"\n"+body), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := nodeCommand(node, script).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// The copy happens inside the click, before it returns: execCommand first
// (plain http too), the clipboard API only started when that fails, and
// nothing awaited before the link's navigation.
func TestConnectCopyIsSynchronous(t *testing.T) {
	t.Parallel()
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
