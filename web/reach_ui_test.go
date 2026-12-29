package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

// runReachJS runs a script against static/js/reach.js under Node (see
// testutil.NodePath for a machine without it).
func runReachJS(t *testing.T, body string) string {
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
	if err := os.WriteFile(script, []byte(`import * as r from "./js/reach.js";`+"\n"+body), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := nodeCommand(node, script).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// The Add machine dialog offers the tailnet hint only for a dashboard on a
// Tailscale address or name. Addresses are built from the range bounds
// (100.64.0.0/10), not written out: they are range edges, not hosts.
func TestTailnetHint(t *testing.T) {
	t.Parallel()
	out := runReachJS(t, `
const v4 = (a, b, c, d) => "http://" + [a, b, c, d].join(".") + ":7878";
console.log([
  r.isTailnet(v4(100, 64, 0, 1)),
  r.isTailnet(v4(100, 127, 255, 254)),
  r.isTailnet(v4(100, 63, 255, 255)),
  r.isTailnet(v4(100, 128, 0, 0)),
  r.isTailnet(v4(192, 0, 2, 9)),
  r.isTailnet("https://dashboard.example" + r.TS_SUFFIX),
  r.isTailnet("https://dashboard.example" + r.TS_SUFFIX.toUpperCase() + "."),
  r.isTailnet("https://ts.net.example.com"),
  r.isTailnet("http://[" + "fd7a:115c:a1e0:" + ":1]:7878"),
  r.isTailnet("http://[2001:db8::1]:7878"),
  r.isTailnet("not a url"),
  r.dashboardAddress(v4(192, 0, 2, 9)),
  r.dashboardAddress("https://agentsmith.example.com"),
  r.dashboardAddress(""),
  r.TAILNET_STEPS.join(" && "),
].join(","));`)
	want := "true,true,false,false,false,true,true,false,true,false,false,192.0.2.9:7878,agentsmith.example.com,," +
		"curl -fsSL https://tailscale.com/install.sh | sh && sudo tailscale up"
	if out != want {
		t.Fatalf("got  %q\nwant %q", out, want)
	}
}

// The tailnet help in Add machine links to exactly two fixed Tailscale pages;
// the link allowlist keeps them and nothing that merely looks like them.
func TestTailnetHelpLinksRender(t *testing.T) {
	t.Parallel()
	node := testutil.NodePath(t)
	dir := t.TempDir()
	if err := os.CopyFS(filepath.Join(dir, "js"), os.DirFS("static/js")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"type": "module"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "check.mjs")
	body := `import { safeHref } from "./js/dom.js";
console.log([
  "https://tailscale.com/kb/1031/install-linux",
  "https://tailscale.com/download/mac",
  "https://tailscale.com/download/mac?x=1",
  "https://tailscale.com.evil.example/download/mac",
  "http://tailscale.com/download/mac",
  "https://tailscale.com/",
  "javascript:alert(1)",
  "https://t.me/fake_bot?startgroup=ABCDEFGHIJKLMNOPQRSTUVWXYZ",
  "https://t.me/fake_bot?start=ABCDEFGHIJKLMNOPQRSTUVWXYZ",
  "https://t.me/fake_bot?startgroup=ABCDEFGHIJKLMNOPQRSTUVWXYZ&admin=x",
  "https://t.me.evil.example/fake_bot?startgroup=ABCDEFGHIJKLMNOPQRSTUVWXYZ",
].map(u => safeHref(u) === null ? "dropped" : "kept").join(","));`
	if err := os.WriteFile(script, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := nodeCommand(node, script).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	if got, want := strings.TrimSpace(string(out)), "kept,kept,dropped,dropped,dropped,dropped,dropped,kept,dropped,dropped,dropped"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	// Add machine uses exactly those two.
	src, err := os.ReadFile("static/js/addmachine.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"https://tailscale.com/kb/1031/install-linux", "https://tailscale.com/download/mac"} {
		if !strings.Contains(string(src), "'"+u+"'") {
			t.Fatalf("addmachine.js no longer links %s", u)
		}
	}
}
