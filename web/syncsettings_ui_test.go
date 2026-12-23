package web

import (
	"strings"
	"testing"
)

// Settings → GitHub: the sync interval and the request cap, what is in
// effect in words, and a save that changes only the two (#507).
func TestSyncSettings(t *testing.T) {
	t.Parallel()
	out := runCardScript(t, "connected", `const { syncPatch, syncForm, intervalHelp, requestsHelp } = await import("./js/syncsettings.js");
const { makeStore } = await import("./js/settingsstore.js");
const say = p => p.error || JSON.stringify(p.patch);
console.log(say(syncPatch("180", "")));
console.log(say(syncPatch("180", "900")));
console.log(say(syncPatch("29", "900")));
console.log(say(syncPatch("1.5e2", "")));
console.log(say(syncPatch("60", "59")));
const find = (n, id) => n.attrs && n.attrs.id === id ? n : n.kids.map(k => find(k, id)).find(Boolean);
const st2 = await api.settings();
const form = syncForm(makeStore(st2));
console.log(find(form, "sync-interval").value, find(form, "sync-requests").value === "", find(form, "sync-requests").placeholder);
console.log(intervalHelp(st2));
console.log(requestsHelp(st2));
const saved = await makeStore(st2).sync({ poll_interval_s: 180, github_requests_per_hour: 900 });
console.log(saved.poll_interval_s, saved.github_requests_per_hour, saved.github_sync.requests_per_hour, saved.watched_repos.join());
console.log(intervalHelp(saved));
console.log(intervalHelp({ poll_interval_s: 60, github_sync: { user_login: false, poll_interval_s: 60 } }));
await api.patchSettings({ github_requests_per_hour: 59 }).catch(e => console.log(e.message));
console.log(find(card, "sync-interval") ? "in the card" : "missing");`)
	want := strings.Join([]string{
		`{"poll_interval_s":180,"github_requests_per_hour":0}`,
		`{"poll_interval_s":180,"github_requests_per_hour":900}`,
		"Sync interval must be 30 to 3,600 seconds.",
		"Sync interval must be 30 to 3,600 seconds.",
		"Requests per hour must be 60 to 5,000, or empty for the default.",
		"60 true 400",
		"At least 120 seconds while AgentSmith signs in as a GitHub user. In effect: 120 seconds.",
		"Empty: the default, 400. The GitHub user's hourly limit is shared with every other tool using the account.",
		"180 900 900 acme/web,acme/api",
		"At least 120 seconds while AgentSmith signs in as a GitHub user.",
		"A busy cycle waits longer, to stay under the request limit.",
		"github_requests_per_hour must be 60–5000, or 0 for the default",
		"in the card",
	}, "\n")
	if out != want {
		t.Fatalf("got\n%s\nwant\n%s", out, want)
	}
}
