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
	t.Parallel()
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
		"GitHub sync paused until 02:07 PT · The GitHub user AgentSmith signs in as has 70 requests left this hour, and AgentSmith leaves them to other tools. The limit is that user's, shared with every other tool using the account; a separate GitHub user for AgentSmith has its own. Last sync 00:50 PT: open jobs are shown as they were then. Runners and machines stay live, from the agents.",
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

// While cycles come later than the interval the status line says so and when
// the next one is, before the numbers become last known (#507).
func TestSlowedSyncWords(t *testing.T) {
	t.Parallel()
	out := runCardScript(t, "connected", `const sp = await import("./js/syncpause.js");
const { staleSync } = await import("./js/stale.js");
const { syncWords } = await import("./js/pages/github.js");
const now = Date.now(), at = s => new Date(now + s * 1000).toISOString();
const g = { configured: true, last_success_at: at(-20), slowed_by: "github_reserve", next_sync_at: at(230) };
console.log([
  sp.slowedWords(g, now),
  sp.slowedWords({ ...g, next_sync_at: at(-5) }, now),
  sp.slowedWords({ ...g, pause_reason: "github_reserve" }, now) === "",
  sp.slowedWords({ configured: true }, now) === "",
  syncWords(g, now),
  staleSync({ ...g, stale: true, next_sync_at: at(230.5) }).why,
  sp.slowedWhy({ slowed_by: "budget" }),
].join("\n"));`)
	want := strings.Join([]string{
		"Sync slowed to save GitHub requests: next in 4 min",
		"Sync slowed to save GitHub requests: next due now",
		"true", "true",
		"Synced 20s ago. Sync slowed to save GitHub requests: next in 4 min",
		"sync slowed to save GitHub requests: next in 4 min",
		"AgentSmith is near its own hourly request cap (Settings).",
	}, "\n")
	if out != want {
		t.Fatalf("got\n%s\nwant\n%s", out, want)
	}
}

// The sync details say what AgentSmith itself used of its two caps (#832), 0
// included, and leave the rows out where the server doesn't know.
func TestRequestsUsedWords(t *testing.T) {
	t.Parallel()
	out := runCardScript(t, "connected", `const sp = await import("./js/syncpause.js");
console.log([
  ...sp.requestsUsed({ requests_per_hour: 400, requests_used: { sync: 1212, sync_cap: 4000, queue: 0, queue_cap: 3000 } }).map(r => r.join(": ")),
  sp.requestsUsed({ requests_per_hour: 400 }).length,
].join("\n"));`)
	if want := "Sync requests, last hour: 1,212 of 4,000\nQueue read requests, last hour: 0 of 3,000\n0"; out != want {
		t.Fatalf("got\n%s\nwant\n%s", out, want)
	}
}
