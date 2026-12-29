package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

// runGHStateJS runs a script against static/js/ghstate.js under Node
// (see testutil.NodePath for a machine without it).
func runGHStateJS(t *testing.T, body string) string {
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
	if err := os.WriteFile(script, []byte(`import * as gs from "./js/ghstate.js";`+"\n"+body), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := nodeCommand(node, script).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// The GitHub card shows one state per Settings: one Connect GitHub button
// when nothing is connected, "Connected with a token" for a PAT-only setup.
func TestGitHubCardState(t *testing.T) {
	t.Parallel()
	out := runGHStateJS(t, `
const s = (state, token) => ({github_token_set: token, github_app: state ? {state} : undefined});
console.log([
  gs.cardState(s("demo_disabled", true)),
  gs.cardState(s("connected", false)),
  gs.cardState(s("reconnect_needed", true)),
  gs.cardState(s("not_configured", true)),
  gs.cardState(s("disconnected", true)),
  gs.cardState(s("not_configured", false)),
  gs.cardState(s(null, false)),
  gs.cardState(s("disconnected", false)),
  gs.githubReady(s("connected", false)),
  gs.githubReady(s("disconnected", false)),
].join(","));`)
	want := "demo,connected,reconnect,token,token,setup,setup,connect,true,false"
	if out != want {
		t.Fatalf("card states %q, want %q", out, want)
	}
}

// The registration link is fixed: read-only permissions, private, and no
// webhook, callback or setup URL; an org name that is not a login gives no
// link.
func TestCreateAppURL(t *testing.T) {
	t.Parallel()
	out := runGHStateJS(t, `
console.log(gs.createURL("Agent Smith ab2c", ""));
console.log(gs.createURL("Agent Smith ab2c", "acme-org"));
console.log(JSON.stringify([gs.createURL("x", "acme/../evil"), gs.createURL("x", "-acme"), gs.createURL("x", "a".repeat(40)), gs.createURL("x", "acme?x=1")]));
console.log([gs.CLIENT_ID_RE.test("Iv23liABC.12"), gs.CLIENT_ID_RE.test("Iv1<script>"), gs.CLIENT_ID_RE.test("abc")].join(","));`)
	lines := strings.Split(out, "\n")
	if len(lines) != 4 {
		t.Fatalf("output %q", out)
	}
	user := "https://github.com/settings/apps/new?name=Agent+Smith+ab2c&url=https%3A%2F%2Fgithub.com%2Fagent-grid%2Fagentsmith&public=false&actions=read&administration=read&metadata=read"
	if lines[0] != user {
		t.Fatalf("user link %q", lines[0])
	}
	if !strings.HasPrefix(lines[1], "https://github.com/organizations/acme-org/settings/apps/new?name=") {
		t.Fatalf("org link %q", lines[1])
	}
	for _, l := range lines[:2] {
		for _, banned := range []string{"webhook", "callback", "setup_url", "request_oauth", "write"} {
			if strings.Contains(l, banned) {
				t.Fatalf("link %q has %q", l, banned)
			}
		}
	}
	if lines[2] != `["","","",""]` {
		t.Fatalf("bad org names gave links: %s", lines[2])
	}
	if lines[3] != "true,false,false" {
		t.Fatalf("client ID shapes %q", lines[3])
	}
}

// A device flow started from a pasted Client ID resumes like one for a
// configured app; a connected card with a saved own app (candidate) also
// asks the server, because Connect with this app can start a flow while an
// app is connected; the token state always offers a GitHub action.
func TestGitHubResumeAndTokenAction(t *testing.T) {
	t.Parallel()
	out := runGHStateJS(t, `
const s = (state, token, cand) => ({github_token_set: token, github_app: {state, candidate: cand ? {client_id: "Iv23liX"} : undefined}});
console.log([
  gs.shouldResume(s("not_configured", false, true)),
  gs.shouldResume(s("not_configured", false, false)),
  gs.shouldResume(s("disconnected", false, false)),
  gs.shouldResume(s("reconnect_needed", false, false)),
  gs.shouldResume(s("connected", false, false)),
  gs.shouldResume(s("connected", false, true)),
  gs.shouldResume(s("demo_disabled", true, false)),
  gs.shouldResume(s("not_configured", true, true)),
  gs.tokenAction(s("not_configured", true, false)),
  gs.tokenAction(s("disconnected", true, false)),
].join(","));`)
	want := "true,false,true,true,false,true,false,true,Set up GitHub,Connect GitHub"
	if out != want {
		t.Fatalf("got %q, want %q", out, want)
	}
}
