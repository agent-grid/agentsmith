package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

// runCopyJS runs a script against static/js/copy.js under Node (see
// testutil.NodePath for a machine without it).
func runCopyJS(t *testing.T, body string) string {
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
	if err := os.WriteFile(script, []byte(`import { copyText } from "./js/copy.js";`+"\n"+body), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := nodeCommand(node, script).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// Copy works on a plain-http tailnet origin: the clipboard API first (only
// in a secure context), then a hidden textarea and execCommand inside the
// open dialog, else false so the caller selects the text.
func TestCopyFallbackOrder(t *testing.T) {
	t.Parallel()
	out := runCopyJS(t, `
const log = [];
function env({ secure = true, clipboard = "ok", exec = true } = {}) {
  const container = { appendChild: el => { log.push("append:" + el.where); } };
  const doc = {
    body: { appendChild: el => { log.push("append:body"); } },
    activeElement: { focus: () => log.push("refocus") },
    createElement: () => ({ where: "dialog", value: "", setAttribute() {}, select() { log.push("select:" + this.value); }, remove() { log.push("remove"); } }),
    execCommand: cmd => { log.push("exec:" + cmd); return exec; },
  };
  const nav = clipboard === "none" ? {} : { clipboard: { writeText: async t => { log.push("api:" + t); if (clipboard === "deny") throw new Error("denied"); } } };
  return { env: { isSecureContext: secure, navigator: nav, document: doc }, container };
}
const run = async (name, opts) => {
  log.length = 0;
  const e = env(opts);
  const how = await copyText("curl x | sh", { env: e.env, container: e.container });
  console.log(name + "=" + how + " [" + log.join(",") + "]");
};
await run("secure", {});
await run("insecure", { secure: false });
await run("noapi", { clipboard: "none" });
await run("denied", { clipboard: "deny" });
await run("nothing", { secure: false, exec: false });
`)
	want := strings.Join([]string{
		"secure=clipboard [api:curl x | sh]",
		"insecure=execCommand [append:dialog,select:curl x | sh,exec:copy,remove,refocus]",
		"noapi=execCommand [append:dialog,select:curl x | sh,exec:copy,remove,refocus]",
		"denied=execCommand [api:curl x | sh,append:dialog,select:curl x | sh,exec:copy,remove,refocus]",
		"nothing=false [append:dialog,select:curl x | sh,exec:copy,remove,refocus]",
	}, "\n")
	if out != want {
		t.Fatalf("got\n%s\nwant\n%s", out, want)
	}
}
