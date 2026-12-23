package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #303: a paused GitHub sync says until when and why in one banner that
// can't be dismissed, and is never called a failure; no banner without a
// pause.
func TestSyncPauseBanner(t *testing.T) {
	dir := t.TempDir()
	dom := filepath.Join(dir, "dom.mjs")
	if err := os.WriteFile(dom, []byte(`globalThis.GH_STATE = "connected";`+"\n"+fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
const sp = await import("./js/syncpause.js");
const until = new Date(2026, 0, 2, 2, 7).toISOString();
const last = new Date(2026, 0, 2, 0, 50).toISOString();
const g = { configured: true, pause_reason: "github_reserve", next_retry_at: until, last_success_at: last, rate_remaining: 70,
  last_error: "acme/web: request budget reached (GitHub reserve), resuming at 2026-01-02T02:07:00Z" };
const b = sp.pauseBanner(g);
const out = [b.textContent.replace(/\s+/g, " ").trim()];
out.push(String(sp.pauseBanner({ ...g, pause_reason: "" })));
out.push(String(sp.pauseBanner({ ...g, configured: false })));
out.push(sp.pauseWhy({ ...g, pause_reason: "budget" }));
out.push(sp.pauseWhy({ ...g, pause_reason: "github_retry" }));
console.log(out.join(" | "));
process.exit(0);`)
	for _, want := range []string{
		"GitHub sync paused until 02:07 PST · The GitHub user AgentSmith signs in as has 70 requests left this hour. The limit is that user's, shared with every other tool using the account; a separate GitHub user for AgentSmith has its own. Last sync 00:50 PST: open jobs are shown as they were then. Runners and machines stay live, from the agents.",
		"| null | null | AgentSmith used its own hourly GitHub request budget. | GitHub asked AgentSmith to wait (rate limited).",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("got\n%s\nwant it to contain\n%s", got, want)
		}
	}
	if strings.Contains(got, "failing") {
		t.Fatalf("a pause reads as a failure: %s", got)
	}
}
