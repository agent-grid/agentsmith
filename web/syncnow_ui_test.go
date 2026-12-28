package web

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

// syncNowJS is the Overview's Sync now control against a fake server, with the
// clock in the test's hands and its waits cut to a few milliseconds.
const syncNowJS = fakeDOM + waitForJS + `
store.delete("agentsmith.mock");
let clock = 1_000_000;
Date.now = () => clock;
const realTimeout = setTimeout;
// Only the control's own waits: a second of countdown, a poll.
globalThis.setTimeout = (f, ms, ...a) => realTimeout(f, ms === 1000 || ms === 1500 ? 5 : ms, ...a);
const realFetch = fetch;
globalThis.fetch = (path, init) => realFetch("%s" + path, init);
const serve = what => realFetch("%s/now/" + what);
const asked = async () => (await realFetch("%s/asked")).text();
const { syncNow } = await import("./js/syncnow.js");
let reloads = 0;
const ctx = { reload: async () => { reloads++; } };
const eq = (what, got, want) => { if (got !== want) { console.log(what + ": got " + JSON.stringify(got) + ", want " + JSON.stringify(want)); process.exit(1); } };
eq("not connected", syncNow(ctx, { configured: false }), null);
const node = syncNow(ctx, { configured: true });
eq("one control", syncNow(ctx, { configured: true }), node);
const [button, said] = node.kids;
const click = () => { button.listeners.click[0](); };
const settled = () => waitFor(() => !button.disabled, "Sync now to become available again");
const shows = () => [button.textContent.trim(), button.disabled ? "off" : "on", said.textContent].join(" | ");
`

// runSyncNowJS runs the control against a fake of the dashboard's server.
// serve() sets what a start answers: 202, 409, 500, "429:<seconds>", "low", or
// "paused" (taken, and sync is still paused afterwards).
// A started sync is pending for two reads.
func runSyncNowJS(t *testing.T, src string) {
	t.Helper()
	answer, pending := "202", 0
	var starts, reads atomic.Int32
	srv := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refuse := func(status int, code, msg string) {
			w.WriteHeader(status)
			fmt.Fprintf(w, `{"error":{"code":%q,"message":%q}}`, code, msg)
		}
		what, set := strings.CutPrefix(r.URL.Path, "/now/")
		switch {
		case set:
			answer = what
		case r.URL.Path == "/asked":
			fmt.Fprintf(w, "%d starts, %d reads", starts.Load(), reads.Load())
		case r.URL.Path != "/api/ui/github/sync":
			t.Errorf("the control asked %s", r.URL.Path)
		case r.Method == http.MethodGet:
			reads.Add(1)
			pending--
			fmt.Fprintf(w, `{"configured":true,"retry_pending":%t,"last_success_at":"2026-01-01T00:00:00Z","pause_reason":%q}`, pending > 0, map[bool]string{true: "reserve"}[answer == "paused"])
		case answer == "202" || answer == "paused":
			starts.Add(1)
			pending = 3
			w.WriteHeader(http.StatusAccepted)
		case answer == "409":
			refuse(http.StatusConflict, "conflict", "Connect GitHub before retrying sync.")
		case answer == "low":
			refuse(http.StatusTooManyRequests, "rate_limited", "The GitHub allowance is low: 1412 requests are left.")
		case strings.HasPrefix(answer, "429:"):
			w.Header().Set("Retry-After", answer[4:])
			refuse(http.StatusTooManyRequests, "rate_limited", "Try again in "+answer[4:]+" seconds.")
		default:
			status, _ := strconv.Atoi(answer)
			w.WriteHeader(status)
		}
	}))
	if out := runJS(t, fmt.Sprintf(syncNowJS, srv.URL, srv.URL, srv.URL)+src+"\nconsole.log('ok');"); out != "ok" {
		t.Fatal(out)
	}
}

// Pressed: it shows that the sync runs, then the page reads its data again.
func TestSyncNowRunsAndRefreshes(t *testing.T) {
	t.Parallel()
	runSyncNowJS(t, `
eq("before", shows(), "Sync now | on | ");
click();
click(); // a second press while it runs starts nothing
eq("pressed", shows(), "Syncing… | off | ");
await settled();
eq("done", shows(), "Sync now | on | ");
eq("reloads", reloads, 1);
eq("asked", await asked(), "1 starts, 3 reads");
// Pressed from the keyboard: the focus comes back with the button, unless it
// has gone elsewhere.
let focused = 0;
button.focus = () => { focused++; };
eq("no focus before", focused, 0);
document.activeElement = button;
click();
document.activeElement = null; // a disabled button loses it
await settled();
eq("focus back", focused, 1);
document.activeElement = button;
click();
document.activeElement = said;
await settled();
eq("focus left alone", focused, 1);
// Still paused afterwards: it says so, not that the sync failed.
await serve("paused");
click();
await settled();
eq("paused", shows(), "Sync now | on | Sync is paused: only the GitHub allowance was read again.");`)
}

// Refused as too soon: the seconds left, counted down, and nothing is read.
func TestSyncNowCountsDown(t *testing.T) {
	t.Parallel()
	runSyncNowJS(t, `
await serve("429:18");
click();
await waitFor(() => said.textContent, "the sync countdown");
eq("refused", shows(), "Sync now | off | Too soon: try again in 18 s");
clock += 7000;
await waitFor(() => said.textContent.includes("11 s"), "the updated sync countdown");
eq("later", shows(), "Sync now | off | Too soon: try again in 11 s");
clock += 11_000;
await settled();
eq("over", shows(), "Sync now | on | ");
eq("reloads", reloads, 0);
eq("asked", await asked(), "0 starts, 0 reads");
await serve("202");
click();
await settled();
eq("after: reloads", reloads, 1);`)
}

// Other refusals show the server's reason; the button stays usable.
func TestSyncNowShowsReason(t *testing.T) {
	t.Parallel()
	runSyncNowJS(t, `
for (const [what, want] of [
  ["low", "The GitHub allowance is low: 1412 requests are left."],
  ["409", "Connect GitHub before retrying sync."],
  ["500", "Could not start a sync."],
]) {
  await serve(what);
  click();
  await settled();
  eq(what, shows(), "Sync now | on | " + want);
}
eq("reloads", reloads, 0);
eq("asked", await asked(), "0 starts, 0 reads");`)
}

// ?mock=syncing, syncrefused and synclow show their state without a click.
func TestSyncNowMockStates(t *testing.T) {
	t.Parallel()
	for mode, want := range map[string]string{
		"syncing":     "Syncing… | off |",
		"syncrefused": "Sync now | off | Too soon: try again in 24 s",
		"synclow":     "Sync now | on | The GitHub allowance is low: 1412 requests are left and a sync on request needs 1600. It refills in 23 min; the regular sync goes on.",
		"1":           "Sync now | on |",
	} {
		out := runJS(t, fakeDOM+waitForJS+`
store.set("agentsmith.mock", "`+mode+`");
const { syncNow } = await import("./js/syncnow.js");
const [button, said] = syncNow({ reload: async () => {} }, { configured: true }).kids;
if (["syncrefused", "synclow"].includes(store.get("agentsmith.mock"))) {
  await waitFor(() => said.textContent, "the sync refusal");
} else {
  await new Promise(r => setTimeout(r, 400)); // syncing and idle should stay as they are
}
console.log([button.textContent.trim(), button.disabled ? "off" : "on", said.textContent].join(" | "));
process.exit(0);`)
		if out != want {
			t.Errorf("?mock=%s: %q, want %q", mode, out, want)
		}
	}
}
