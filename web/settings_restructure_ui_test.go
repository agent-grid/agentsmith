package web

import (
	"strings"
	"testing"
)

// Settings is three cards. Use your own GitHub App lives in the GitHub
// card's ⋯ menu, shown only while disconnected; the connected card shows
// sync and runner status lines.
func TestGitHubCardMenuOnlyWhenDisconnected(t *testing.T) {
	t.Parallel()
	probe := `await new Promise(r => setTimeout(r, 600));
const find = (n, id) => n.attrs && n.attrs.id === id ? n : n.kids.map(k => find(k, id)).find(Boolean);
console.log((find(card, "gh-menu") ? "menu" : "nomenu") + " | " + card.textContent.replace(/\s+/g, " ").trim());`
	for _, tc := range []struct {
		gh, menu string
		want     []string
	}{
		{"connect", "menu", []string{"Connect GitHub"}},
		{"connected", "nomenu", []string{"Synced", "Can create runners: ask each time"}},
		{"runners", "nomenu", []string{"Can create runners: yes (remembered token)"}},
		{"token", "nomenu", []string{"Connected with a token", "Add repository"}},
	} {
		out := runCardScript(t, tc.gh, probe)
		if !strings.HasPrefix(out, tc.menu+" |") {
			t.Errorf("%s: %q, want %s", tc.gh, out, tc.menu)
		}
		for _, w := range tc.want {
			if !strings.Contains(out, w) {
				t.Errorf("%s: lacks %q: %q", tc.gh, w, out)
			}
		}
		if strings.Contains(out, "Advanced") || strings.Contains(out, "Poll token") {
			t.Errorf("%s: an Advanced control is back: %q", tc.gh, out)
		}
	}
}

// The words of the two status lines.
func TestGitHubStatusWords(t *testing.T) {
	t.Parallel()
	out := runCardScript(t, "connected", `const { syncWords, runnersWords } = await import("./js/pages/github.js");
const now = Date.parse("2026-11-22T14:10:00Z");
console.log([
  syncWords({ last_success_at: "2026-11-22T14:09:40Z" }, now),
  syncWords({ last_success_at: "2026-11-22T14:00:00Z" }, now),
  syncWords({}, now),
  syncWords({ last_success_at: "2026-11-22T14:02:00Z", last_error: "x" }, now).startsWith("Not syncing since "),
  runnersWords({ github_app: { sources: { registration: "provision_token" } } }),
  runnersWords({ github_app: { sources: { registration: "none" } } }),
].join("|"));`)
	want := "Synced 20s ago|Synced 10m ago|Not synced yet|true|Can create runners: yes (remembered token)|Can create runners: ask each time"
	if out != want {
		t.Fatalf("got %q\nwant %q", out, want)
	}
}

// Add machine asks for a one-time runner token only without a remembered
// one, and links to GitHub's fine-grained token page.
func TestRunnerTokenPrompt(t *testing.T) {
	t.Parallel()
	out := runCardScript(t, "connected", `const rt = await import("./js/runnertoken.js");
const u = new URL(rt.tokenURL("acme/web"));
console.log([
  u.origin + u.pathname,
  u.searchParams.get("administration"),
  u.searchParams.get("target_name"),
  rt.tokenURL("../evil").includes("target_name"),
  rt.needsToken({ github_app: { sources: { registration: "none" } } }),
  rt.needsToken({ github_app: { sources: { registration: "provision_token" } } }),
  rt.needsToken({}),
].join("|"));`)
	want := "https://github.com/settings/personal-access-tokens/new|write|acme|false|true|false|true"
	if out != want {
		t.Fatalf("got %q\nwant %q", out, want)
	}
}

// Provider rules moved to Jobs: the dialog module carries the editor and
// the page links to it.
func TestManageProvidersOnJobs(t *testing.T) {
	t.Parallel()
	out := runCardScript(t, "connected", `const pr = await import("./js/providerrules.js");
const src = await import("node:fs").then(fs => fs.readFileSync(new URL("./js/pages/jobs.js", import.meta.url), "utf8"));
console.log([typeof pr.openProviderRules, typeof pr.providerRulesSection, src.includes("Manage providers…")].join("|"));`)
	if out != "function|function|true" {
		t.Fatalf("got %q", out)
	}
}

// A remembered runner token shows Forget; asking each time doesn't. The
// prompt tells the user to pick the repository on GitHub's page.
func TestForgetRememberedToken(t *testing.T) {
	t.Parallel()
	probe := `await new Promise(r => setTimeout(r, 600));
const find = (n, id) => n.attrs && n.attrs.id === id ? n : n.kids.map(k => find(k, id)).find(Boolean);
console.log(find(card, "gh-forget") ? "forget" : "none");`
	if got := runCardScript(t, "runners", probe); got != "forget" {
		t.Errorf("runners: %q", got)
	}
	if got := runCardScript(t, "connected", probe); got != "none" {
		t.Errorf("connected: %q", got)
	}
	out := runCardScript(t, "connected", `const rt = await import("./js/runnertoken.js");
console.log(rt.runnerTokenBox().el.textContent);`)
	if !strings.Contains(out, "Pick this repository on GitHub's page.") {
		t.Fatalf("prompt: %q", out)
	}
}
